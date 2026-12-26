package engine_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zlidime/mailsql/internal/engine"
	"github.com/zlidime/mailsql/internal/fake"
)

// big is a mailbox with a few large senders and many small ones.
func big() *fake.Mailbox {
	m := &fake.Mailbox{}
	day := time.Date(2024, 5, 1, 12, 30, 0, 0, time.UTC)
	add := func(from string, n int) {
		for range n {
			i := len(m.Messages)
			m.Messages = append(m.Messages, fake.Message{ID: fmt.Sprintf("m%05d", i), From: from,
				Date: day.Add(time.Duration(i*7919%5000) * time.Hour), Labels: []string{"UNREAD"}[:i%2]})
		}
	}
	add("Jobs <jobs@big.example>", 2000)
	add("Jobs, too <JOBS@big.example>", 500)
	add("News <news@big.example>", 900)
	add("Other News <my-news@big.example>", 300) // Gmail finds it for news@ too
	add("nobody", 5)
	for i := range 60 {
		add(fmt.Sprintf("S%d <s@small%d.example>", i, i), 1+i%3)
	}
	return m
}

func TestQuick(t *testing.T) {
	for _, sql := range []string{
		`SELECT address, count(*) FROM mail GROUP BY address ORDER BY 2 DESC, 1`,
		`SELECT domain, count(*) FROM mail WHERE (unread) AND domain LIKE '%big%' GROUP BY 1 ORDER BY 1`,
		`SELECT address, count(*) n FROM mail m WHERE NOT m.unread AND date >= '2024-06' AND date<'2024-10-01' GROUP BY 1 HAVING n > 1 ORDER BY 1`,
		`SELECT count(*) FROM mail WHERE unread`,
		`SELECT DISTINCT domain FROM mail ORDER BY 1`,
		`SELECT id, address FROM mail WHERE unread OR date BETWEEN '2024-06-01' AND '2024-08' ORDER BY 1`,
	} {
		m := big()
		e := newEngine(m)
		r := query(t, e, sql)
		exact := newEngine(big())
		exact.Exact = true
		x := query(t, exact, sql)
		if !r.Approximate || x.Approximate {
			t.Errorf("%s: approximate %v and %v", sql, r.Approximate, x.Approximate)
		}
		if !reflect.DeepEqual(r.Rows, x.Rows) || !reflect.DeepEqual(r.Columns, x.Columns) || r.Fetched != x.Fetched {
			t.Errorf("%s:\n got %.300v\nwant %.300v", sql, r.Rows, x.Rows)
		}
		units := len(m.Fetched)*engine.GetUnits + len(m.Searches)*engine.ListUnits*2
		if most := x.Fetched * engine.GetUnits / 5; units > most || len(m.Fetched) != r.Read {
			t.Errorf("%s: %d mails read (says %d) and %d lists, %d units", sql, len(m.Fetched), r.Read, len(m.Searches), units)
		}
		if c, err := e.Cost(context.Background(), plan(t, e, sql)); err != nil || !c.Quick {
			t.Errorf("%s: cost %+v, %v", sql, c, err)
		}
	}
}

func TestNotQuick(t *testing.T) {
	for _, sql := range []string{
		`SELECT sender, count(*) FROM mail GROUP BY 1`,
		`SELECT address, max(date) FROM mail GROUP BY 1`,
		`SELECT address FROM mail WHERE size > 5`,
		`SELECT address FROM mail WHERE subject LIKE '%x%' OR unread`,
		`SELECT address FROM mail WHERE has_attachment OR unread OR 1`,
		`SELECT address FROM mail WHERE date > 'junk' OR unread`,
		`SELECT address FROM mail WHERE date BETWEEN 'junk' AND '2025'`,
		`SELECT address FROM mail WHERE date = '2024-05-01 12:00:00' OR unread`,
		`SELECT address FROM mail WHERE unread OR address LIKE '%big%'`,
		`SELECT a.address FROM mail a JOIN mail b ON a.id = b.id`,
		`SELECT address FROM mail WHERE unread UNION ALL SELECT address FROM mail WHERE NOT unread`,
		`SELECT address, count(*) FROM mail WHERE address IN (SELECT address FROM mail WHERE unread) GROUP BY 1`,
		`WITH c(x) AS (SELECT 'jobs@big.example') SELECT address, count(*) FROM mail WHERE address = (SELECT x FROM c) GROUP BY 1`,
	} {
		if r := query(t, newEngine(big()), sql); r.Approximate {
			t.Errorf("%s: approximate", sql)
		}
	}
	e := newEngine(big())
	e.Strict = true
	if query(t, e, `SELECT address FROM mail`).Approximate {
		t.Error("approximate with --strict")
	}
	if query(t, newEngine(small()), `SELECT address FROM mail`).Approximate {
		t.Error("approximate for a few mails")
	}
}

// halfCached has some mails in its cache.
type halfCached struct{ *fake.Mailbox }

func (halfCached) Cached(_ context.Context, ids []string) (have []string, err error) {
	for _, id := range ids {
		if strings.HasSuffix(id, "3") {
			have = append(have, id)
		}
	}
	return have, nil
}

func TestQuickWithCache(t *testing.T) {
	const sql = `SELECT address, count(*) FROM mail GROUP BY address ORDER BY 2 DESC, 1`
	r := query(t, newEngine(halfCached{big()}), sql)
	exact := newEngine(big())
	exact.Exact = true
	if !r.Approximate || !reflect.DeepEqual(r.Rows, query(t, exact, sql).Rows) || r.Cached < 300 || r.Read > 200 {
		t.Errorf("read %d, cached %d, rows %.200v", r.Read, r.Cached, r.Rows)
	}
}

// If every sender is different, sorting by sender does not pay and must stop.
func TestQuickGivesUp(t *testing.T) {
	m := &fake.Mailbox{}
	for i := range 1000 {
		m.Messages = append(m.Messages, fake.Message{ID: fmt.Sprint(i), From: fmt.Sprintf("a@x%d.example", i)})
	}
	r := query(t, newEngine(m), `SELECT address FROM mail`)
	if len(r.Rows) != 1000 || r.Read != 1000 || len(m.Searches) > 50 {
		t.Errorf("%d rows, %d read, %d lists", len(r.Rows), r.Read, len(m.Searches))
	}
}

// loose finds too much for one sender, as Gmail might.
type loose struct {
	*fake.Mailbox
	extra []string
	fail  bool
}

func (m loose) List(ctx context.Context, search string, limit int) ([]string, bool, error) {
	ids, more, err := m.Mailbox.List(ctx, search, limit)
	if strings.Contains(search, `"news@big`) {
		if m.fail {
			return nil, false, errors.New("no")
		}
		ids = append(ids, m.extra...)
	}
	return ids, more, err
}

// Nothing may be trashed on Gmail's word alone.
func TestCheck(t *testing.T) {
	ctx := context.Background()
	const sql = `SELECT address, count(*) FROM mail WHERE date < '2024-08-01' GROUP BY address ORDER BY 2 DESC, 1`
	box := big()
	var extra []string // of small senders: they are really from someone else
	for _, x := range box.Messages[3705:] {
		extra = append(extra, x.ID)
	}
	e := newEngine(loose{Mailbox: box, extra: extra})
	r := query(t, e, sql)
	i := slices.IndexFunc(r.Rows, func(row []any) bool { return row[0] == "news@big.example" })
	picked := r.Behind[i]
	if !slices.ContainsFunc(picked, func(id string) bool { return slices.Contains(extra, id) }) {
		t.Fatal("the test does not put a wrong mail in the group")
	}
	e.MaxDelete = 5000
	if _, err := e.PreviewIDs(r, picked); err == nil {
		t.Error("previewed mails that were not checked")
	}
	c, kept, err := e.Check(ctx, r, picked)
	if err != nil {
		t.Fatal(err)
	}
	if c.Read <= r.Read || c.Cached != r.Cached {
		t.Errorf("Read/Cached not updated after Check: before (%d, %d), after (%d, %d)", r.Read, r.Cached, c.Read, c.Cached)
	}
	var want []string
	for _, x := range box.Messages {
		if x.From == "News <news@big.example>" && x.Date.Before(time.Date(2024, 7, 31, 22, 0, 0, 0, time.UTC)) {
			want = append(want, x.ID)
		}
	}
	slices.Sort(kept)
	if !slices.Equal(kept, want) {
		t.Errorf("kept %d of %d, want %d", len(kept), len(picked), len(want))
	}
	pr, err := e.PreviewIDs(c, kept)
	if err != nil || len(pr.IDs) != len(want) || pr.Rows[0][1] != "News <news@big.example>" {
		t.Errorf("got %v", err)
	}
	if len(kept) < len(picked) {
		if _, err := e.PreviewIDs(c, picked); err == nil {
			t.Error("previewed a mail that failed the check")
		}
	}

	e = newEngine(loose{Mailbox: big(), fail: true})
	if _, err := e.Select(ctx, plan(t, e, sql)); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want the error of the list", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.Select(stopped, plan(t, e, sql)); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want cancelled", err)
	}
}

// Gmail cannot search for an address without letters or digits. Without a search
// for it, all mails would be listed, and unknown ones counted for that address.
// It has to be in the cache for that: then it is known before the small senders.
func TestQuickPunctuationAddress(t *testing.T) {
	box := func() *fake.Mailbox {
		m := big()
		for i := range 40 {
			m.Messages = append(m.Messages, fake.Message{ID: fmt.Sprintf("p%d-3", i), From: "!@!",
				Date: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)})
		}
		return m
	}
	const sql = `SELECT address, count(*) FROM mail GROUP BY 1 ORDER BY 2 DESC, 1`
	r := query(t, newEngine(halfCached{box()}), sql)
	exact := newEngine(box())
	exact.Exact = true
	if x := query(t, exact, sql); !r.Approximate || !reflect.DeepEqual(r.Rows, x.Rows) {
		t.Errorf("got %.300v, want %.300v", r.Rows, x.Rows)
	}
}

// A mail that disappears before its spot check must not stay under a guessed sender.
type vanishOnSpot struct {
	*fake.Mailbox
	vanished string
}

func (v *vanishOnSpot) Fetch(ctx context.Context, ids []string, body bool) ([]engine.Message, error) {
	// Only drop the mail during the spot check (when it is fetched alone after
	// other fetches have already happened).
	if v.vanished == "" && len(v.Fetched) >= 20 && len(ids) > 0 {
		v.vanished = ids[0]
		v.Messages = slices.DeleteFunc(v.Messages, func(m fake.Message) bool { return m.ID == v.vanished })
	}
	return v.Mailbox.Fetch(ctx, ids, body)
}

func TestQuickVanishedOnSpotCheck(t *testing.T) {
	v := &vanishOnSpot{Mailbox: big()}
	r := query(t, newEngine(v), `SELECT id FROM mail WHERE address = 'jobs@big.example'`)
	if v.vanished == "" {
		t.Fatal("spot check never triggered")
	}
	for _, row := range r.Rows {
		if row[0] == v.vanished {
			t.Errorf("kept vanished mail %s", v.vanished)
		}
	}
}
