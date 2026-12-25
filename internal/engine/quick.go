package engine

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/sqlc-dev/meyer/ast"
)

// Reading a mail to learn its sender costs 20 units of Gmail's quota. Listing
// up to 500 mails from one sender costs 5. So a query that only needs the
// senders, such as a count by address, reads one mail, lists the others from
// the same address, and goes on with a mail that is still unknown.
//
// Gmail then decides which mails are from an address, so the result is
// approximate. Before such mails are shown or trashed, Check reads them.

// quickPlan returns p in a form that needs only the ID and the address of each
// mail, or nil if there is none. Conditions on unread and date are left to the
// Gmail search and replaced by (1).
func (e *Engine) quickPlan(p *Plan, db *sql.DB) *Plan {
	if e.Exact || e.Strict || p.Delete || p.NeedBody || len(p.Scans) != 1 || p.Scans[0].Nothing || len(p.inner) > 0 {
		return nil
	}
	q := p.simple()
	if q == nil {
		return nil
	}
	src := []byte(p.src)
	left := map[ast.Node]bool{}
	for _, c := range conjuncts(q.Where) {
		if e.exactAtGmail(p, db, refName(q.From[0].Name, q.From[0].Alias), c) {
			left[c] = true
			// The same length, so that all positions stay valid.
			copy(src[c.Pos():c.End()], "(1)"+strings.Repeat(" ", c.End()-c.Pos()-3))
		}
	}
	out := *p
	out.src = string(src)
	ok := true
	ast.Walk(p.stmt, func(n ast.Node) bool {
		if left[n] {
			return false
		}
		if id, is := n.(*ast.Ident); is {
			switch name := strings.ToLower(id.Name); name {
			case "id":
			case "address", "domain":
				out.needSender = true
			default:
				ok = ok && !slices.Contains(columns, name)
			}
		}
		return ok
	})
	if !ok {
		return nil
	}
	return &out
}

// simple returns the query of a SELECT from mail alone, or nil.
func (p *Plan) simple() *ast.SelectQuery {
	s, ok := p.stmt.(*ast.SelectStmt)
	if !ok || s.With != nil || len(s.Cores) != 1 {
		return nil
	}
	q, ok := s.Cores[0].(*ast.SelectQuery)
	if !ok || len(q.From) != 1 || !isMail(q.From[0].Name) {
		return nil
	}
	return q
}

func conjuncts(e ast.Expr) []ast.Expr {
	if b, ok := e.(*ast.BinaryExpr); ok && b.Op == ast.OpAnd {
		return append(conjuncts(b.X), conjuncts(b.Y)...)
	}
	if e == nil {
		return nil
	}
	return []ast.Expr{e}
}

// exactAtGmail reports whether Gmail can decide c alone, give or take the
// second by which date searches are widened.
func (e *Engine) exactAtGmail(p *Plan, db *sql.DB, name string, c ast.Expr) bool {
	t := &translator{src: p.src, name: name, quoted: p.quoted, loc: e.loc(), eval: evalIn(db),
		runFirst: func(*ast.SelectStmt) bool { return false }}
	ok := c.End()-c.Pos() >= 3
	ast.Walk(c, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			switch col := strings.ToLower(n.Name); col {
			case "unread", "date":
			default:
				ok = ok && !slices.Contains(columns, col)
			}
		case *ast.BinaryExpr:
			if n.Op == ast.OpEq && (t.column(n.X) == "date" || t.column(n.Y) == "date") {
				ok = false // one second, which the search would widen to several
			}
		case *ast.BetweenExpr:
			ok = ok && t.date(ast.OpGe, n.Lo) != nil && t.date(ast.OpLe, n.Hi) != nil
		case *ast.InExpr, *ast.SelectStmt:
			ok = false
		}
		return ok
	})
	if !ok {
		return false
	}
	s := t.where(c, false)
	return s != nil && s != nothing && len(t.local)+len(t.words)+len(t.later) == 0
}

const (
	quickBatch   = 20 // mails or senders looked at in one go
	quickWorkers = 10 // lists at the same time
	spotEvery    = 25 // one spot check for this many mails of a sender
	spotMost     = 8  // but no more than this
)

// quickPays reports whether reading this many mails takes longer than a minute.
func quickPays(gets int) bool { return ReadTime(gets, 0) > 0 }

// runQuick runs p.quick on the mails with these IDs.
func (s *session) runQuick(ctx context.Context, db *sql.DB, p *Plan, ids, cached []string) (*Result, error) {
	from := map[string]string{}
	if p.quick.needSender {
		var err error
		if from, err = s.sortBySender(ctx, p.Scans[0].Search, ids, cached); err != nil {
			return nil, err
		}
	} else {
		cached = nil
		for _, id := range ids {
			from[id] = ""
		}
	}
	var mails [][]any
	for _, id := range ids {
		address, ok := from[id]
		if !ok {
			continue // gone in the meantime
		}
		domain := address[strings.LastIndexByte(address, '@')+1:]
		mails = append(mails, []any{id, "", "", address, domain, "", "", "", "", 0, 0, 0, ""})
	}
	if err := insert(ctx, db, "mail", mails); err != nil {
		return nil, err
	}
	r, err := s.query(ctx, db, p.quick, true)
	if err != nil {
		return nil, err
	}
	r.Fetched, r.Cached, r.Read = len(mails), len(cached), len(s.read)
	r.Approximate, r.plan, r.from = true, p, from
	return r, nil
}

// sortBySender finds the address each mail is from. Mails that no longer exist
// are left out.
func (s *session) sortBySender(ctx context.Context, search string, ids, cached []string) (map[string]string, error) {
	from := make(map[string]string, len(ids))
	unknown := make(map[string]bool, len(ids))
	for _, id := range ids {
		unknown[id] = true
	}
	report := func(gets int) {
		if s.OnFetch != nil {
			s.OnFetch(Progress{len(ids) - len(unknown), len(ids), ReadTime(gets, 0)})
		}
	}
	// read reads mails, so their addresses are certain.
	read := func(ids []string, cached bool) error {
		if len(ids) == 0 {
			return nil
		}
		msgs, err := s.Mailbox.Fetch(ctx, ids, false)
		if err != nil {
			return fmt.Errorf("fetching messages: %w", err)
		}
		for _, id := range ids {
			delete(unknown, id)
		}
		seen := make(map[string]bool, len(msgs))
		for _, m := range msgs {
			seen[m.ID] = true
			s.msgs[m.ID] = m
			from[m.ID], _ = addressOf(m.Sender)
			if !cached {
				s.read[m.ID] = true
			}
		}
		for _, id := range ids {
			if !seen[id] {
				delete(from, id) // gone in the meantime
			}
		}
		return nil
	}

	listed := map[string]bool{"": true}
	var also []string // known senders that turned up in the list of another one
	// list finds the mails of these senders, and reports whether that was
	// cheaper than reading them.
	list := func(addresses []string) (bool, error) {
		addresses = append(addresses, also...)
		also = nil
		var todo []string
		for _, a := range addresses {
			if !listed[a] {
				listed[a] = true
				if contains("address", a) != nil {
					todo = append(todo, a)
				}
			}
		}
		found, err := s.listSenders(ctx, search, todo)
		if err != nil {
			return false, err
		}
		gain := 0
		for i, a := range todo {
			for _, id := range found[i] {
				if m, ok := s.msgs[id]; ok {
					if sure, _ := addressOf(m.Sender); sure != a {
						also = append(also, sure)
					}
					continue
				}
				// Gmail finds info@x.com in my-info@x.com too. The longer
				// address says more.
				if old, ok := from[id]; unknown[id] || ok && len(a) > len(old) {
					from[id] = a
				}
				if unknown[id] {
					delete(unknown, id)
					gain++
				}
			}
		}
		return gain*GetUnits > len(todo)*ListUnits, nil
	}

	report(0)
	if err := read(cached, true); err != nil {
		return nil, err
	}
	// Start with the senders already known, most frequent first. Stop when that
	// does not pay twice in a row.
	count := map[string]int{}
	for _, a := range from {
		count[a]++
	}
	known := slices.SortedFunc(maps.Keys(count), func(a, b string) int {
		return cmp.Or(count[b]-count[a], strings.Compare(a, b))
	})
	bad := 0
	step := func(addresses []string) error {
		pays, err := list(addresses)
		if bad++; pays {
			bad = 0
		}
		report(0)
		return err
	}
	for batch := range slices.Chunk(known, quickBatch) {
		if bad == 2 || len(unknown) == 0 {
			break
		}
		if err := step(batch); err != nil {
			return nil, err
		}
	}
	rest := func() []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !unknown[id] })
	}
	for bad = 0; bad < 2 && len(unknown) > quickBatch; {
		left := rest()
		var sample, addresses []string
		for i := range quickBatch { // spread out, so that frequent senders come first
			sample = append(sample, left[i*len(left)/quickBatch])
		}
		if err := read(sample, false); err != nil {
			return nil, err
		}
		for _, id := range sample {
			addresses = append(addresses, from[id])
		}
		if err := step(addresses); err != nil {
			return nil, err
		}
	}
	// What is left is mostly from senders with a single mail.
	for batch := range slices.Chunk(rest(), quickBatch) {
		report(len(unknown))
		if err := read(batch, false); err != nil {
			return nil, err
		}
	}
	// Look at a few mails of each group, for senders that Gmail put with
	// another one and that no sample has hit.
	for spotted := map[string]bool{}; ; {
		groups := map[string][]string{}
		for _, id := range ids {
			if a, ok := from[id]; ok && !spotted[a] {
				groups[a] = append(groups[a], id)
			}
		}
		var look []string
		for _, a := range slices.Sorted(maps.Keys(groups)) {
			spotted[a] = true
			g := groups[a]
			n := min(len(g)/spotEvery, spotMost)
			for i := range n {
				id := g[(2*i+1)*len(g)/(2*n)]
				if _, sure := s.msgs[id]; !sure {
					look = append(look, id)
				}
			}
		}
		for batch := range slices.Chunk(look, quickBatch) {
			report(0)
			if err := read(batch, false); err != nil {
				return nil, err
			}
		}
		var addresses []string
		for _, id := range look {
			addresses = append(addresses, from[id])
		}
		if _, err := list(addresses); err != nil {
			return nil, err
		}
		if len(look) == 0 && len(also) == 0 {
			break
		}
	}
	report(0)
	return from, nil
}

// listSenders lists the mails from each of these addresses that match search.
func (s *session) listSenders(ctx context.Context, search string, addresses []string) ([][]string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	found := make([][]string, len(addresses))
	slot := make(chan struct{}, quickWorkers)
	var wg sync.WaitGroup
	for i, a := range addresses {
		wg.Go(func() {
			slot <- struct{}{}
			defer func() { <-slot }()
			if ctx.Err() != nil {
				return
			}
			one := strings.TrimSpace(search + " " + contains("address", a).String())
			ids, _, err := s.Mailbox.List(ctx, one, s.MaxScan)
			if err != nil {
				cancel(fmt.Errorf("listing %q: %w", one, err)) // the first error stops the rest
			}
			found[i] = ids
		})
	}
	wg.Wait()
	return found, context.Cause(ctx)
}

// Check reads the mails with these IDs, which are behind rows of r, if r is
// approximate. It returns r with those mails, and the IDs of the ones that do
// belong there: they match the query and are from the address r has for them.
func (e *Engine) Check(ctx context.Context, r *Result, ids []string) (*Result, []string, error) {
	if r.Checked(ids) {
		return r, ids, nil
	}
	s := e.session()
	s.msgs = maps.Clone(r.Mails) // r may be in use
	if err := s.fetch(ctx, ids, false); err != nil {
		return nil, nil, err
	}
	db, err := openDB()
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	var mails [][]any
	for _, id := range ids {
		if m, ok := s.msgs[id]; ok {
			mails = append(mails, s.row(m, false))
		}
	}
	if err := insert(ctx, db, "mail", mails); err != nil {
		return nil, nil, err
	}
	q := r.plan.simple()
	end := q.From[0].End()
	if q.Where != nil {
		end = q.Where.End()
	}
	rows, err := db.QueryContext(ctx, "SELECT id, address FROM "+r.plan.text(q.From[0].Pos(), end))
	if err != nil {
		return nil, nil, fmt.Errorf("SQL: %w", err)
	}
	defer rows.Close()
	good := map[string]bool{}
	for rows.Next() {
		var id, address string
		if err := rows.Scan(&id, &address); err != nil {
			return nil, nil, err
		}
		good[id] = !r.plan.quick.needSender || address == r.from[id]
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	out := *r
	out.Mails = s.msgs
	out.Read = r.Read + len(s.read)
	out.Cached = r.Cached + (len(s.msgs) - len(r.Mails) - len(s.read))
	out.checked = maps.Clone(r.checked)
	if out.checked == nil {
		out.checked = map[string]bool{}
	}
	var kept []string
	for _, id := range ids {
		if good[id] {
			out.checked[id] = true
			kept = append(kept, id)
		}
	}
	return &out, kept, nil
}

// Checked reports whether these mails certainly belong to their rows.
func (r *Result) Checked(ids []string) bool {
	return !r.Approximate || !slices.ContainsFunc(ids, func(id string) bool { return !r.checked[id] })
}
