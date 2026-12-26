// Package engine runs SQL against a mailbox: it turns each WHERE into a Gmail
// search, loads what that finds into an in-memory SQLite table, and runs the
// original SQL there.
package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sqlc-dev/meyer/ast"
	"modernc.org/sqlite"
)

// ListPage is how many IDs one messages.list call returns.
const ListPage = 500

// Engine runs plans against a mailbox.
type Engine struct {
	Mailbox   Mailbox
	Strict    bool           // never send text conditions to Gmail
	Exact     bool           // never give approximate counts; see quick.go
	MaxScan   int            // most messages one scan may list; 0 means no limit
	MaxDelete int            // most messages one DELETE may trash
	Location  *time.Location // time zone of the date column; nil means local
	OnScan    func(Scan)     // if set, called before each Gmail search

	// OnFetch, if set, reports how reading the messages found is going.
	OnFetch func(Progress)
}

// Progress is how far reading messages has come.
type Progress struct {
	Done, Total int
	Left        time.Duration // estimate, from Gmail's quota
}

// Result is the outcome of a SELECT.
type Result struct {
	Columns    []string
	Rows       [][]any
	Fetched    int  // messages used
	Cached     int  // how many of those came from the cache alone
	Incomplete bool // MaxScan cut a scan short, so rows may be missing

	// Grouped says that a row stands for a group of mails, not for one.
	Grouped bool
	// Behind holds the IDs of the mails behind each row. It is nil if they
	// cannot be told, as with joins, DISTINCT and UNION.
	Behind [][]string
	// Mails holds the messages read, by ID, without a body unless the query
	// used it. If the result is Approximate most are missing until Check.
	Mails map[string]Message

	// Approximate says that Gmail sorted the mails by sender, and that only
	// Read of them were read.
	Approximate bool
	Read        int
	plan        *Plan
	from        map[string]string // address by ID, as Gmail sorted them
	checked     map[string]bool
}

// Cost is what a statement needs from the Gmail API. If a scan has Later
// conditions it is an upper bound, because those will narrow the search.
type Cost struct {
	Matches    []int // per scan
	Messages   int   // distinct messages found
	Cached     int   // how many need no call, or one less, thanks to the cache
	Gets       int   // calls that fetch a message without its body
	BodyGets   int   // calls that fetch a message with its body
	ListCalls  int
	Incomplete bool
	Quick      bool // far fewer calls than that, for an approximate result
}

// Preview is a DELETE that has not happened yet. IDs is final: Trash moves
// exactly these messages and never runs the query again.
type Preview struct {
	IDs     []string
	Rows    [][]any // date, sender, subject; newest first
	Fetched int
}

var columns = []string{"id", "thread_id", "sender", "address", "domain", "recipient", "subject", "date",
	"labels", "size", "unread", "has_attachment", "body"}

// Columns returns the column names of the table mail.
func Columns() []string { return slices.Clone(columns) }

// Case does not matter in address and domain, as in Gmail's search.
const createTable = `CREATE TABLE mail (
	id TEXT NOT NULL PRIMARY KEY, thread_id TEXT NOT NULL, sender TEXT NOT NULL,
	address TEXT NOT NULL COLLATE NOCASE, domain TEXT NOT NULL COLLATE NOCASE,
	recipient TEXT NOT NULL, subject TEXT NOT NULL, date TEXT NOT NULL,
	labels TEXT NOT NULL, size INTEGER NOT NULL, unread INTEGER NOT NULL,
	has_attachment INTEGER NOT NULL, body TEXT NOT NULL)`

func init() {
	// -1 is any number of arguments: a name can only be registered once, and
	// LIKE has two or three.
	sqlite.MustRegisterDeterministicScalarFunction("like", -1, sqlLikeFunc)
}

func openDB() (*sql.DB, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // each connection would get its own empty database
	if _, err := db.Exec(createTable); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// session remembers what one statement has read, so that a subquery and the
// rest of the statement see the same mailbox and nothing is read twice.
type session struct {
	*Engine
	lists      map[string][]string // IDs by search
	msgs       map[string]Message
	hasBody    map[string]bool // which msgs already have Body fetched
	listCalls  int
	read       map[string]bool // which msgs took a call to Gmail
	incomplete bool
}

func (e *Engine) session() *session {
	return &session{Engine: e, lists: map[string][]string{}, msgs: map[string]Message{}, hasBody: map[string]bool{}, read: map[string]bool{}}
}

func (s *session) list(ctx context.Context, search string) ([]string, error) {
	if ids, ok := s.lists[search]; ok {
		return ids, nil
	}
	ids, more, err := s.Mailbox.List(ctx, search, s.MaxScan)
	if err != nil {
		return nil, fmt.Errorf("listing %q: %w", search, err)
	}
	s.lists[search] = ids
	s.incomplete = s.incomplete || more
	s.listCalls += max(1, (len(ids)+ListPage-1)/ListPage)
	return ids, nil
}

// listing is what the scans of a plan found.
type listing struct {
	matches  []int    // per scan
	ids      []string // deduplicated union of all scans
	attached map[string]bool
}

func (s *session) listAll(ctx context.Context, scans []Scan, attachments bool) (*listing, error) {
	l := &listing{attached: map[string]bool{}}
	seen := map[string]bool{}
	for _, sc := range scans {
		if sc.Nothing {
			l.matches = append(l.matches, 0)
			continue
		}
		ids, err := s.list(ctx, sc.Search)
		if err != nil {
			return nil, err
		}
		l.matches = append(l.matches, len(ids))
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				l.ids = append(l.ids, id)
			}
		}
		if attachments {
			ids, err := s.list(ctx, strings.TrimSpace(sc.Search+" has:attachment"))
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				l.attached[id] = true
			}
		}
	}
	return l, nil
}

// Cost lists the matches of a plan without fetching any message.
func (e *Engine) Cost(ctx context.Context, p *Plan) (Cost, error) {
	s := e.session()
	l, err := s.listAll(ctx, p.Scans, p.NeedAttachment)
	if err != nil {
		return Cost{}, err
	}
	// A subquery that runs first may read a message without its body, and the
	// rest of the statement read it again with it.
	bare, full := map[string]bool{}, map[string]bool{}
	if err := s.reads(ctx, p, bare, full); err != nil {
		return Cost{}, err
	}
	cached, err := s.cached(ctx, slices.Collect(maps.Keys(bare)), false)
	if err != nil {
		return Cost{}, err
	}
	return Cost{Matches: l.matches, Messages: len(l.ids), Cached: len(cached),
		Gets: len(bare) - len(cached), BodyGets: len(full),
		ListCalls: s.listCalls, Incomplete: s.incomplete,
		Quick: p.quick != nil && quickPays(len(bare)-len(cached))}, nil
}

// reads collects the messages a plan may read without and with their bodies.
func (s *session) reads(ctx context.Context, p *Plan, bare, full map[string]bool) error {
	for _, in := range p.inner {
		if err := s.reads(ctx, in.plan, bare, full); err != nil {
			return err
		}
	}
	into := bare
	if p.NeedBody {
		into = full
	}
	for _, sc := range p.Scans {
		if sc.inner || sc.Nothing {
			continue
		}
		ids, err := s.list(ctx, sc.Search)
		if err != nil {
			return err
		}
		for _, id := range ids {
			into[id] = true
		}
	}
	return nil
}

// Select runs a SELECT.
func (e *Engine) Select(ctx context.Context, p *Plan) (*Result, error) {
	if p.Delete || p.Explain {
		return nil, errors.New("not a SELECT")
	}
	return e.session().run(ctx, p, true)
}

// Read fetches one message with its body.
func (e *Engine) Read(ctx context.Context, id string) (Message, error) {
	msgs, err := e.Mailbox.Fetch(ctx, []string{id}, true)
	if err != nil {
		return Message{}, fmt.Errorf("fetching message: %w", err)
	}
	if len(msgs) == 0 {
		return Message{}, errors.New("this message no longer exists")
	}
	return msgs[0], nil
}

// FormatDate formats a time like the date column.
func (e *Engine) FormatDate(t time.Time) string { return t.In(e.loc()).Format(dateFormat) }

// AllowPick reports whether this many messages picked from r may be trashed.
func (e *Engine) AllowPick(r *Result, ids []string) error {
	return e.allowDelete(len(ids), r.Incomplete)
}

// PreviewIDs previews trashing messages picked from a result. If that is
// approximate they must have been through Check.
func (e *Engine) PreviewIDs(r *Result, ids []string) (*Preview, error) {
	if err := e.AllowPick(r, ids); err != nil {
		return nil, err
	}
	if !r.Checked(ids) {
		return nil, errors.New("refusing to delete mails that have not been checked")
	}
	pr := &Preview{IDs: slices.Clone(ids)}
	slices.SortStableFunc(pr.IDs, func(a, b string) int { return r.Mails[b].Date.Compare(r.Mails[a].Date) })
	for _, id := range pr.IDs {
		m := r.Mails[id]
		pr.Rows = append(pr.Rows, []any{e.FormatDate(m.Date), m.Sender, m.Subject})
	}
	return pr, nil
}

func (e *Engine) allowDelete(n int, incomplete bool) error {
	if incomplete {
		return fmt.Errorf("refusing to delete: a scan stopped at the limit of %d messages, "+
			"so the result could be wrong", e.MaxScan)
	}
	if n > e.MaxDelete {
		return fmt.Errorf("refusing to delete %d messages, the limit is %d", n, e.MaxDelete)
	}
	return nil
}

// PreviewDelete finds what a DELETE would trash, without trashing it.
func (e *Engine) PreviewDelete(ctx context.Context, p *Plan) (*Preview, error) {
	if !p.Delete || p.Explain {
		return nil, errors.New("not a DELETE")
	}
	r, err := e.session().run(ctx, p, false)
	if err != nil {
		return nil, err
	}
	if err := e.allowDelete(len(r.Rows), r.Incomplete); err != nil {
		return nil, err
	}
	pr := &Preview{Fetched: r.Fetched}
	for _, row := range r.Rows {
		pr.IDs = append(pr.IDs, row[0].(string))
		pr.Rows = append(pr.Rows, row[1:])
	}
	return pr, nil
}

// Trash moves the previewed messages to Trash.
func (e *Engine) Trash(ctx context.Context, p *Preview) error {
	if err := e.allowDelete(len(p.IDs), false); err != nil {
		return err
	}
	if len(p.IDs) == 0 {
		return nil
	}
	return e.Mailbox.Trash(ctx, p.IDs)
}

// run runs a plan. With behind it also finds the mails behind each row.
func (s *session) run(ctx context.Context, p *Plan, behind bool) (*Result, error) {
	db, err := openDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()

	scans := p.Scans
	if len(p.inner) > 0 {
		answers := map[*ast.SelectStmt][]any{}
		for i, in := range p.inner {
			r, err := s.run(ctx, in.plan, false)
			if err != nil {
				return nil, err
			}
			if _, err := db.ExecContext(ctx, "CREATE TABLE "+innerTable(i)+" (value)"); err != nil {
				return nil, err
			}
			values := []any{}
			for _, row := range r.Rows {
				values = append(values, row[0])
			}
			if err := insert(ctx, db, innerTable(i), r.Rows); err != nil {
				return nil, err
			}
			answers[in.stmt] = values
		}
		scans = s.scans(p, db, answers)
	}
	if s.OnScan != nil {
		for _, sc := range scans {
			s.OnScan(sc)
		}
	}
	l, err := s.listAll(ctx, scans, p.NeedAttachment)
	if err != nil {
		return nil, err
	}
	if p.quick != nil && behind {
		cached, err := s.cached(ctx, l.ids, false)
		if err != nil {
			return nil, err
		}
		if quickPays(len(l.ids) - len(cached)) {
			return s.runQuick(ctx, db, p, l.ids, cached)
		}
	}
	if err := s.fetch(ctx, l.ids, p.NeedBody); err != nil {
		return nil, err
	}
	var mails [][]any
	for _, id := range l.ids {
		if m, ok := s.msgs[id]; ok {
			mails = append(mails, s.row(m, l.attached[m.ID]))
		}
	}
	if err := insert(ctx, db, "mail", mails); err != nil {
		return nil, err
	}

	return s.query(ctx, db, p, behind)
}

// row is a message as a row of the mail table.
func (s *session) row(m Message, attached bool) []any {
	address, domain := addressOf(m.Sender)
	return []any{m.ID, m.ThreadID, m.Sender, address, domain, m.Recipient, m.Subject,
		m.Date.In(s.loc()).Format(dateFormat), strings.Join(m.Labels, ","), m.Size,
		m.unread(), attached, m.Body}
}

// query runs p on the mails in db.
func (s *session) query(ctx context.Context, db *sql.DB, p *Plan, behind bool) (*Result, error) {
	query, grouped := p.sql(), false
	if behind {
		var q string
		if q, grouped, behind = p.sqlWithIDs(); behind {
			query = q
		}
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("SQL: %w", err)
	}
	defer rows.Close()
	r := &Result{Fetched: len(s.msgs), Cached: len(s.msgs) - len(s.read), Incomplete: s.incomplete, Grouped: grouped, Mails: s.msgs}
	if r.Columns, err = rows.Columns(); err != nil {
		return nil, err
	}
	for rows.Next() {
		row := make([]any, len(r.Columns))
		ptrs := make([]any, len(row))
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		if behind {
			last := len(row) - 1
			ids, _ := row[last].(string) // NULL for a count of nothing
			row = row[:last]
			r.Behind = append(r.Behind, strings.Fields(ids))
		}
		r.Rows = append(r.Rows, row)
	}
	if behind {
		r.Columns = r.Columns[:len(r.Columns)-1]
	}
	return r, rows.Err()
}

// cached returns the messages that can be had without asking Gmail.
func (s *session) cached(ctx context.Context, ids []string, body bool) ([]string, error) {
	if body {
		return nil, nil
	}
	return s.Mailbox.Cached(ctx, ids)
}

// fetch reads the messages this session does not have yet, or lacks bodies for.
func (s *session) fetch(ctx context.Context, ids []string, body bool) error {
	var missing []string
	for _, id := range ids {
		if _, ok := s.msgs[id]; !ok || (body && !s.hasBody[id]) {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	cached, err := s.cached(ctx, missing, body)
	if err != nil {
		return err
	}
	quick := map[string]bool{}
	for _, id := range cached {
		quick[id] = true
	}
	if len(cached) > 0 { // all at once, before the slow ones
		slow := slices.DeleteFunc(slices.Clone(missing), func(id string) bool { return quick[id] })
		missing = append(slices.Clone(cached), slow...)
	}
	const batch = 20
	for done, next := 0, 0; done < len(missing); done = next {
		next = min(done+batch, len(missing))
		if done < len(cached) {
			next = len(cached)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.OnFetch != nil {
			gets, bodyGets := len(missing)-max(done, len(cached)), 0
			if body {
				gets, bodyGets = 0, gets
			}
			s.OnFetch(Progress{done, len(missing), ReadTime(gets, bodyGets)})
		}
		msgs, err := s.Mailbox.Fetch(ctx, missing[done:next], body)
		if err != nil {
			return fmt.Errorf("fetching messages: %w", err)
		}
		for _, m := range msgs {
			if !quick[m.ID] {
				s.read[m.ID] = true
			}
			if body {
				s.msgs[m.ID] = m
				s.hasBody[m.ID] = true
			} else if _, ok := s.msgs[m.ID]; !ok {
				s.msgs[m.ID] = m
			}
		}
	}
	if s.OnFetch != nil {
		s.OnFetch(Progress{Done: len(missing), Total: len(missing)})
	}
	return nil
}

func insert(ctx context.Context, db *sql.DB, table string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ins, err := tx.PrepareContext(ctx, "INSERT INTO "+table+" VALUES (?"+strings.Repeat(", ?", len(rows[0])-1)+")")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := ins.ExecContext(ctx, row...); err != nil {
			return fmt.Errorf("loading %s: %w", table, err)
		}
	}
	return tx.Commit()
}
