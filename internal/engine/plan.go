package engine

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sqlc-dev/meyer/ast"
	"github.com/sqlc-dev/meyer/parser"
)

// Scan is the Gmail search for one reference to mail.
type Scan struct {
	Search  string   // "" means the whole mailbox
	Nothing bool     // cannot match, so it is not run
	Words   []string // LIKE conditions sent to Gmail, which can miss matches
	Local   []string // conditions not sent, only checked by SQLite
	Hints   []string // conditions that are probably a mistake
	Later   []string // sender, address or domain IN (SELECT ...): narrows Search once that has run

	inner    bool   // belongs to a subquery that runs first
	textTerm string // first text term actually sent to Gmail, if any
}

// Plan is a checked statement that has not touched the mailbox yet.
type Plan struct {
	Delete         bool
	Explain        bool
	Scans          []Scan // one per reference, before any subquery has run
	NeedBody       bool
	NeedAttachment bool

	src   string
	stmt  ast.Stmt
	inner []inner

	quoted     map[*ast.Ident]bool // "text" in double quotes; see quotedText
	quick      *Plan               // see quickPlan; nil if not possible
	needSender bool                // for a quick plan: whether it uses address or domain
}

// inner is a subquery that runs before the rest of the statement, so that the
// senders it finds can go into the Gmail search. Its result is then frozen: the
// statement reads it from a table instead of running the subquery again.
type inner struct {
	stmt *ast.SelectStmt
	plan *Plan
}

func innerTable(i int) string { return fmt.Sprintf("mailsql_inner_%d", i) }

// NewPlan parses sql and works out the Gmail searches.
func (e *Engine) NewPlan(sql string) (*Plan, error) {
	stmts, err := parser.ParseString(sql)
	if err != nil {
		return nil, fmt.Errorf("SQL: %w", err)
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("expected one SQL statement, got %d", len(stmts))
	}
	p := &Plan{src: sql, stmt: stmts[0]}
	if x, ok := p.stmt.(*ast.ExplainStmt); ok {
		p.Explain = true
		p.stmt = x.Stmt
	}

	if err := check(p.stmt); err != nil {
		return nil, err
	}
	p.quoted = quotedText(p.stmt)
	switch s := p.stmt.(type) {
	case *ast.SelectStmt:
	case *ast.DeleteStmt:
		p.Delete = true
		if !isMail(s.Table) {
			return nil, errors.New("can only DELETE FROM mail")
		}
		if s.Where == nil {
			return nil, errors.New("refusing DELETE without WHERE")
		}
		if s.Returning != nil {
			return nil, errors.New("DELETE ... RETURNING is not supported")
		}
	default:
		return nil, errors.New("only SELECT, DELETE and EXPLAIN are supported")
	}

	db, err := openDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Let SQLite reject unknown columns and the like before any Gmail call.
	rows, err := db.Query("EXPLAIN " + p.sql())
	if err != nil {
		return nil, fmt.Errorf("SQL: %w", err)
	}
	rows.Close()

	ast.Walk(p.stmt, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			p.NeedBody = p.NeedBody || strings.EqualFold(n.Name, "body")
			p.NeedAttachment = p.NeedAttachment || strings.EqualFold(n.Name, "has_attachment")
		case *ast.SelectQuery:
			refs, _ := sources(n.From)
			if len(refs) > 0 && slices.ContainsFunc(n.Columns, func(c *ast.ResultColumn) bool {
				_, ok := c.Expr.(*ast.Star)
				return ok
			}) {
				p.NeedBody, p.NeedAttachment = true, true
			}
		}
		return true
	})
	p.Scans = e.scans(p, db, nil)
	if p.Delete && !p.Explain {
		// A mail that the DELETE itself misses is only left alone. One that a
		// subquery misses can make NOT IN or HAVING pick mails it should not.
		if bad := p.sentText(p.Scans[1:]); bad != "" {
			return nil, fmt.Errorf("refusing DELETE: Gmail can miss mails for %s in a subquery, "+
				"and then the wrong mails could be deleted; use --strict", bad)
		}
	}
	p.quick = e.quickPlan(p, db)
	return p, nil
}

// sentText returns a text condition that these scans of p, or the subqueries
// that run first, send to Gmail, or "".
func (p *Plan) sentText(scans []Scan) string {
	for _, s := range scans {
		switch {
		case len(s.Words) > 0:
			return s.Words[0]
		case s.textTerm != "":
			return s.textTerm
		case len(s.Later) > 0: // becomes a search for the senders found
			return strings.Join(strings.Fields(s.Later[0]), " ")
		}
	}
	for _, in := range p.inner {
		if bad := in.plan.sentText(in.plan.Scans); bad != "" {
			return bad
		}
	}
	return ""
}

func evalIn(db *sql.DB) func(string) (any, error) {
	return func(expr string) (v any, err error) {
		err = db.QueryRow("SELECT " + expr).Scan(&v)
		return v, err
	}
}

// scans translates every reference to mail. Without answers it also collects
// the subqueries to run first. With answers it leaves those subqueries out.
func (e *Engine) scans(p *Plan, db *sql.DB, answers map[*ast.SelectStmt][]any) []Scan {
	var out []Scan
	scan := func(at ast.Node, name string, where ast.Expr) {
		t := &translator{
			src: p.src, name: name, strict: e.Strict, quoted: p.quoted, loc: e.loc(), answers: answers,
			eval: evalIn(db),
			runFirst: func(s *ast.SelectStmt) bool {
				if answers != nil {
					_, ok := answers[s]
					return ok
				}
				return e.addInner(p, s)
			},
		}
		s := t.where(where, false)
		out = append(out, Scan{Search: s.String(), Nothing: s == nothing,
			Words: t.words, Local: t.local, Later: t.later, Hints: t.hints,
			textTerm: s.firstText(),
			inner: slices.ContainsFunc(p.inner, func(in inner) bool {
				return in.stmt.Pos() <= at.Pos() && at.End() <= in.stmt.End()
			})})
	}
	if d, ok := p.stmt.(*ast.DeleteStmt); ok {
		scan(d, refName(d.Table, d.Alias), d.Where)
	}
	ast.Walk(p.stmt, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectStmt:
			_, done := answers[n]
			return !done
		case *ast.SelectQuery:
			refs, innerJoins := sources(n.From)
			for _, r := range refs {
				where := n.Where
				if !innerJoins {
					// Dropping rows before an outer join could change its result.
					where = nil
				}
				scan(n, refName(r.Name, r.Alias), where)
			}
		}
		return true
	})
	return out
}

// addInner adds s to the subqueries to run first, if it can run on its own.
func (e *Engine) addInner(p *Plan, s *ast.SelectStmt) bool {
	for _, in := range p.inner {
		if in.stmt.Pos() <= s.Pos() && s.End() <= in.stmt.End() {
			return false // part of a subquery that already runs first
		}
	}
	alone := true
	ast.Walk(s, func(n ast.Node) bool {
		// SQLite reads an unknown "name" as a string, which would hide that it
		// refers to the outer query.
		if id, ok := n.(*ast.Ident); ok && id.Quote == ast.QuoteDouble && !p.quoted[id] &&
			!slices.Contains(columns, strings.ToLower(id.Name)) {
			alone = false
		}
		return alone
	})
	if !alone {
		return false
	}
	// This fails if s uses a column or WITH table of the outer query.
	plan, err := e.NewPlan(p.src[s.Pos():s.End()])
	if err != nil {
		return false
	}
	p.inner = append(p.inner, inner{s, plan})
	return true
}

// sql is what SQLite runs. For a DELETE it selects the doomed messages.
func (p *Plan) sql() string {
	d, ok := p.stmt.(*ast.DeleteStmt)
	if !ok {
		return p.text(p.stmt.Pos(), p.stmt.End())
	}
	with := ""
	if d.With != nil {
		with = p.text(d.With.Pos(), d.With.End()) + " "
	}
	return with + "SELECT id, date, sender, subject FROM " +
		p.text(d.Table.Pos(), d.Where.End()) + " ORDER BY date DESC, id"
}

// sqlWithIDs is sql with one more column: the IDs of the mails behind each row,
// separated by newlines. ok is false if the query does not allow that.
func (p *Plan) sqlWithIDs() (sql string, grouped, ok bool) {
	s, isSelect := p.stmt.(*ast.SelectStmt)
	if !isSelect || len(s.Cores) != 1 {
		return "", false, false
	}
	q, isQuery := s.Cores[0].(*ast.SelectQuery)
	if !isQuery || q.Distinct == ast.DistinctDistinct || len(q.From) != 1 || !isMail(q.From[0].Name) {
		return "", false, false
	}
	id := `"` + strings.ReplaceAll(refName(q.From[0].Name, q.From[0].Alias), `"`, `""`) + `".id`
	if grouped = isGrouped(q); grouped {
		id = "group_concat(" + id + ", char(10))"
	}
	end := q.Columns[len(q.Columns)-1].End()
	return p.text(s.Pos(), end) + ", " + id + p.text(end, s.End()), grouped, true
}

// isGrouped reports whether the rows of q stand for groups of mails.
func isGrouped(q *ast.SelectQuery) bool {
	if len(q.GroupBy) > 0 || q.Having != nil {
		return true
	}
	found := false
	look := func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectStmt:
			return false // its aggregates are its own
		case *ast.FuncCall:
			found = found || isAggregate(n)
		}
		return !found
	}
	for _, c := range q.Columns {
		ast.Walk(c, look)
	}
	return found
}

func isAggregate(f *ast.FuncCall) bool {
	switch strings.ToLower(f.Name.Name) {
	case "min", "max":
		return f.Over == nil && len(f.Args) == 1
	case "count", "sum", "total", "avg", "group_concat", "string_agg", "median",
		"percentile", "percentile_cont", "percentile_disc", "json_group_array",
		"json_group_object", "jsonb_group_array", "jsonb_group_object":
		return f.Over == nil
	}
	return false
}

// checkGroups refuses a query such as SELECT address, count(*) FROM mail.
// Without GROUP BY that is one row for all mails, with the address of any one
// of them, and trashing that row would trash them all.
func checkGroups(q *ast.SelectQuery) error {
	if refs, _ := sources(q.From); len(refs) == 0 || len(q.GroupBy) > 0 {
		return nil
	}
	var calls []*ast.FuncCall
	bare := ""
	// look notes the aggregates in e and, if it is shown, the first mail column
	// outside of them.
	var look func(e ast.Node, shown bool)
	look = func(e ast.Node, shown bool) {
		ast.Walk(e, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectStmt:
				return false // a query of its own
			case *ast.FuncCall:
				if isAggregate(n) {
					calls = append(calls, n)
					return false
				}
				for _, a := range n.Args { // not the name, which may be date
					look(a, shown)
				}
				for _, o := range n.OrderBy {
					look(o, shown)
				}
				if n.Filter != nil {
					look(n.Filter, shown)
				}
				if n.Over != nil {
					for _, p := range n.Over.Partition {
						look(p, shown)
					}
					for _, o := range n.Over.OrderBy {
						look(o, shown)
					}
				}
				return false
			case *ast.Star:
				if shown && bare == "" {
					bare = "*"
				}
			case *ast.Ident:
				if c := strings.ToLower(n.Name); shown && bare == "" && slices.Contains(columns, c) {
					bare = c
				}
			}
			return true
		})
	}
	for _, c := range q.Columns {
		look(c.Expr, true)
	}
	if q.Having != nil {
		look(q.Having, false)
	}
	if len(calls) == 0 || bare == "" {
		return nil
	}
	if name := strings.ToLower(calls[0].Name.Name); len(calls) == 1 && (name == "min" || name == "max") {
		return nil // SQLite then takes the other columns from the mail with that value
	}
	if bare == "*" {
		return errors.New("* does not go with a count of all mails; name the columns and add GROUP BY")
	}
	return fmt.Errorf("%s would be from just one of the mails counted; add GROUP BY %s", bare, bare)
}

// quotedText finds the names in double quotes that SQLite will read as text,
// because nothing has that name. It finds none if the query has other sources
// than mail, whose columns could have it.
func quotedText(stmt ast.Stmt) map[*ast.Ident]bool {
	names := map[string]bool{"rowid": true, "oid": true, "_rowid_": true}
	for _, c := range columns {
		names[c] = true
	}
	found := map[*ast.Ident]bool{}
	onlyMail := true
	ast.Walk(stmt, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CTE:
			onlyMail = false
		case *ast.TableRef:
			onlyMail = onlyMail && isMail(n.Name)
			if n.Alias != nil {
				names[strings.ToLower(n.Alias.Name)] = true
			}
		case *ast.ResultColumn:
			if n.Alias != nil {
				names[strings.ToLower(n.Alias.Name)] = true
			}
		case *ast.Ident:
			if n.Quote == ast.QuoteDouble {
				found[n] = true
			}
		}
		return onlyMail
	})
	if !onlyMail {
		return nil
	}
	for id := range found {
		if names[strings.ToLower(id.Name)] {
			delete(found, id)
		}
	}
	return found
}

// text returns part of the source, with the subqueries that run first replaced
// by the tables holding their results.
func (p *Plan) text(from, to int) string {
	order := make([]int, len(p.inner))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return p.inner[a].stmt.Pos() - p.inner[b].stmt.Pos() })
	var b strings.Builder
	for _, i := range order {
		if s := p.inner[i].stmt; from <= s.Pos() && s.End() <= to {
			b.WriteString(p.src[from:s.Pos()] + "SELECT value FROM " + innerTable(i))
			from = s.End()
		}
	}
	b.WriteString(p.src[from:to])
	return b.String()
}

// check rejects what the translation does not account for.
func check(stmt ast.Stmt) (err error) {
	ast.Walk(stmt, func(n ast.Node) bool {
		if err != nil {
			return false // the first problem counts
		}
		switch n := n.(type) {
		case *ast.BindParam:
			err = fmt.Errorf("parameters are not supported: %s", n.Raw)
		case *ast.CTE:
			if strings.EqualFold(n.Name.Name, "mail") {
				err = errors.New("a WITH table cannot be called mail")
			}
		case *ast.SelectQuery:
			err = checkGroups(n)
		}
		return err == nil
	})
	return err
}

// sources returns the references to mail in a FROM clause, and whether it has
// only inner joins.
func sources(from []*ast.TableRef) (refs []*ast.TableRef, inner bool) {
	inner = true
	for _, r := range from {
		if r.Join != nil && r.Join.Type&(ast.JoinLeft|ast.JoinRight|ast.JoinOuter) != 0 {
			inner = false
		}
		if isMail(r.Name) {
			refs = append(refs, r)
		}
		more, ok := sources(r.List)
		refs = append(refs, more...)
		inner = inner && ok
	}
	return refs, inner
}

func isMail(n *ast.QualifiedName) bool {
	return n != nil && strings.EqualFold(n.Name.Name, "mail")
}

func refName(table *ast.QualifiedName, alias *ast.Ident) string {
	if alias != nil {
		return alias.Name
	}
	return table.Name.Name
}

func (e *Engine) loc() *time.Location {
	if e.Location != nil {
		return e.Location
	}
	return time.Local
}
