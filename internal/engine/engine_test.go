package engine_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/zlidime/mailsql/internal/engine"
	"github.com/zlidime/mailsql/internal/fake"
)

var belgrade = func() *time.Location {
	l, err := time.LoadLocation("Europe/Belgrade")
	if err != nil {
		panic(err)
	}
	return l
}()

func newEngine(m engine.Mailbox) *engine.Engine {
	return &engine.Engine{Mailbox: m, MaxDelete: 500, Location: belgrade}
}

func plan(t *testing.T, e *engine.Engine, sql string) *engine.Plan {
	t.Helper()
	p, err := e.NewPlan(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return p
}

func unix(s string) int64 {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, belgrade)
	if err != nil {
		panic(err)
	}
	return t.Unix()
}

func TestTranslate(t *testing.T) {
	jan1 := unix("2024-01-01 00:00:00")
	after, before := fmt.Sprintf("after:%d", jan1-1), fmt.Sprintf("before:%d", jan1+1)
	for _, c := range []struct{ where, want string }{
		// text
		{`sender LIKE '%Vlada%'`, `from:Vlada`},
		{`subject LIKE '%x%'`, `subject:x`},
		// size, with room because Gmail may measure it differently
		{`size > 1000000`, `larger:899000`},
		{`1e6 <= size`, `larger:899000`},
		{`size > 5 * 1024 * 1024`, `larger:4717592`},
		{`size < 1000000`, `smaller:1101001`},
		{`size BETWEEN 1000000 AND 2000000`, `larger:899000 smaller:2201001`},
		{`size = 1000000`, `larger:899000 smaller:1101001`},
		{`size > 1000000 AND has_attachment`, `larger:899000 has:attachment`},
		{`size > 1000000 OR unread`, `{larger:899000 is:unread}`},
		{`size > 100`, ``},
		{`size > '1000000'`, ``},
		{`size > -5 OR size < 0`, ``},
		{`size <> 1000000`, ``},
		{`NOT size > 1000000`, ``},
		{`size NOT BETWEEN 1000000 AND 2000000`, ``},
		{`size > date`, ``},
		// more text
		{`body LIKE '%invoice%'`, `invoice`},
		{`recipient LIKE '%x%'`, `{to:x cc:x bcc:x}`},
		{`recipient LIKE '%a@x.com, b%'`, `{to:"a@x.com" cc:"a@x.com" bcc:"a@x.com"} {to:b cc:b bcc:b}`},
		{`body LIKE '%invoice%' AND sender LIKE '%Vlada%'`, `from:Vlada invoice`},
		{`body LIKE '%foo%bar%'`, `foo bar`},
		{`body LIKE '%in_oice%'`, ``},
		{`body LIKE '%a!_b%' ESCAPE '!'`, `"a_b"`},
		{`body LIKE '%'`, ``},
		{`body LIKE '%!!%'`, ``},
		{`body NOT LIKE '%x%'`, ``},
		{`body GLOB '*x*'`, ``},
		{`sender LIKE subject`, ``},
		{`sender = 'Ana <ana@x.com>'`, `from:"ana@x.com"`},
		{`sender IN ('a@x.com', 'b@x.com')`, `{from:"a@x.com" from:"b@x.com"}`},
		{`sender NOT IN ('a@x.com')`, ``},
		{`address = 'Ana@x.com'`, `from:"Ana@x.com"`},
		{`address LIKE '%@x.com'`, `from:"@x.com"`},
		{`address <> 'a@x.com'`, ``},
		{`address = ''`, ``},
		{`domain = 'x.com'`, `from:"x.com"`},
		{`domain IN ('x.com', 'y.com')`, `{from:"x.com" from:"y.com"}`},
		{`domain LIKE '%linkedin%'`, `from:linkedin`},
		{`NOT domain = 'x.com'`, ``},
		{`domain = ''`, ``},
		// quoting
		{`body LIKE '%two words%'`, `"two words"`},
		{`body LIKE '%x" OR in:trash "%'`, `"x OR in:trash"`},
		{`body LIKE '%in:trash%'`, `"in:trash"`},
		{`body LIKE '%-x%'`, `"-x"`},
		{`body LIKE '%{a}%'`, `"{a}"`},
		{`body LIKE '%OR%'`, `"OR"`},
		{`sender LIKE '%Петровић%'`, `from:Петровић`},
		// dates
		{`date >= '2024-01-01'`, after},
		{`date > '2024-01-01'`, after},
		{`date < '2024-01-01'`, before},
		{`'2024-01-01' > date`, before},
		{`date >= '2024'`, after},
		{`date < '2024-01-01 00:00:00'`, before},
		{`date <= '2024-01-01 00:00:00'`, fmt.Sprintf("before:%d", jan1+2)},
		{`date >= date('2024-01-02', '-1 day')`, after},
		{`date BETWEEN '2024-01-01' AND '2024-01-01'`, fmt.Sprintf("after:%d before:%d", jan1-1, jan1+2)},
		{`date >= '2024-01-01T00:00:00'`, ``},
		{`date >= 'yesterday'`, ``},
		{`date <> '2024-01-01'`, ``},
		// exact conditions
		{`unread`, `is:unread`},
		{`unread = 1`, `is:unread`},
		{`unread = 0`, `-is:unread`},
		{`unread != 1`, `-is:unread`},
		{`unread IS TRUE`, `is:unread`},
		{`unread IS NOT TRUE`, `-is:unread`},
		{`unread = false`, `-is:unread`},
		{`unread = 2`, ``},
		{`has_attachment`, `has:attachment`},
		{`NOT unread`, `-is:unread`},
		{`NOT (NOT unread)`, `is:unread`},
		// AND, OR, NOT
		{`unread AND size > 5`, `is:unread`},
		{`unread OR has_attachment`, `{is:unread has:attachment}`},
		{`unread OR size > 5`, ``},
		{`unread OR (has_attachment AND size > 5)`, `{is:unread has:attachment}`},
		{`unread OR (has_attachment AND body LIKE '%x%')`, `{is:unread (has:attachment x)}`},
		{`(unread OR has_attachment) AND sender LIKE '%x%'`, `{is:unread has:attachment} from:x`},
		{`NOT sender LIKE '%x%'`, ``},
		{`NOT date < '2024-01-01'`, ``},
		{`NOT (unread AND has_attachment)`, `{-is:unread -has:attachment}`},
		{`NOT (unread OR sender LIKE '%x%')`, `-is:unread`},
		{`NOT (unread AND sender LIKE '%x%')`, ``},
		{`CASE WHEN unread THEN 1 END`, ``},
	} {
		p := plan(t, newEngine(nil), "SELECT id FROM mail WHERE "+c.where)
		if got := p.Scans[0].Search; got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.where, got, c.want)
		}
	}
}

func TestStrict(t *testing.T) {
	e := newEngine(nil)
	e.Strict = true
	s := plan(t, e, `SELECT id FROM mail WHERE unread AND sender = 'a' AND body LIKE '%x%' AND size > 1000000`).Scans[0]
	if s.Search != "is:unread" || len(s.Words) != 0 || len(s.Local) != 3 {
		t.Errorf("got %+v", s)
	}
}

func TestScanPerReference(t *testing.T) {
	for _, c := range []struct {
		sql  string
		want []string
	}{
		{`SELECT 1`, nil},
		{`SELECT a.id FROM mail a JOIN mail b ON a.thread_id = b.thread_id WHERE a.unread AND NOT b.unread`,
			[]string{"is:unread", "-is:unread"}},
		{`SELECT a.id FROM mail a LEFT JOIN mail b ON a.id = b.id WHERE a.unread`, []string{"", ""}},
		{`SELECT id FROM mail WHERE unread UNION SELECT id FROM mail WHERE has_attachment`,
			[]string{"is:unread", "has:attachment"}},
		{`WITH u AS (SELECT id FROM mail WHERE unread) SELECT * FROM u`, []string{"is:unread"}},
		{`SELECT id FROM mail m WHERE EXISTS (SELECT 1 FROM mail x WHERE x.unread AND m.has_attachment)`,
			[]string{"", "is:unread"}},
	} {
		var got []string
		for _, s := range plan(t, newEngine(nil), c.sql).Scans {
			got = append(got, s.Search)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n got %q\nwant %q", c.sql, got, c.want)
		}
	}
}

func TestRefused(t *testing.T) {
	for _, sql := range []string{
		``, `SELEC`, `SELECT 1; SELECT 2`,
		`DELETE FROM mail`, `DELETE FROM other WHERE 1`, `DELETE FROM mail WHERE unread RETURNING id`,
		`DELETE FROM mail WHERE unread ORDER BY date LIMIT 1`,
		`UPDATE mail SET unread = 0`, `INSERT INTO mail (id) VALUES (1)`, `DROP TABLE mail`,
		`ATTACH 'x' AS y`, `EXPLAIN UPDATE mail SET unread = 0`,
		`SELECT nope FROM mail`, `SELECT id FROM mail WHERE sender = ?`,
		`WITH mail AS (SELECT 1 AS id) SELECT id FROM mail`,
	} {
		if _, err := newEngine(nil).NewPlan(sql); err == nil {
			t.Errorf("accepted %q", sql)
		}
	}
}

func query(t *testing.T, e *engine.Engine, sql string) *engine.Result {
	t.Helper()
	r, err := e.Select(context.Background(), plan(t, e, sql))
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func ids(r *engine.Result) string {
	var out []string
	for _, row := range r.Rows {
		out = append(out, fmt.Sprint(row[0]))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// everything answers the first search with the whole mailbox and the second,
// which looks up attachments, with every mail that has one. Use it for one query.
type everything struct {
	*fake.Mailbox
	calls int
}

func (m *everything) List(ctx context.Context, _ string, limit int) ([]string, bool, error) {
	m.calls++
	if m.calls == 1 {
		return m.Mailbox.List(ctx, "", limit)
	}
	return m.Mailbox.List(ctx, "has:attachment", limit)
}

// The main rule: searching must give the same rows as reading everything.
func TestNothingMissed(t *testing.T) {
	var edges []fake.Message
	for _, s := range []string{"2024-01-01 00:00:00", "2023-10-29 02:30:00", "2024-03-31 03:00:00"} {
		for _, d := range []int64{-7200, -3600, -1, 0, 1, 3600, 7200} {
			edges = append(edges, fake.Message{ID: fmt.Sprintf("edge%s/%d", s, d), From: "a@x.com",
				Date: time.Unix(unix(s)+d, 999e6), Attachment: d > 0, Labels: []string{"UNREAD"}[:max(0, min(1, d+1))]})
		}
	}
	var wheres []string
	for _, d := range []string{"2024", "2024-01", "2024-01-01", "2024-01-01 00:00:00", "2023-10-29 02:30:00",
		"2023-10-29 03:00", "2024-03-31 02:30:00", "2024-03-31 03", "2024-01-01T00:00:00"} {
		for _, op := range []string{"<", "<=", ">", ">=", "=", "<>"} {
			wheres = append(wheres, fmt.Sprintf("date %s '%s'", op, d))
		}
		wheres = append(wheres, fmt.Sprintf("date BETWEEN '%s' AND '2024-03-31 02:30:00'", d))
	}
	for _, n := range []int{2500, 10000, 31000, 500_000, 1_000_000, 2_000_000} {
		for _, op := range []string{"<", "<=", ">", ">=", "=", "<>"} {
			wheres = append(wheres, fmt.Sprintf("size %s %d", op, n), fmt.Sprintf("NOT size %s %d", op, n))
		}
		wheres = append(wheres, fmt.Sprintf("size BETWEEN %d AND 1200000", n))
	}
	for _, m := range fake.Demo().Messages[:40] {
		wheres = append(wheres, fmt.Sprintf("size = %d", m.Size))
	}
	conds := []string{"unread", "NOT has_attachment", "unread = 0", "size > 10000", "date < '2024-01-01'",
		"sender = 'Daily Deals <deals@shop.example>'", "address = 'NEWS@techweekly.example'",
		"domain IN ('Shop.example', 'x.com')", "recipient LIKE '%demo@example.com%'"}
	for _, a := range conds {
		for _, b := range conds {
			wheres = append(wheres, a+" AND "+b, a+" OR "+b, "NOT ("+a+" AND "+b+")", "NOT ("+a+" OR "+b+")")
		}
	}
	searched, all := fake.Demo(), fake.Demo()
	searched.Messages = append(searched.Messages, edges...)
	all.Messages = append(all.Messages, edges...)
	for _, w := range wheres {
		sql := "SELECT id FROM mail WHERE " + w
		one, two := newEngine(searched), newEngine(&everything{Mailbox: all})
		one.Exact, two.Exact = true, true
		got, want := ids(query(t, one, sql)), ids(query(t, two, sql))
		if got != want {
			t.Errorf("%s: searching and reading everything differ", w)
		}
	}
}

// Running a subquery first must not change the result. --strict never does it.
func TestInnerFirst(t *testing.T) {
	deals := `from:"deals@shop.example"`
	for _, c := range []struct {
		where string
		want  string // last search; "-" if it does not matter
	}{
		{`sender IN (SELECT sender FROM mail WHERE date < '2024-01-01' GROUP BY sender HAVING count(*) > 200)`, deals},
		{`unread AND sender IN (SELECT sender FROM mail GROUP BY 1 HAVING count(*) > 200)`, `is:unread ` + deals},
		{`has_attachment OR sender IN (SELECT sender FROM mail GROUP BY 1 HAVING count(*) > 200)`, "-"},
		{`sender IN (SELECT sender FROM mail GROUP BY 1 ORDER BY count(*) LIMIT 2)`,
			`{from:"jelena@skola.example" from:"billing@host.example"}`},
		{`address IN (SELECT address FROM mail GROUP BY 1 HAVING count(*) > 200)`, deals},
		{`address IN (SELECT upper(address) FROM mail GROUP BY 1 HAVING count(*) > 200)`, deals},
		{`domain IN (SELECT domain FROM mail GROUP BY 1 HAVING count(*) > 200)`, `from:"shop.example"`},
		{`domain NOT IN (SELECT domain FROM mail WHERE unread)`, "-"},
		{`address IN (SELECT domain FROM mail WHERE unread)`, ""},
		// nested, and two in one WHERE
		{`sender IN (SELECT sender FROM mail WHERE sender IN (SELECT sender FROM mail GROUP BY 1 HAVING count(*) > 200))`, deals},
		{`sender IN (SELECT sender FROM mail WHERE unread) AND sender IN (SELECT max(sender) FROM mail)`, "-"},
		// nothing found
		{`sender IN (SELECT sender FROM mail WHERE size < 0)`, `size`},
		{`sender IN (SELECT NULL)`, `size`},
		{`unread AND subject LIKE 'Your%' OR sender IN (SELECT sender FROM mail WHERE size < 0)`, "-"},
		// must not run first, or must not be sent
		{`sender NOT IN (SELECT sender FROM mail WHERE unread)`, "-"},
		{`NOT sender IN (SELECT sender FROM mail WHERE unread)`, "-"},
		{`thread_id IN (SELECT thread_id FROM mail WHERE unread)`, "-"},
		{`sender IN (SELECT 'no address')`, ""},
		{`sender IN (SELECT x.sender FROM mail x WHERE x.id = mail.id AND x.unread)`, "-"},
	} {
		sql := "SELECT id FROM mail WHERE " + c.where
		m := fake.Demo()
		// Fetching no message twice is part of the deal.
		e, strict := newEngine(m), newEngine(fake.Demo())
		strict.Strict = true
		got := ids(query(t, e, sql))
		if want := ids(query(t, strict, sql)); got != want {
			t.Errorf("%s: differs from --strict", c.where)
		}
		last := m.Searches[max(0, len(m.Searches)-1):]
		switch c.want {
		case "-":
		case "size": // only the subquery searched, if anything did
			if len(last) > 0 && len(m.Searches) > 1 || got != "" {
				t.Errorf("%s: searches %q", c.where, m.Searches)
			}
		default:
			if len(last) == 0 || last[0] != c.want {
				t.Errorf("%s: searches %q, want last %q", c.where, m.Searches, c.want)
			}
		}
		if len(m.Fetched) != len(slices.Compact(slices.Sorted(slices.Values(m.Fetched)))) {
			t.Errorf("%s: fetched a message twice", c.where)
		}
	}
}

func TestInnerFirstCorrelated(t *testing.T) {
	for _, sql := range []string{
		`SELECT id FROM mail m WHERE sender IN (SELECT sender FROM mail WHERE thread_id = m.thread_id)`,
		`WITH u AS (SELECT sender FROM mail WHERE unread) SELECT id FROM mail WHERE sender IN (SELECT sender FROM u)`,
		`SELECT id FROM mail, (SELECT 'scan' AS foo) WHERE sender IN (SELECT sender FROM mail WHERE subject = "foo")`,
	} {
		if s := plan(t, newEngine(nil), sql).Scans; slices.ContainsFunc(s, func(s engine.Scan) bool { return s.Later != nil }) {
			t.Errorf("%s: runs its subquery first: %+v", sql, s)
		}
	}
}

func TestTooManySenders(t *testing.T) {
	m := &fake.Mailbox{}
	for i := range 101 {
		m.Messages = append(m.Messages, fake.Message{ID: fmt.Sprint(i), From: fmt.Sprintf("u%d@x.com", i), Labels: []string{"UNREAD"}})
	}
	r := query(t, newEngine(m), `SELECT id FROM mail WHERE sender IN (SELECT sender FROM mail WHERE unread)`)
	if len(r.Rows) != 101 || !slices.Equal(m.Searches, []string{"is:unread", ""}) {
		t.Errorf("%d rows, searches %q", len(r.Rows), m.Searches)
	}
}

func small() *fake.Mailbox {
	day := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	return &fake.Mailbox{Messages: []fake.Message{
		{ID: "1", From: "Ana <ana@x.com>", Subject: "invoice", Body: "see invoice", Date: day, Labels: []string{"UNREAD"}, Attachment: true},
		{ID: "2", From: "Ana <ana@x.com>", Subject: "scan", Body: "einvoice2024", Date: day.Add(time.Hour)},
		{ID: "3", From: "Đorđe Шћепановић <dj@x.com>", Subject: "ČEŠĆE", Body: "ПОЗДРАВ", Date: day.Add(2 * time.Hour)},
		{ID: "4", From: "Bo <bo@x.com>", Subject: "invoice", Date: day, Labels: []string{"TRASH"}},
	}}
}

// Gmail misses substrings; --strict does not. The user is warned.
func TestWordsVersusSubstrings(t *testing.T) {
	const sql = `SELECT id FROM mail WHERE body LIKE '%invoice%'`
	e := newEngine(small())
	if got := ids(query(t, e, sql)); got != "1" {
		t.Errorf("got %q, want the whole word only", got)
	}
	if len(plan(t, e, sql).Scans[0].Words) != 1 {
		t.Error("no warning")
	}
	e.Strict = true
	if got := ids(query(t, e, sql)); got != "1 2" {
		t.Errorf("strict: got %q", got)
	}
}

func TestLikeIgnoresCase(t *testing.T) {
	for _, strict := range []bool{false, true} {
		e := newEngine(small())
		e.Strict = strict
		for _, w := range []string{`subject LIKE '%češće%'`, `sender LIKE '%đORĐE%'`,
			`sender LIKE '%шћепановић%'`, `body LIKE 'поздрав'`} {
			if got := ids(query(t, e, "SELECT id FROM mail WHERE "+w)); got != "3" {
				t.Errorf("strict=%v %s: got %q", strict, w, got)
			}
		}
	}
	for expr, want := range map[string]string{
		`'a%b' LIKE 'a!%b' ESCAPE '!'`: "1", `'axb' LIKE 'a!%b' ESCAPE '!'`: "0",
		`'abcabd' LIKE '%ab_'`: "1", `'' LIKE '%'`: "1", `'' LIKE '_'`: "0", `'ab' LIKE 'a'`: "0",
		`NULL LIKE 'a'`: "<nil>",
	} {
		if got := ids(query(t, newEngine(small()), "SELECT "+expr)); got != want {
			t.Errorf("%s = %s, want %s", expr, got, want)
		}
	}
}

func TestFetchesOnlyWhatIsNeeded(t *testing.T) {
	for _, c := range []struct {
		sql      string
		body     bool
		searches []string
	}{
		{`SELECT sender, count(*) FROM mail GROUP BY 1`, false, []string{""}},
		{`SELECT * FROM mail WHERE unread`, true, []string{"is:unread", "is:unread has:attachment"}},
		{`SELECT m.* FROM mail m`, true, []string{"", "has:attachment"}},
		{`SELECT length(body) FROM mail`, true, []string{""}},
		{`SELECT has_attachment FROM mail`, false, []string{"", "has:attachment"}},
		{`SELECT id FROM mail UNION SELECT thread_id FROM mail`, false, []string{""}},
	} {
		m := small()
		query(t, newEngine(m), c.sql)
		if m.Bodies != c.body || !slices.Equal(m.Searches, c.searches) {
			t.Errorf("%s: bodies %v, searches %q", c.sql, m.Bodies, m.Searches)
		}
		if n := len(m.Fetched); n != len(slices.Compact(slices.Sorted(slices.Values(m.Fetched)))) {
			t.Errorf("%s: fetched a message twice", c.sql)
		}
	}
}

func TestRow(t *testing.T) {
	r := query(t, newEngine(small()), `SELECT * FROM mail WHERE unread`)
	want := []any{"1", "", "Ana <ana@x.com>", "ana@x.com", "x.com", "", "invoice", "2024-05-01 14:00:00", "UNREAD",
		int64(0), int64(1), int64(1), "see invoice"}
	if len(r.Rows) != 1 || !reflect.DeepEqual(r.Rows[0], want) {
		t.Errorf("got %v", r.Rows)
	}
}

const bulkDelete = `DELETE FROM mail WHERE sender IN (
  SELECT sender FROM mail WHERE date < '2024-01-01'
  GROUP BY sender HAVING count(*) > 200);`

func TestDelete(t *testing.T) {
	ctx := context.Background()
	m := fake.Demo()
	e := newEngine(m)
	pr, err := e.PreviewDelete(ctx, plan(t, e, bulkDelete))
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.IDs) != 260 || m.Trashed != nil {
		t.Fatalf("matched %d, trashed %d before confirming", len(pr.IDs), len(m.Trashed))
	}
	// Mail that arrives after the preview must stay.
	late := m.Messages[slices.IndexFunc(m.Messages, func(x fake.Message) bool { return x.ID == pr.IDs[0] })]
	late.ID = "late"
	m.Messages = append(m.Messages, late)
	searches := len(m.Searches)
	if err := e.Trash(ctx, pr); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Trashed, pr.IDs) || len(m.Searches) != searches {
		t.Error("did not trash exactly the previewed messages")
	}
}

func TestDeleteForms(t *testing.T) {
	for sql, want := range map[string]string{
		`DELETE FROM mail WHERE unread`:                  "1",
		`DELETE FROM mail AS m WHERE m.subject = 'scan'`: "2",
		`WITH s AS (SELECT sender FROM mail WHERE unread) DELETE FROM mail WHERE sender IN (SELECT * FROM s)`: "2 1",
		`DELETE FROM mail WHERE subject = 'nothing'`:                                                          "",
	} {
		e := newEngine(small())
		pr, err := e.PreviewDelete(context.Background(), plan(t, e, sql))
		if err != nil || strings.Join(pr.IDs, " ") != want {
			t.Errorf("%s: got %v, %v", sql, pr, err)
		}
	}
}

func TestDeleteLimits(t *testing.T) {
	ctx := context.Background()
	e := newEngine(fake.Demo())
	p := plan(t, e, bulkDelete)
	e.MaxDelete = 259
	if _, err := e.PreviewDelete(ctx, p); err == nil {
		t.Error("went over MaxDelete")
	}
	if err := e.Trash(ctx, &engine.Preview{IDs: make([]string, 260)}); err == nil {
		t.Error("Trash went over MaxDelete")
	}
	e.MaxDelete, e.MaxScan = 500, 300
	if _, err := e.PreviewDelete(ctx, p); err == nil {
		t.Error("accepted a scan that was cut short")
	}
	if r := query(t, e, `SELECT id FROM mail`); !r.Incomplete || len(r.Rows) != 300 {
		t.Error("SELECT did not report a scan that was cut short")
	}
	if _, err := e.PreviewDelete(ctx, plan(t, e, "EXPLAIN DELETE FROM mail WHERE unread")); err == nil {
		t.Error("ran an EXPLAIN")
	}
}

func TestCost(t *testing.T) {
	m := fake.Demo()
	e := newEngine(m)
	c, err := e.Cost(context.Background(), plan(t, e, `EXPLAIN SELECT sender FROM mail`))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(m.Messages); c.Messages != n || c.ListCalls != (n+499)/500 || m.Fetched != nil {
		t.Errorf("got %+v for %d messages", c, n)
	}
}

func TestBehind(t *testing.T) {
	for _, c := range []struct {
		sql     string
		grouped bool
		want    string // IDs per row
	}{
		{`SELECT sender, count(*) FROM mail GROUP BY sender ORDER BY 2 DESC`, true, "2 1|3"},
		{`SELECT count(*) FROM mail WHERE unread`, true, "1"},
		{`SELECT count(*) FROM mail WHERE size < 0`, true, ""},
		{`SELECT subject FROM mail AS "m x" WHERE "m x".unread;`, false, "1"},
		{`SELECT * FROM mail ORDER BY date LIMIT 2`, false, "1|2"},
		{`SELECT max(id, 'a'), (SELECT count(*) FROM mail) FROM mail ORDER BY id`, false, "1|2|3"},
		{`SELECT id, count(*) OVER () AS n FROM mail ORDER BY id`, false, "1|2|3"},
		{`WITH u AS (SELECT 1) SELECT id FROM mail WHERE sender IN (SELECT sender FROM mail WHERE unread) ORDER BY id`, false, "1|2"},
		{`SELECT DISTINCT sender FROM mail`, false, "unknown"},
		{`SELECT a.id FROM mail a JOIN mail b ON a.id = b.id`, false, "unknown"},
		{`SELECT id FROM mail UNION SELECT id FROM mail`, false, "unknown"},
		{`SELECT id FROM (SELECT id FROM mail)`, false, "unknown"},
	} {
		r := query(t, newEngine(small()), c.sql)
		got := "unknown"
		if r.Behind != nil {
			var rows []string
			for _, ids := range r.Behind {
				rows = append(rows, strings.Join(ids, " "))
			}
			got = strings.Join(rows, "|")
		}
		if got != c.want || r.Grouped != c.grouped {
			t.Errorf("%s: got %s, grouped %v", c.sql, got, r.Grouped)
		}
		if len(r.Rows) > 0 && len(r.Rows[0]) != len(r.Columns) {
			t.Errorf("%s: %d columns, %d values", c.sql, len(r.Columns), len(r.Rows[0]))
		}
	}
}

// What a subquery misses can make a DELETE take too much.
func TestDeleteWithTextInSubquery(t *testing.T) {
	e := newEngine(small())
	for _, sub := range []string{
		`body LIKE '%invoice%'`,
		`subject = 'invoice'`,
		`body = 'see invoice'`,
		`size > 1000000`,
		`domain = 'x.com'`,
		`address IN ('ana@x.com', 'bo@x.com')`,
		`address IN (SELECT address FROM mail WHERE unread)`,
		`thread_id IN (SELECT thread_id FROM mail WHERE domain IN (SELECT domain FROM mail WHERE unread))`,
	} {
		for _, in := range []string{"NOT IN", "IN"} { // only IN runs its subquery first
			where := ` FROM mail WHERE sender ` + in + ` (SELECT sender FROM mail WHERE ` + sub + ` GROUP BY 1 HAVING count(*) < 5)`
			if _, err := e.NewPlan("DELETE" + where); err == nil || !strings.Contains(err.Error(), "--strict") {
				t.Errorf("%s %s: got %v", in, sub, err)
			}
			plan(t, e, "SELECT id"+where)
			plan(t, e, "EXPLAIN DELETE"+where)
			strict := newEngine(small())
			strict.Strict = true
			plan(t, strict, "DELETE"+where)
		}
	}
	plan(t, e, `DELETE FROM mail WHERE body LIKE '%invoice%'`)
	plan(t, e, `DELETE FROM mail WHERE body LIKE '%x%' AND sender IN (SELECT sender FROM mail WHERE unread)`)
	plan(t, e, `DELETE FROM mail WHERE sender NOT IN (SELECT sender FROM mail WHERE subject = 'invoice' OR size > 5)`)
	e.Strict = true
	const where = ` FROM mail WHERE sender NOT IN (SELECT sender FROM mail WHERE body LIKE '%invoice%')`
	pr, err := e.PreviewDelete(context.Background(), plan(t, e, "DELETE"+where))
	if err != nil || !slices.Equal(pr.IDs, []string{"3"}) {
		t.Errorf("got %+v, %v", pr, err)
	}
}

type bodySpy struct {
	*fake.Mailbox
	metaIDs map[string]bool
	bodyIDs map[string]bool
}

func (b *bodySpy) Fetch(ctx context.Context, ids []string, body bool) ([]engine.Message, error) {
	for _, id := range ids {
		if body {
			b.bodyIDs[id] = true
		} else {
			b.metaIDs[id] = true
		}
	}
	return b.Mailbox.Fetch(ctx, ids, body)
}

// An inner subquery that does not use body must fetch metadata only, even when
// the outer query needs bodies.
func TestInnerMetadataOnly(t *testing.T) {
	spy := &bodySpy{Mailbox: fake.Demo(), metaIDs: map[string]bool{}, bodyIDs: map[string]bool{}}
	e := newEngine(spy)
	r := query(t, e, `SELECT body FROM mail WHERE sender IN (
		SELECT sender FROM mail WHERE date < '2024-01-01' GROUP BY sender HAVING count(*) > 200)`)
	if len(r.Rows) != 260 || fmt.Sprint(r.Rows[0][0]) == "" {
		t.Fatalf("got %d rows, first body %q", len(r.Rows), r.Rows[0][0])
	}
	if len(spy.bodyIDs) != 260 || len(spy.metaIDs) <= 260 {
		t.Errorf("fetched %d bodies and %d metadata, want 260 bodies and >260 metadata", len(spy.bodyIDs), len(spy.metaIDs))
	}
	// If the inner subquery already fetched bodies, the outer query must reuse them.
	spy2 := &bodySpy{Mailbox: fake.Demo(), metaIDs: map[string]bool{}, bodyIDs: map[string]bool{}}
	e2 := newEngine(spy2)
	r2 := query(t, e2, `SELECT body FROM mail WHERE sender IN (
		SELECT sender FROM mail WHERE body LIKE '%discounts%' GROUP BY sender HAVING count(*) > 200)`)
	if len(r2.Rows) != 260 || len(spy2.bodyIDs) != 260 || len(spy2.metaIDs) != 0 {
		t.Errorf("inner with body: %d rows, %d bodies, %d metadata", len(r2.Rows), len(spy2.bodyIDs), len(spy2.metaIDs))
	}
	if len(spy2.Fetched) != len(slices.Compact(slices.Sorted(slices.Values(spy2.Fetched)))) {
		t.Error("fetched a message twice when inner already fetched bodies")
	}
}

// cachedBox has the metadata of every mail in its cache.
type cachedBox struct{ *fake.Mailbox }

func (cachedBox) Cached(_ context.Context, ids []string) ([]string, error) { return ids, nil }

// EXPLAIN must not promise fewer calls than the query then makes, also when a
// subquery reads mails that are read again with their bodies.
func TestCostIsUpperBound(t *testing.T) {
	const unread = `SELECT sender FROM mail WHERE unread`
	for _, c := range []struct {
		sql            string
		exact          bool
		cached         int // of the messages used, how many come from a full cache alone
		gets, bodyGets int // if exact
	}{
		{`SELECT sender FROM mail WHERE unread`, true, 391, 391, 0},
		{`SELECT body FROM mail WHERE unread`, true, 0, 0, 391},
		{`SELECT body FROM mail WHERE unread AND sender IN (` + unread + `)`, true, 0, 391, 391},
		{`SELECT subject FROM mail WHERE unread AND sender IN (` + unread + `)`, true, 391, 391, 0},
		{`SELECT body FROM mail WHERE sender IN (SELECT sender FROM mail WHERE date < '2024-01-01'
			GROUP BY 1 HAVING count(*) > 200)`, false, 168, 0, 0},
		{`SELECT id FROM mail WHERE sender IN (SELECT sender FROM mail WHERE body LIKE '%discounts%')`, false, 0, 0, 0},
		{`SELECT body FROM mail WHERE sender IN (SELECT sender FROM mail WHERE sender IN (` + unread + `))`, false, 0, 0, 0},
	} {
		m := fake.Demo()
		spy := &bodySpy{Mailbox: m, metaIDs: map[string]bool{}, bodyIDs: map[string]bool{}}
		e := newEngine(spy)
		cost, err := e.Cost(context.Background(), plan(t, e, c.sql))
		if err != nil {
			t.Fatal(err)
		}
		query(t, e, c.sql)
		gets, bodyGets := len(spy.metaIDs), len(spy.bodyIDs)
		if cost.Gets < gets || cost.BodyGets < bodyGets {
			t.Errorf("%s: promised %d + %d calls, made %d + %d", c.sql, cost.Gets, cost.BodyGets, gets, bodyGets)
		}
		if c.exact && (cost.Gets != c.gets || cost.BodyGets != c.bodyGets) {
			t.Errorf("%s: cost %+v", c.sql, cost)
		}

		e = newEngine(cachedBox{fake.Demo()})
		r := query(t, e, c.sql)
		if r.Cached != c.cached {
			t.Errorf("%s: says %d of %d mails came from the cache, want %d", c.sql, r.Cached, r.Fetched, c.cached)
		}
		if cost, _ := e.Cost(context.Background(), plan(t, e, c.sql)); cost.Gets != 0 {
			t.Errorf("%s: with everything cached, cost %+v", c.sql, cost)
		}
	}
}

func TestAddressAndDomain(t *testing.T) {
	m := &fake.Mailbox{}
	want := map[string][2]string{
		"Ana <Ana@X.com>":                   {"ana@x.com", "x.com"},
		"b@x.com":                           {"b@x.com", "x.com"},
		"me@home via List <list@y.com>":     {"list@y.com", "y.com"},
		"Ana <a@x.com>, Bo <bo@mail.z.com>": {"bo@mail.z.com", "mail.z.com"},
		"Ana<c@x.com>":                      {"c@x.com", "x.com"},
		"no address":                        {"", ""},
		"Team @example":                     {"", ""},
		"Foo @work <noemail>":               {"", ""},
		"@x.com":                            {"", ""},
		"broken@":                           {"", ""},
		"":                                  {"", ""},
	}
	for from := range want {
		m.Messages = append(m.Messages, fake.Message{ID: from, From: from})
	}
	e := newEngine(m)
	for _, row := range query(t, e, `SELECT sender, address, domain FROM mail`).Rows {
		if w := want[row[0].(string)]; row[1] != w[0] || row[2] != w[1] {
			t.Errorf("%q: got %q, %q", row[0], row[1], row[2])
		}
	}
	// One address under two names is one group, whatever its case.
	m.Messages = append(m.Messages, fake.Message{ID: "x", From: "Other Name <ANA@x.com>"})
	r := query(t, e, `SELECT count(*) FROM mail WHERE address = 'ANA@X.COM' GROUP BY address`)
	if len(r.Rows) != 1 || fmt.Sprint(r.Rows[0][0]) != "2" {
		t.Errorf("got %v", r.Rows)
	}
	// A mail without an address must not be lost when its empty value is searched for.
	r = query(t, e, `SELECT id FROM mail WHERE domain IN (SELECT domain FROM mail)`)
	if len(r.Rows) != len(m.Messages) {
		t.Errorf("%d rows, want %d", len(r.Rows), len(m.Messages))
	}
}

func TestCountNeedsGroupBy(t *testing.T) {
	for sql, ok := range map[string]bool{
		`SELECT address, count(*) FROM mail`:                                             false,
		`SELECT count(*), lower(m.address) FROM mail m WHERE unread`:                     false,
		`SELECT *, count(*) FROM mail`:                                                   false,
		`SELECT count(*) OVER (PARTITION BY address), count(*) FROM mail`:                false,
		`SELECT address, max(date), min(date) FROM mail`:                                 false,
		`DELETE FROM mail WHERE sender IN (SELECT sender FROM mail HAVING count(*) > 2)`: false,
		`SELECT address, count(*) FROM mail GROUP BY address`:                            true,
		`SELECT address, count(*) FROM mail GROUP BY 1`:                                  true,
		`SELECT count(*), date('now'), max(date) FROM mail`:                              true,
		`SELECT count(*) AS address FROM mail`:                                           true,
		`SELECT subject, max(date) FROM mail`:                                            true,
		`SELECT address, count(*) OVER () FROM mail`:                                     true,
		`SELECT address, (SELECT count(*) FROM mail) FROM mail`:                          true,
		`SELECT count(DISTINCT address), sum(size) / count(*) FROM mail`:                 true,
	} {
		_, err := newEngine(nil).NewPlan(sql)
		if (err == nil) != ok {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if _, err := newEngine(nil).NewPlan(`select address,count(*) FROM mail`); err == nil || !strings.Contains(err.Error(), "add GROUP BY address") {
		t.Errorf("got %v", err)
	}
}

func TestPercentHint(t *testing.T) {
	for where, want := range map[string]int{
		`address = '%linkedin%'`: 1, `domain IN ('a.com', '%b.com')`: 1, `subject = 'x'`: 0,
		`address LIKE '%linkedin%'`: 0, `date = '%'`: 0,
	} {
		for _, strict := range []bool{false, true} {
			e := newEngine(nil)
			e.Strict = strict
			if h := plan(t, e, "SELECT id FROM mail WHERE "+where).Scans[0].Hints; len(h) != want {
				t.Errorf("%s: hints %q", where, h)
			}
		}
	}
}

func TestDoubleQuotes(t *testing.T) {
	for sql, want := range map[string]string{
		`SELECT id FROM mail WHERE address LIKE "%x.com"`:                             `from:"x.com"`,
		`SELECT id FROM mail m WHERE m."subject" = "invoice"`:                         `subject:invoice`,
		`SELECT id FROM mail WHERE date >= "2024-01-01"`:                              fmt.Sprintf("after:%d", unix("2024-01-01 00:00:00")-1),
		`SELECT id FROM mail WHERE sender = "subject"`:                                ``, // a column
		`SELECT id, 'invoice' AS foo FROM mail WHERE subject = "foo"`:                 ``, // an alias
		`SELECT m.id FROM mail m, json_each('[1]') WHERE m.subject = "value"`:         ``, // may be a column
		`WITH c(foo) AS (SELECT 'scan') SELECT id FROM mail, c WHERE subject = "foo"`: ``,
	} {
		e := newEngine(small())
		if got := plan(t, e, sql).Scans[0].Search; got != want {
			t.Errorf("%s: got %q, want %q", sql, got, want)
		}
		strict := newEngine(small())
		strict.Strict = true
		if got, want := ids(query(t, e, sql)), ids(query(t, strict, sql)); got != want {
			t.Errorf("%s: got %q, strict %q", sql, got, want)
		}
	}
}
