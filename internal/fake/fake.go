// Package fake is an in-memory mailbox for tests and --demo. It searches the
// way Gmail does: by whole words, not substrings.
package fake

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/zlidime/mailsql/internal/engine"
)

// Message is a stored mail.
type Message struct {
	ID, ThreadID  string
	From          string
	To, Cc, Bcc   string
	Subject, Body string
	Date          time.Time
	Labels        []string
	Size          int64
	Attachment    bool
}

// Mailbox implements engine.Mailbox and records the calls made to it.
type Mailbox struct {
	Messages []Message

	mu       sync.Mutex // List and Inbox may run at the same time as others
	Searches []string   // every List
	Fetched  []string   // every ID fetched
	Bodies   bool       // whether any Fetch asked for bodies
	Trashed  []string   // every ID trashed
}

func (b *Mailbox) List(ctx context.Context, search string, limit int) ([]string, bool, error) {
	b.mu.Lock()
	b.Searches = append(b.Searches, search)
	b.mu.Unlock()
	match, err := parseSearch(search)
	if err != nil {
		return nil, false, err
	}
	var found []*Message
	for i := range b.Messages {
		m := &b.Messages[i]
		if !slices.Contains(m.Labels, "TRASH") && !slices.Contains(m.Labels, "SPAM") && match(m) {
			found = append(found, m)
		}
	}
	slices.SortStableFunc(found, func(x, y *Message) int { return y.Date.Compare(x.Date) })
	more := limit > 0 && len(found) > limit
	if more {
		found = found[:limit]
	}
	ids := make([]string, len(found))
	for i, m := range found {
		ids[i] = m.ID
	}
	return ids, more, ctx.Err()
}

func (b *Mailbox) Fetch(ctx context.Context, ids []string, body bool) ([]engine.Message, error) {
	b.Fetched = append(b.Fetched, ids...)
	b.Bodies = b.Bodies || body
	byID := make(map[string]*Message, len(ids))
	for _, id := range ids {
		byID[id] = nil
	}
	for i := range b.Messages {
		if _, wanted := byID[b.Messages[i].ID]; wanted {
			byID[b.Messages[i].ID] = &b.Messages[i]
		}
	}
	var out []engine.Message
	for _, id := range ids {
		m := byID[id]
		if m == nil {
			continue
		}
		var to []string
		for _, r := range []string{m.To, m.Cc, m.Bcc} {
			if r != "" {
				to = append(to, r)
			}
		}
		e := engine.Message{ID: m.ID, ThreadID: m.ThreadID, Sender: m.From,
			Recipient: strings.Join(to, ", "), Subject: m.Subject, Date: m.Date,
			Labels: slices.Clone(m.Labels), Size: m.Size}
		if body {
			e.Body = m.Body
		}
		out = append(out, e)
	}
	return out, ctx.Err()
}

// Cached returns nothing: the fake mailbox has no cache.
func (b *Mailbox) Cached(context.Context, []string) ([]string, error) { return nil, nil }

func (b *Mailbox) Trash(ctx context.Context, ids []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Trashed = append(b.Trashed, ids...)
	for i := range b.Messages {
		if m := &b.Messages[i]; slices.Contains(ids, m.ID) {
			m.Labels = append(m.Labels, "TRASH")
		}
	}
	return nil
}

// Inbox knows every size.
func (b *Mailbox) Inbox(ctx context.Context) (engine.Inbox, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var in engine.Inbox
	for _, m := range b.Messages {
		if slices.Contains(m.Labels, "INBOX") && !slices.Contains(m.Labels, "TRASH") {
			in.Mails++
			in.Sized++
			in.Bytes += m.Size
		}
	}
	return in, ctx.Err()
}

type matcher func(*Message) bool

// parseSearch understands the part of Gmail's search syntax that the engine
// writes. Anything else is an error, so a mistranslation cannot go unnoticed.
func parseSearch(s string) (matcher, error) {
	p := &searchParser{rest: s}
	m, err := p.group(0)
	if err != nil {
		return nil, fmt.Errorf("bad search %q: %w", s, err)
	}
	return m, nil
}

type searchParser struct{ rest string }

// group reads terms up to the closing byte, or to the end if that is 0.
func (p *searchParser) group(closing byte) (matcher, error) {
	var list []matcher
	for {
		p.rest = strings.TrimLeft(p.rest, " ")
		if p.rest == "" {
			if closing != 0 {
				return nil, fmt.Errorf("missing %q", closing)
			}
			break
		}
		if c := p.rest[0]; c == ')' || c == '}' {
			if c != closing {
				return nil, fmt.Errorf("unexpected %q", c)
			}
			p.rest = p.rest[1:]
			break
		}
		m, err := p.term()
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	any := closing == '}'
	return func(m *Message) bool {
		for _, f := range list {
			if f(m) == any {
				return any
			}
		}
		return !any
	}, nil
}

func (p *searchParser) term() (matcher, error) {
	switch p.rest[0] {
	case '-':
		p.rest = p.rest[1:]
		if p.rest == "" || p.rest[0] == ' ' {
			return nil, fmt.Errorf("nothing after -")
		}
		m, err := p.term()
		if err != nil {
			return nil, err
		}
		return func(x *Message) bool { return !m(x) }, nil
	case '(':
		p.rest = p.rest[1:]
		return p.group(')')
	case '{':
		p.rest = p.rest[1:]
		return p.group('}')
	}
	op := ""
	if i := strings.IndexAny(p.rest, ` "(){}:`); i > 0 && p.rest[i] == ':' {
		op, p.rest = p.rest[:i], p.rest[i+1:]
	}
	var val string
	if strings.HasPrefix(p.rest, `"`) {
		end := strings.IndexByte(p.rest[1:], '"')
		if end < 0 {
			return nil, fmt.Errorf("missing quote")
		}
		val, p.rest = p.rest[1:end+1], p.rest[end+2:]
	} else {
		end := strings.IndexAny(p.rest, ` "(){}`)
		if end < 0 {
			end = len(p.rest)
		}
		val, p.rest = p.rest[:end], p.rest[end:]
		if val == "OR" || val == "AND" || val == "AROUND" {
			return nil, fmt.Errorf("unexpected operator %s", val)
		}
	}

	switch op + ":" + val {
	case "is:unread":
		return func(m *Message) bool { return slices.Contains(m.Labels, "UNREAD") }, nil
	case "has:attachment":
		return func(m *Message) bool { return m.Attachment }, nil
	}
	if op == "after" || op == "before" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return nil, err
		}
		at := time.Unix(n, 0)
		if op == "after" {
			return func(m *Message) bool { return m.Date.After(at) }, nil
		}
		return func(m *Message) bool { return m.Date.Before(at) }, nil
	}
	if op == "larger" || op == "smaller" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return nil, err
		}
		// A little off, as Gmail's own measure may be, so that tests notice a
		// search without room for that.
		size := func(m *Message) int64 { return m.Size + m.Size/20*(1-2*(m.Size%2)) }
		if op == "larger" {
			return func(m *Message) bool { return size(m) > n }, nil
		}
		return func(m *Message) bool { return size(m) < n }, nil
	}
	want := words(val)
	if len(want) == 0 {
		return nil, fmt.Errorf("no words in %q", val)
	}
	var fields func(*Message) []string
	switch op {
	case "from":
		fields = func(m *Message) []string { return []string{m.From} }
	case "to":
		fields = func(m *Message) []string { return []string{m.To} }
	case "cc":
		fields = func(m *Message) []string { return []string{m.Cc} }
	case "bcc":
		fields = func(m *Message) []string { return []string{m.Bcc} }
	case "subject":
		fields = func(m *Message) []string { return []string{m.Subject} }
	case "":
		fields = func(m *Message) []string {
			return []string{m.From, m.To, m.Cc, m.Bcc, m.Subject, m.Body}
		}
	default:
		return nil, fmt.Errorf("unknown operator %s:", op)
	}
	return func(m *Message) bool {
		return slices.ContainsFunc(fields(m), func(s string) bool { return hasPhrase(words(s), want) })
	}, nil
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
}

func hasPhrase(have, want []string) bool {
	for i := 0; i+len(want) <= len(have); i++ {
		if slices.Equal(have[i:i+len(want)], want) {
			return true
		}
	}
	return false
}
