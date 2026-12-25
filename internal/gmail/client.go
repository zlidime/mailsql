// Package gmail is the live mailbox. For now it can only read: it asks Google
// for read-only access, and its HTTP client sends nothing but GET requests.
//
// It must never get code that sends mail.
package gmail

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	api "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"mailsql/internal/engine"
)

const (
	user    = "me"
	workers = 10 // concurrent requests; Gmail also limits those
	tries   = 8  // with doubling waits, long enough for a new quota minute
)

// Client implements engine.Mailbox. It is not for use by several goroutines.
type Client struct {
	svc   *api.Service
	limit limiter
	sleep func(context.Context, time.Duration) error

	labels map[string]string // label names by ID, once loaded

	cache   *cache // nil without one
	history uint64 // where in the change log the cache was after the last sync
	stale   bool   // labels may have changed since then
}

func newClient(ctx context.Context, hc *http.Client, opts ...option.ClientOption) (*Client, error) {
	guarded := *hc
	guarded.Transport = readOnly{hc.Transport}
	svc, err := api.NewService(ctx, append(opts, option.WithHTTPClient(&guarded))...)
	if err != nil {
		return nil, err
	}
	return &Client{svc: svc, sleep: sleep, limit: limiter{max: engine.UnitsPerMinute, sleep: sleep}}, nil
}

// readOnly refuses any request that could change something.
type readOnly struct{ next http.RoundTripper }

func (t readOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		return nil, fmt.Errorf("refusing %s %s: read-only", r.Method, r.URL.Path)
	}
	if t.next == nil {
		return http.DefaultTransport.RoundTrip(r)
	}
	return t.next.RoundTrip(r)
}

func (c *Client) List(ctx context.Context, search string, limit int) (ids []string, more bool, err error) {
	c.stale = true // a new statement, or a new part of one
	return c.list(ctx, limit, func(call *api.UsersMessagesListCall) {
		if search != "" {
			call.Q(search)
		}
	})
}

func (c *Client) list(ctx context.Context, limit int, filter func(*api.UsersMessagesListCall)) (ids []string, more bool, err error) {
	page := ""
	for {
		size := engine.ListPage
		if limit > 0 {
			size = min(size, limit-len(ids))
		}
		call := c.svc.Users.Messages.List(user).MaxResults(int64(size)).
			Fields("messages/id", "nextPageToken").Context(ctx)
		filter(call)
		if page != "" {
			call.PageToken(page)
		}
		r, err := do(ctx, c, engine.ListUnits, func() (*api.ListMessagesResponse, error) { return call.Do() })
		if err != nil {
			return nil, false, err
		}
		for _, m := range r.Messages {
			ids = append(ids, m.Id)
		}
		page = r.NextPageToken
		if page == "" {
			return ids, false, nil
		}
		if limit > 0 && len(ids) >= limit {
			return ids, true, nil
		}
	}
}

// Cached returns the ones of these messages that are in the cache.
func (c *Client) Cached(ctx context.Context, ids []string) ([]string, error) {
	if c.cache == nil {
		return nil, nil
	}
	have, err := c.cache.get(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return have[id] == nil }), nil
}

func (c *Client) Fetch(ctx context.Context, ids []string, body bool) ([]engine.Message, error) {
	if c.stale {
		c.labels = nil
		if c.cache != nil {
			if err := c.sync(ctx); err != nil {
				return nil, err
			}
		}
		c.stale = false
	}
	names, err := c.labelNames(ctx)
	if err != nil {
		return nil, err
	}

	have := map[string]*engine.Message{}
	if c.cache != nil && !body {
		if have, err = c.cache.get(ctx, ids); err != nil {
			return nil, err
		}
	}
	missing := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return have[id] != nil })
	read, err := c.read(ctx, missing, body)
	if err != nil {
		return nil, err
	}
	if c.cache != nil && len(read) > 0 && c.history != 0 {
		err := c.cache.put(ctx, c.history, read)
		if errors.Is(err, errMoved) {
			// Changes may have come between reading these and now. Leave them
			// out, and get in step again before the next ones.
			c.stale = true
		} else if err != nil {
			return nil, err
		}
	}
	for _, m := range read {
		have[m.ID] = m
	}

	var out []engine.Message
	for _, id := range ids {
		m := have[id]
		if m == nil {
			continue
		}
		for i, l := range m.Labels {
			if name := names[l]; name != "" {
				m.Labels[i] = name
			}
		}
		slices.Sort(m.Labels) // so that GROUP BY labels works
		out = append(out, *m)
	}
	return out, nil
}

// read reads messages from Gmail. Labels are IDs.
func (c *Client) read(ctx context.Context, ids []string, body bool) ([]*engine.Message, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	found := make([]*engine.Message, len(ids))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(ids)) {
		wg.Go(func() {
			for i := range next {
				m, err := c.get(ctx, ids[i], body)
				if err != nil {
					cancel(err) // the first error stops the rest
					return
				}
				found[i] = m
			}
		})
	}
feed:
	for i := range ids {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(found, func(m *engine.Message) bool { return m == nil }), nil
}

// get returns nil if the message no longer exists.
func (c *Client) get(ctx context.Context, id string, body bool) (*engine.Message, error) {
	call := c.svc.Users.Messages.Get(user, id).Context(ctx)
	units := engine.GetUnits
	fields := "id,threadId,labelIds,internalDate,sizeEstimate,payload"
	if body {
		units = engine.GetBodyUnits
		call.Format("full")
	} else {
		fields += "/headers"
		call.Format("metadata").MetadataHeaders("From", "To", "Cc", "Bcc", "Subject")
	}
	call.Fields(googleapi.Field(fields))
	r, err := do(ctx, c, units, func() (*api.Message, error) { return call.Do() })
	var gone *googleapi.Error
	if errors.As(err, &gone) && gone.Code == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m := convert(r)
	if body {
		m.Body, err = bodyText(r.Payload, func(attachment string) (string, error) {
			// Gmail stores very long texts apart from the message.
			a, err := do(ctx, c, engine.AttachmentUnits, func() (*api.MessagePartBody, error) {
				return c.svc.Users.Messages.Attachments.Get(user, id, attachment).Context(ctx).Do()
			})
			if err != nil {
				return "", err
			}
			return a.Data, nil
		})
	}
	return &m, err
}

// Trash is not possible with read-only access.
func (c *Client) Trash(context.Context, []string) error {
	return errors.New("moving live mail to Trash is not built yet")
}

func (c *Client) labelNames(ctx context.Context) (map[string]string, error) {
	if c.labels != nil {
		return c.labels, nil
	}
	r, err := do(ctx, c, 1, func() (*api.ListLabelsResponse, error) {
		return c.svc.Users.Labels.List(user).Fields("labels(id,name)").Context(ctx).Do()
	})
	if err != nil {
		return nil, err
	}
	c.labels = map[string]string{}
	for _, l := range r.Labels {
		c.labels[l.Id] = l.Name
	}
	return c.labels, nil
}

// do makes one request within the quota, and repeats it if Gmail is busy.
func do[T any](ctx context.Context, c *Client, units int, call func() (T, error)) (T, error) {
	var zero T
	wait := time.Second
	for try := 1; ; try++ {
		if err := c.limit.wait(ctx, units); err != nil {
			return zero, err
		}
		r, err := call()
		if err == nil {
			return r, nil
		}
		if ctx.Err() != nil {
			return zero, context.Cause(ctx)
		}
		after, again := retry(err)
		if !again || try == tries {
			return zero, err
		}
		pause := max(after, wait+rand.N(wait))
		if err := c.sleep(ctx, pause); err != nil {
			return zero, err
		}
		wait = min(2*wait, 32*time.Second)
	}
}

// retry reports whether an error is worth another try, and how long Gmail asked
// to wait, if it did.
func retry(err error) (after time.Duration, again bool) {
	var e *googleapi.Error
	if !errors.As(err, &e) {
		return 0, false
	}
	switch {
	case e.Code == http.StatusTooManyRequests, e.Code >= 500:
	case e.Code == http.StatusForbidden:
		limited := false
		for _, item := range e.Errors {
			limited = limited || item.Reason == "rateLimitExceeded" || item.Reason == "userRateLimitExceeded"
		}
		if !limited {
			return 0, false
		}
	default:
		return 0, false
	}
	if s, err := strconv.Atoi(e.Header.Get("Retry-After")); err == nil {
		after = min(time.Duration(s)*time.Second, 2*time.Minute)
	}
	return after, true
}

// limiter allows max quota units in any 60 seconds. Unlike a steady rate, this
// lets a small query finish at once.
type limiter struct {
	max   int
	sleep func(context.Context, time.Duration) error

	mu   sync.Mutex
	used []use
}

type use struct {
	at    time.Time
	units int
}

func (l *limiter) wait(ctx context.Context, units int) error {
	for {
		pause := l.take(time.Now(), units)
		if pause == 0 {
			return ctx.Err()
		}
		if err := l.sleep(ctx, pause); err != nil {
			return err
		}
	}
}

// take spends units and returns 0, or returns how long to wait before asking again.
func (l *limiter) take(now time.Time, units int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.used) > 0 && now.Sub(l.used[0].at) >= time.Minute {
		l.used = l.used[1:]
	}
	total := units
	for _, u := range l.used {
		total += u.units
	}
	if total <= l.max || len(l.used) == 0 {
		l.used = append(l.used, use{now, units})
		return 0
	}
	return l.used[0].at.Add(time.Minute).Sub(now)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
