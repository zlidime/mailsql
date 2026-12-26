package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
	api "google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"

	"github.com/zlidime/mailsql/internal/engine"
)

var bg = context.Background()

// connect returns a client for a server that answers with handle, and the
// pauses the client makes.
func connect(t *testing.T, handle http.HandlerFunc) (*Client, *[]time.Duration) {
	srv := httptest.NewServer(handle)
	t.Cleanup(srv.Close)
	c, err := newClient(bg, srv.Client(), option.WithEndpoint(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pauses := &[]time.Duration{}
	c.sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		*pauses = append(*pauses, d)
		return ctx.Err()
	}
	return c, pauses
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"x","errors":[{"reason":%q}]}}`, code, reason)
}

func TestList(t *testing.T) {
	const total = 1200
	var calls []url.Values
	c, _ := connect(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		calls = append(calls, q)
		from, _ := strconv.Atoi(q.Get("pageToken"))
		size, _ := strconv.Atoi(q.Get("maxResults"))
		out := &api.ListMessagesResponse{}
		for i := from; i < min(from+size, total); i++ {
			out.Messages = append(out.Messages, &api.Message{Id: strconv.Itoa(i)})
		}
		if from+size < total {
			out.NextPageToken = strconv.Itoa(from + size)
		}
		reply(w, out)
	})
	for _, x := range []struct {
		limit, want, calls int
		more               bool
	}{{0, 1200, 3, false}, {700, 700, 2, true}, {1200, 1200, 3, false}, {5000, 1200, 3, false}} {
		calls = nil
		ids, more, err := c.List(bg, `from:"a b" x`, x.limit)
		if err != nil || len(ids) != x.want || more != x.more || len(calls) != x.calls {
			t.Errorf("limit %d: %d ids, more %v, %d calls, %v", x.limit, len(ids), more, len(calls), err)
		}
		if ids[len(ids)-1] != strconv.Itoa(x.want-1) || calls[0].Get("q") != `from:"a b" x` {
			t.Errorf("limit %d: last %s, search %q", x.limit, ids[len(ids)-1], calls[0].Get("q"))
		}
		if calls[0].Has("includeSpamTrash") {
			t.Error("asked for Spam and Trash")
		}
	}
}

func TestFetch(t *testing.T) {
	var mu sync.Mutex
	labelCalls, formats := 0, map[string]bool{}
	c, _ := connect(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/labels") {
			labelCalls++
			reply(w, map[string]any{"labels": []any{map[string]string{"id": "Label_1", "name": "Work"}}})
			return
		}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if id == "gone" {
			fail(w, 404, "notFound")
			return
		}
		formats[r.URL.Query().Get("format")] = true
		reply(w, &api.Message{Id: id, ThreadId: "t", InternalDate: 1700000000123, SizeEstimate: 9,
			LabelIds: []string{"UNREAD", "Label_1"},
			Payload: &api.MessagePart{MimeType: "text/plain", Body: &api.MessagePartBody{Data: "aGk="}, Headers: []*api.MessagePartHeader{
				{Name: "from", Value: `"Vlada P." <v@x.com>`}, {Name: "To", Value: "a@x.com, B <b@x.com>"},
				{Name: "CC", Value: "c@x.com"}, {Name: "Subject", Value: "=?utf-8?q?Ra=C4=8Dun?="}}}})
	})
	var ids []string
	for i := range 50 {
		ids = append(ids, strconv.Itoa(i))
	}
	ids[7] = "gone"
	got, err := c.Fetch(bg, ids, false)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, m := range got {
		order = append(order, m.ID)
	}
	if !slices.Equal(order, slices.Delete(slices.Clone(ids), 7, 8)) {
		t.Errorf("got %v", order)
	}
	m := got[0]
	if m.Sender != "Vlada P. <v@x.com>" || m.Recipient != "a@x.com, B <b@x.com>, c@x.com" || m.Subject != "Račun" ||
		m.ThreadID != "t" || m.Size != 9 || m.Date.UnixMilli() != 1700000000123 ||
		!slices.Equal(m.Labels, []string{"UNREAD", "Work"}) || m.Body != "" {
		t.Errorf("got %+v", m)
	}
	full, err := c.Fetch(bg, ids[:1], true)
	if err != nil || full[0].Body != "hi" {
		t.Errorf("got %+v, %v", full, err)
	}
	if labelCalls != 1 || !formats["metadata"] || !formats["full"] {
		t.Errorf("%d label calls, formats %v", labelCalls, formats)
	}
}

func TestRetry(t *testing.T) {
	for _, x := range []struct {
		code   int
		reason string
		calls  int
	}{
		{403, "userRateLimitExceeded", 3}, {403, "rateLimitExceeded", 3}, {429, "", 3}, {503, "", 3},
		{403, "dailyLimitExceeded", 1}, {403, "accessNotConfigured", 1}, {400, "badRequest", 1}, {401, "authError", 1},
	} {
		calls := 0
		c, pauses := connect(t, func(w http.ResponseWriter, r *http.Request) {
			if calls++; calls < 3 {
				w.Header().Set("Retry-After", "7")
				fail(w, x.code, x.reason)
				return
			}
			reply(w, &api.ListMessagesResponse{})
		})
		_, _, err := c.List(bg, "", 0)
		if calls != x.calls || (err == nil) != (x.calls == 3) || len(*pauses) != x.calls-1 {
			t.Errorf("%d %s: %d calls, pauses %v, %v", x.code, x.reason, calls, *pauses, err)
		}
		if len(*pauses) > 0 && (*pauses)[0] < 7*time.Second {
			t.Errorf("did not wait as long as asked: %v", *pauses)
		}
	}
	// It gives up in the end, but only after a new quota minute has started.
	c, pauses := connect(t, func(w http.ResponseWriter, r *http.Request) { fail(w, 429, "") })
	_, _, err := c.List(bg, "", 0)
	var sum time.Duration
	for _, d := range *pauses {
		sum += d
	}
	if err == nil || sum < time.Minute {
		t.Errorf("gave up after %v with %v", sum, err)
	}
}

func TestFetchStops(t *testing.T) {
	c, _ := connect(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/labels") {
			reply(w, struct{}{})
			return
		}
		fail(w, 400, "badRequest")
	})
	if _, err := c.Fetch(bg, make([]string, 100), false); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want the server's error", err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := c.Fetch(ctx, []string{"1"}, false); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want cancelled", err)
	}
}

// The access mailsql has would allow all of this.
func TestGuard(t *testing.T) {
	sent := 0
	c, _ := connect(t, func(w http.ResponseWriter, r *http.Request) { sent++ })
	u := c.svc.Users
	one := []string{"1"}
	mail := &api.Message{Raw: "x"}
	modify := func(m api.BatchModifyMessagesRequest) func() error {
		return func() error { return u.Messages.BatchModify(user, &m).Do() }
	}
	for name, call := range map[string]func() error{
		"send":       func() error { _, err := u.Messages.Send(user, mail).Do(); return err },
		"upload":     func() error { _, err := u.Messages.Send(user, mail).Media(strings.NewReader("x")).Do(); return err },
		"draft":      func() error { _, err := u.Drafts.Create(user, &api.Draft{Message: mail}).Do(); return err },
		"send draft": func() error { _, err := u.Drafts.Send(user, &api.Draft{Id: "1"}).Do(); return err },
		"insert":     func() error { _, err := u.Messages.Insert(user, mail).Do(); return err },
		"import":     func() error { _, err := u.Messages.Import(user, mail).Do(); return err },
		"delete":     func() error { return u.Messages.Delete(user, "1").Do() },
		"delete all": func() error { return u.Messages.BatchDelete(user, &api.BatchDeleteMessagesRequest{Ids: one}).Do() },
		"thread":     func() error { _, err := u.Threads.Trash(user, "1").Do(); return err },
		"modify": func() error {
			_, err := u.Messages.Modify(user, "1", &api.ModifyMessageRequest{AddLabelIds: []string{"TRASH"}}).Do()
			return err
		},
		"forward": func() error {
			_, err := u.Settings.UpdateAutoForwarding(user, &api.AutoForwarding{Enabled: true}).Do()
			return err
		},
		"filter": func() error { _, err := u.Settings.Filters.Create(user, &api.Filter{}).Do(); return err },
		"other user": func() error {
			return u.Messages.BatchModify("x@y", &api.BatchModifyMessagesRequest{Ids: one, AddLabelIds: []string{"TRASH"}}).Do()
		},
		"other label": modify(api.BatchModifyMessagesRequest{Ids: one, AddLabelIds: []string{"SPAM"}}),
		"two labels":  modify(api.BatchModifyMessagesRequest{Ids: one, AddLabelIds: []string{"TRASH", "SPAM"}}),
		"remove":      modify(api.BatchModifyMessagesRequest{Ids: one, AddLabelIds: []string{"TRASH"}, RemoveLabelIds: []string{"INBOX"}}),
		"no mails":    modify(api.BatchModifyMessagesRequest{AddLabelIds: []string{"TRASH"}}),
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "refusing") || sent > 0 {
			t.Errorf("%s: %v, %d requests sent", name, err, sent)
			sent = 0
		}
	}
}

func TestTrash(t *testing.T) {
	var ids, got []string
	for i := range 2500 {
		ids = append(ids, strconv.Itoa(i))
	}
	var sizes []int
	failAt, code := 2, 503
	calls := 0
	c, _ := connect(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string][]string
		json.NewDecoder(r.Body).Decode(&body)
		if r.Method != "POST" || r.URL.Path != "/gmail/v1/users/me/messages/batchModify" ||
			len(body) != 2 || !slices.Equal(body["addLabelIds"], []string{"TRASH"}) {
			t.Errorf("%s %s %v", r.Method, r.URL, body)
		}
		if calls++; calls == failAt {
			fail(w, code, "x")
			return
		}
		sizes = append(sizes, len(body["ids"]))
		got = append(got, body["ids"]...)
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.Trash(bg, ids); err != nil || !slices.Equal(got, ids) || !slices.Equal(sizes, []int{1000, 1000, 500}) {
		t.Errorf("moved %d in batches %v, %v", len(got), sizes, err)
	}
	calls, code, got = 0, 400, nil
	if err := c.Trash(bg, ids); err == nil || !strings.Contains(err.Error(), "confirmed 1000 of 2500") || len(got) != 1000 {
		t.Errorf("moved %d, %v", len(got), err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	got = nil
	if err := c.Trash(ctx, ids); !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("cancelled: moved %d, %v", len(got), err)
	}
}

func TestLimiter(t *testing.T) {
	l := limiter{max: 100}
	now := time.Now()
	for i := range 5 {
		if d := l.take(now.Add(time.Duration(i)*time.Second), 20); d != 0 {
			t.Fatalf("request %d has to wait %v", i, d)
		}
	}
	if d := l.take(now.Add(10*time.Second), 20); d != 50*time.Second {
		t.Errorf("wait %v, want 50s", d)
	}
	if d := l.take(now.Add(60*time.Second), 20); d != 0 {
		t.Errorf("wait %v after a minute", d)
	}
	if d := l.take(now.Add(60*time.Second), 20); d != time.Second {
		t.Errorf("wait %v, want 1s", d)
	}
	if d := engine.ReadTime(275, 0); d != 0 {
		t.Errorf("275 mails take %v", d)
	}
	if d := engine.ReadTime(10000, 0); d != 36*time.Minute {
		t.Errorf("10000 mails take %v", d)
	}
}

func TestAddresses(t *testing.T) {
	for in, want := range map[string]string{
		`Vlada <v@x.com>`: `Vlada <v@x.com>`, `"Vlada" <v@x.com>`: `Vlada <v@x.com>`, `v@x.com`: `v@x.com`,
		`<v@x.com>`: `v@x.com`, `"v@x.com" <v@x.com>`: `v@x.com`, `Влада Ђ <v@x.com>`: `Влада Ђ <v@x.com>`,
		`"P, V" <v@x.com>`: `P, V <v@x.com>`, `=?iso-8859-2?q?Vlada_=C8?= <v@x.com>`: `Vlada Č <v@x.com>`,
		`undisclosed-recipients:;`: ``, `broken <`: `broken <`, ``: ``,
	} {
		if got := addresses(in); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func part(kind, text string, parts ...*api.MessagePart) *api.MessagePart {
	return &api.MessagePart{MimeType: kind, Parts: parts,
		Body: &api.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte(text))}}
}

func TestBody(t *testing.T) {
	file := part("text/plain", "attached")
	file.Filename = "a.txt"
	latin := part("text/plain", "\xe8a\xb9a")
	latin.Headers = []*api.MessagePartHeader{{Name: "Content-Type", Value: `text/plain; charset="iso-8859-2"`}}
	far := &api.MessagePart{MimeType: "text/plain", Body: &api.MessagePartBody{AttachmentId: "far"}}
	for name, x := range map[string]struct {
		part *api.MessagePart
		want string
	}{
		"plain":      {part("text/plain", "hello"), "hello"},
		"html":       {part("text/html", "<p>a &amp; b</p>"), "a & b"},
		"both":       {part("multipart/alternative", "", part("text/html", "<b>h</b>"), part("text/plain", "p")), "p"},
		"no plain":   {part("multipart/alternative", "", part("text/plain", " \n"), part("multipart/related", "", part("text/html", "<b>h</b>"))), "h"},
		"attachment": {part("multipart/mixed", "", part("text/plain", "p"), file, part("text/html", "footer")), "p\nfooter"},
		"image":      {part("image/png", "x"), ""},
		"charset":    {latin, "čaša"},
		"far":        {far, "hi"},
		"none":       {nil, ""},
	} {
		got, err := bodyText(x.part, func(id string) (string, error) { return "aGk", nil })
		if err != nil || got != x.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, x.want)
		}
	}
	in := "<html><head><title>T</title><style>p{}</style></head><body><p>One\ntwo&nbsp;three</p><script>x<y</script>" +
		"<table><tr><td>a</td><td>b</td></tr></table>x<br>y</body>"
	if got, want := htmlText(in), "One two three\n\na b\n\nx\ny"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// google is a stand-in for Google's sign-in: a token endpoint, and a browser
// that grants access.
func googleStandIn(t *testing.T, granted string) (conf *oauth2.Config, browse func(string) error, signIns *int) {
	signIns = new(int)
	challenge := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch {
		case r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "good":
			reply(w, map[string]any{"access_token": "fresh", "expires_in": 3600, "token_type": "Bearer"})
		case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "code" &&
			oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) == challenge:
			reply(w, map[string]any{"access_token": "new", "refresh_token": "good", "expires_in": 3600, "scope": granted})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant"}`)
		}
	}))
	t.Cleanup(srv.Close)
	conf = &oauth2.Config{ClientID: "id", Scopes: []string{scope}, Endpoint: oauth2.Endpoint{AuthURL: "https://sign.in/", TokenURL: srv.URL}}
	return conf, func(address string) error {
		*signIns++
		u, _ := url.Parse(address)
		q := u.Query()
		challenge = q.Get("code_challenge")
		if q.Get("scope") != scope || q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "offline" {
			t.Errorf("asked for %v", q)
		}
		back := q.Get("redirect_uri")
		if r, err := http.Get(back + "?code=evil&state=wrong"); err != nil || r.StatusCode != 400 {
			t.Errorf("accepted a wrong state: %v, %v", r, err)
		}
		_, err := http.Get(back + "?code=code&state=" + url.QueryEscape(q.Get("state")))
		return err
	}, signIns
}

func TestSignIn(t *testing.T) {
	conf, browse, signIns := googleStandIn(t, "openid "+scope)
	path := filepath.Join(t.TempDir(), tokenFile)
	get := func(wantToken string, wantSignIns int) {
		t.Helper()
		tok, err := session(bg, conf, path, io.Discard, browse)
		if err != nil || tok.AccessToken != wantToken || *signIns != wantSignIns {
			t.Fatalf("got %v, %v after %d sign-ins", tok, err, *signIns)
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("token file: %v, %v", st.Mode(), err)
		}
	}
	put := func(s string, tok oauth2.Token) {
		data, _ := json.Marshal(savedToken{s, &tok})
		os.WriteFile(path, data, 0o600)
	}
	old := time.Now().Add(-time.Hour)
	get("new", 1)
	get("new", 1) // still valid
	put(scope, oauth2.Token{AccessToken: "old", RefreshToken: "good", Expiry: old})
	get("fresh", 1)
	put(scope, oauth2.Token{AccessToken: "old", RefreshToken: "withdrawn", Expiry: old})
	get("new", 2)
	put("other scope", oauth2.Token{AccessToken: "x", RefreshToken: "good"})
	get("new", 3)

	conf, browse, _ = googleStandIn(t, "openid")
	if _, err := session(bg, conf, filepath.Join(t.TempDir(), tokenFile), io.Discard, browse); err == nil {
		t.Error("accepted a sign-in without access to Gmail")
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, credentialsFile)
	if _, err := loadConfig(dir); err == nil || !strings.Contains(err.Error(), "README") {
		t.Errorf("missing file: %v", err)
	}
	const f = `{%q:{"client_id":"id","client_secret":"s","auth_uri":"https://a","token_uri":"https://t","redirect_uris":["http://localhost"]}}`
	os.WriteFile(path, fmt.Appendf(nil, f, "web"), 0o644)
	if _, err := loadConfig(dir); err == nil {
		t.Error("accepted a web client")
	}
	os.WriteFile(path, fmt.Appendf(nil, f, "installed"), 0o644)
	conf, err := loadConfig(dir)
	if err != nil || conf.ClientID != "id" || !slices.Equal(conf.Scopes, []string{scope}) {
		t.Errorf("got %+v, %v", conf, err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
}
