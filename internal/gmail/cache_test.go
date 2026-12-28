package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	api "google.golang.org/api/gmail/v1"

	"github.com/zlidime/mailsql/internal/engine"
)

// account is a stand-in for a Gmail account with a change log.
type account struct {
	mu      sync.Mutex
	labels  map[string][]string // by message
	log     []*api.History
	oldest  uint64 // the log is gone up to here
	gets    int
	failAt  int             // fail this get, if not 0
	onGet   func(id string) // called for each get, without the lock
	version uint64
}

func newAccount(n int) *account {
	a := &account{labels: map[string][]string{}, version: 100}
	for i := range n {
		a.labels[fmt.Sprintf("m%02d", i)] = []string{"INBOX", "UNREAD"}
	}
	return a
}

func (a *account) record(h *api.History) {
	a.version += 10
	h.Id = a.version
	a.log = append(a.log, h)
}

func (a *account) change(id string, add, remove []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := slices.DeleteFunc(slices.Clone(a.labels[id]), func(x string) bool { return slices.Contains(remove, x) })
	a.labels[id] = append(l, add...)
	m := &api.Message{Id: id}
	if add != nil {
		a.record(&api.History{LabelsAdded: []*api.HistoryLabelAdded{{Message: m, LabelIds: add}}})
	}
	if remove != nil {
		a.record(&api.History{LabelsRemoved: []*api.HistoryLabelRemoved{{Message: m, LabelIds: remove}}})
	}
}

func (a *account) delete(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.labels, id)
	a.record(&api.History{MessagesDeleted: []*api.HistoryMessageDeleted{{Message: &api.Message{Id: id}}}})
}

func (a *account) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	q := r.URL.Query()
	if a.onGet != nil && id != "messages" && strings.Contains(r.URL.Path, "/messages/") {
		defer a.onGet(id) // after the answer is written
	}
	if id == "batchModify" {
		var m api.BatchModifyMessagesRequest
		json.NewDecoder(r.Body).Decode(&m)
		for _, id := range m.Ids {
			a.change(id, m.AddLabelIds, nil)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch id {
	case "profile":
		reply(w, &api.Profile{EmailAddress: "Me@x.com", HistoryId: a.version})
	case "labels":
		reply(w, map[string]any{"labels": []any{map[string]string{"id": "Label_1", "name": "Work"},
			map[string]string{"id": "INBOX", "name": "INBOX"}, map[string]string{"id": "UNREAD", "name": "UNREAD"}}})
	case "history":
		from, _ := strconv.ParseUint(q.Get("startHistoryId"), 10, 64)
		if from < a.oldest {
			fail(w, 404, "notFound")
			return
		}
		// Two records a page, to test paging.
		out := &api.ListHistoryResponse{HistoryId: a.version}
		skip, _ := strconv.Atoi(q.Get("pageToken"))
		var all []*api.History
		for _, h := range a.log {
			if h.Id > from {
				all = append(all, h)
			}
		}
		end := min(skip+2, len(all))
		out.History = all[skip:end]
		if end < len(all) {
			out.NextPageToken = strconv.Itoa(end)
		}
		reply(w, out)
	case "messages":
		out := &api.ListMessagesResponse{}
		for id, labels := range a.labels {
			if slices.Contains(labels, "TRASH") && q.Get("includeSpamTrash") != "true" {
				continue
			}
			if l := q.Get("labelIds"); l == "" || slices.Contains(labels, l) {
				out.Messages = append(out.Messages, &api.Message{Id: id})
			}
		}
		reply(w, out)
	default:
		a.gets++
		if a.gets == a.failAt {
			fail(w, 400, "badRequest")
			return
		}
		labels, ok := a.labels[id]
		if !ok {
			fail(w, 404, "notFound")
			return
		}
		reply(w, &api.Message{Id: id, ThreadId: "t" + id, LabelIds: labels, InternalDate: 1700000000123, SizeEstimate: 7,
			Payload: &api.MessagePart{MimeType: "text/plain",
				Body: &api.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte("secret body"))},
				Headers: []*api.MessagePartHeader{{Name: "From", Value: "A <a@x.com>"}, {Name: "To", Value: "b@x.com"},
					{Name: "Subject", Value: "Subject " + id}}}})
	}
}

// program is one running mailsql with a cache in dir.
func program(t *testing.T, a *account, dir string) *Client {
	t.Helper()
	c, _ := connect(t, a.ServeHTTP)
	p, err := c.profile(bg)
	if err != nil {
		t.Fatal(err)
	}
	if c.cache, err = openCache(dir, p.EmailAddress); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.cache.db.Close() })
	return c
}

// query lists and fetches everything, and returns how many mails were read from
// Gmail. The result must be what Gmail has now.
func query(t *testing.T, a *account, c *Client) (gets int) {
	t.Helper()
	before := a.gets
	ids, _, err := c.List(bg, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Fetch(bg, ids, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(a.labels) {
		t.Errorf("got %d mails, want %d", len(got), len(a.labels))
	}
	for _, m := range got {
		names := strings.Fields(strings.ReplaceAll(strings.Join(a.labels[m.ID], " "), "Label_1", "Work"))
		slices.Sort(names)
		want := strings.Join(names, " ")
		if l := strings.Join(m.Labels, " "); l != want {
			t.Errorf("%s has labels %q, want %q", m.ID, l, want)
		}
		if m.Sender != "A <a@x.com>" || m.Recipient != "b@x.com" || m.Subject != "Subject "+m.ID ||
			m.ThreadID != "t"+m.ID || m.Size != 7 || m.Date.UnixMilli() != 1700000000123 {
			t.Errorf("got %+v", m)
		}
	}
	return a.gets - before
}

func expect(t *testing.T, what string, got, want int) {
	t.Helper()
	if got != want {
		t.Errorf("%s: read %d mails from Gmail, want %d", what, got, want)
	}
}

func TestCache(t *testing.T) {
	a, dir := newAccount(30), t.TempDir()
	c := program(t, a, dir)
	expect(t, "first run", query(t, a, c), 30)
	expect(t, "again", query(t, a, c), 0)

	a.change("m01", nil, []string{"UNREAD"})
	a.change("m02", []string{"Label_1"}, []string{"INBOX"})
	a.change("m03", []string{"Label_1"}, nil)
	a.change("m03", nil, []string{"Label_1"})
	a.delete("m04")
	a.mu.Lock()
	a.labels["new"] = []string{"INBOX"}
	a.mu.Unlock()
	expect(t, "after changes", query(t, a, c), 1)

	// Another program start, and changes made while none was running.
	a.change("m05", nil, []string{"UNREAD", "INBOX"})
	c = program(t, a, dir)
	expect(t, "restarted", query(t, a, c), 0)

	// The change log no longer reaches back.
	a.change("m06", []string{"Label_1"}, []string{"UNREAD"})
	a.oldest = a.version - 1
	expect(t, "old cache", query(t, a, c), 0)
	a.change("m06", nil, []string{"Label_1"})
	expect(t, "after an old cache", query(t, a, c), 0)

	have, err := c.Cached(bg, []string{"nope", "m01", "m04"})
	if err != nil || !slices.Equal(have, []string{"m01"}) {
		t.Errorf("cached: %v, %v", have, err)
	}
}

func TestCacheKeepsNoBodies(t *testing.T) {
	a, dir := newAccount(3), t.TempDir()
	c := program(t, a, dir)
	query(t, a, c)
	for range 2 {
		m, err := c.Fetch(bg, []string{"m00"}, true)
		if err != nil || m[0].Body != "secret body" {
			t.Fatalf("got %+v, %v", m, err)
		}
	}
	expect(t, "bodies", a.gets, 3+2)
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 1 || filepath.Base(files[0]) != "me@x.com.db" {
		t.Errorf("files: %v", files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil || !bytes.Contains(data, []byte("Subject m00")) || bytes.Contains(data, []byte("secret body")) {
		t.Errorf("the file must hold subjects and no bodies: %v", err)
	}
	if st, _ := os.Stat(files[0]); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	var secure int
	if err := c.cache.db.QueryRow("PRAGMA secure_delete").Scan(&secure); err != nil || secure != 1 {
		t.Errorf("secure_delete = %d, %v", secure, err)
	}
	a.delete("m00")
	query(t, a, c)
	if data, err := os.ReadFile(files[0]); err != nil || bytes.Contains(data, []byte("Subject m00")) {
		t.Errorf("deleted subject still on disk: %v", err)
	}
}

func onDisk(t *testing.T, dir, text string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "me@x.com.db"))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(data, []byte(text))
}

// A mailsql that is running must go on working when another clears the cache.
func TestClearCacheWhileRunning(t *testing.T) {
	a, dir := newAccount(30), t.TempDir()
	c := program(t, a, dir)
	query(t, a, c)
	for _, change := range []func(){func() {}, func() { a.change("m01", nil, []string{"UNREAD"}) }} {
		if err := ClearCache(dir); err != nil {
			t.Fatal(err)
		}
		if n := onDisk(t, dir, "Subject"); n != 0 {
			t.Errorf("%d subjects left on disk", n)
		}
		change()
		expect(t, "cleared", query(t, a, c), 30)
		expect(t, "after clearing", query(t, a, c), 0)
	}
	// Cleared between listing and reading.
	ids, _, err := c.List(bg, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(bg, ids[:1], false); err != nil {
		t.Fatal(err)
	}
	if err := ClearCache(dir); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Fetch(bg, ids, false); err != nil || len(got) != 30 {
		t.Errorf("got %d mails, %v", len(got), err)
	}
	expect(t, "cleared before reading", query(t, a, c), 0)
	if err := ClearCache(filepath.Join(dir, "none")); err != nil {
		t.Error(err)
	}
}

// Caches from before secure_delete still hold deleted mails. They are cleaned
// once, without reading the other mails again.
func TestOldCacheIsWiped(t *testing.T) {
	a, dir := newAccount(90), t.TempDir()
	c := program(t, a, dir)
	if _, err := c.cache.db.Exec("PRAGMA secure_delete = off; PRAGMA application_id = 0"); err != nil {
		t.Fatal(err)
	}
	query(t, a, c)
	for i := range 45 {
		a.delete(fmt.Sprintf("m%02d", 2*i))
	}
	query(t, a, c)
	if n := onDisk(t, dir, "Subject"); n <= 45 {
		t.Fatalf("%d subjects on disk, so there is nothing to wipe", n)
	}
	c = program(t, a, dir)
	if n := onDisk(t, dir, "Subject"); n != 45 {
		t.Errorf("%d subjects on disk, want 45", n)
	}
	expect(t, "wiped", query(t, a, c), 0)
	var id int
	if err := c.cache.db.QueryRow("PRAGMA application_id").Scan(&id); err != nil || id != 1 {
		t.Errorf("application_id = %d, %v", id, err)
	}
}

// What was read before a query stopped is not read again.
func TestCacheAfterStop(t *testing.T) {
	a := newAccount(100)
	c := program(t, a, t.TempDir())
	e := &engine.Engine{Mailbox: c}
	p, err := e.NewPlan("SELECT sender FROM mail")
	if err != nil {
		t.Fatal(err)
	}
	a.failAt = 50
	if _, err := e.Select(bg, p); err == nil {
		t.Fatal("no error")
	}
	cost, err := e.Cost(bg, p)
	if err != nil || cost.Messages != 100 || cost.Cached != 40 {
		t.Errorf("cost %+v, %v", cost, err)
	}
	var steps []engine.Progress
	e.OnFetch = func(p engine.Progress) { steps = append(steps, p) }
	before := a.gets
	r, err := e.Select(bg, p)
	if err != nil || len(r.Rows) != 100 || r.Fetched != 100 || r.Cached != 40 {
		t.Fatalf("got %+v, %v", r, err)
	}
	expect(t, "second try", a.gets-before, 60)
	if len(steps) != 5 || steps[1].Done != 40 {
		t.Errorf("progress %+v", steps)
	}
}

// Two programs share a cache file. A mail that changes between being read by one
// and a sync by the other must not end up with old labels for good.
func TestCacheShared(t *testing.T) {
	a, dir := newAccount(5), t.TempDir()
	one, two := program(t, a, dir), program(t, a, dir)
	var once sync.Once
	a.onGet = func(string) {
		once.Do(func() {
			for i := range 5 {
				a.change(fmt.Sprintf("m%02d", i), []string{"Label_1"}, nil)
			}
			if err := two.sync(bg); err != nil {
				t.Error(err)
			}
		})
	}
	ids, _, _ := one.List(bg, "", 0)
	if _, err := one.Fetch(bg, ids, false); err != nil {
		t.Fatal(err)
	}
	a.onGet = nil
	query(t, a, two)
	expect(t, "in step again", query(t, a, one), 0)
}

func TestCacheErrors(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "me@x.com.db"), bytes.Repeat([]byte("not a database "), 100), 0o600)
	if _, err := openCache(dir, "me@x.com"); err == nil || !strings.Contains(err.Error(), "--no-cache") {
		t.Errorf("got %v", err)
	}
	// Another version's file is replaced.
	c, err := openCache(dir, "other@x.com")
	if err != nil {
		t.Fatal(err)
	}
	c.db.Exec("DROP TABLE state; PRAGMA user_version = 99")
	c.db.Close()
	if c, err = openCache(dir, "other@x.com"); err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	if h, err := c.history(bg); h != 0 || err != nil {
		t.Errorf("got %d, %v", h, err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := c.get(ctx, []string{"x"}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if err := c.apply(bg, 0, math.MaxInt64+1, nil); err == nil || !strings.Contains(err.Error(), "overflows") {
		t.Errorf("overflowing history ID: got %v", err)
	}
}

// A DELETE from start to end, with a cache that must notice it.
func TestDeleteLive(t *testing.T) {
	a := newAccount(10)
	e := &engine.Engine{Mailbox: program(t, a, t.TempDir()), MaxDelete: 5}
	p, err := e.NewPlan("DELETE FROM mail WHERE id IN ('m01', 'm03')")
	if err != nil {
		t.Fatal(err)
	}
	pr, err := e.PreviewDelete(bg, p)
	if err != nil {
		t.Fatal(err)
	}
	a.change("m05", []string{"Label_1"}, nil) // not part of it, whatever happens now
	if err := e.Trash(bg, pr); err != nil {
		t.Fatal(err)
	}
	for id, labels := range a.labels {
		if slices.Contains(labels, "TRASH") != (id == "m01" || id == "m03") {
			t.Errorf("%s: %v", id, labels)
		}
	}
	q, err := e.NewPlan("SELECT id FROM mail WHERE labels NOT LIKE '%TRASH%'")
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Select(bg, q)
	if err != nil || len(r.Rows) != 8 || r.Cached != 8 {
		t.Errorf("got %+v, %v", r, err)
	}
	if p, err = e.NewPlan("DELETE FROM mail WHERE unread"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PreviewDelete(bg, p); err == nil {
		t.Error("went over MaxDelete")
	}
}

func TestInbox(t *testing.T) {
	a := newAccount(30)
	a.change("m00", nil, []string{"INBOX"}) // archived
	dir := t.TempDir()
	c := program(t, a, dir)
	inbox := func(c *Client, want engine.Inbox) {
		t.Helper()
		gets := a.gets
		got, err := c.Inbox(t.Context())
		if err != nil || got != want {
			t.Errorf("got %+v, %v, want %+v", got, err, want)
		}
		expect(t, "mails read to count the inbox", a.gets-gets, 0)
	}
	inbox(c, engine.Inbox{Mails: 29})
	if _, _, err := c.List(t.Context(), "", 0); err != nil { // a query starts with this
		t.Fatal(err)
	}
	if _, err := c.Fetch(t.Context(), []string{"m00", "m01", "m02"}, false); err != nil {
		t.Fatal(err)
	}
	inbox(c, engine.Inbox{Mails: 29, Sized: 2, Bytes: 14})
	if err := c.Trash(t.Context(), []string{"m01"}); err != nil {
		t.Fatal(err)
	}
	inbox(c, engine.Inbox{Mails: 28, Sized: 1, Bytes: 7})
	inbox(&Client{svc: c.svc, sleep: c.sleep, limit: limiter{max: engine.UnitsPerMinute, sleep: c.sleep}}, // --no-cache
		engine.Inbox{Mails: 28})
}
