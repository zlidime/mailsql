package engine

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sqlc-dev/meyer/ast"
)

// translator turns the WHERE of one reference to mail into a Gmail search.
//
// The search may find too much, never too little: SQLite reapplies the full
// WHERE afterwards. A condition that cannot be translated safely becomes nil
// ("no restriction") and is listed in local.
type translator struct {
	src    string
	name   string // what the query calls this reference
	strict bool
	quoted map[*ast.Ident]bool // text in double quotes
	loc    *time.Location
	eval   func(expr string) (any, error)

	// runFirst reports whether an IN subquery is run before this search, and
	// answers holds the values of those that have been.
	runFirst func(*ast.SelectStmt) bool
	answers  map[*ast.SelectStmt][]any

	words []string // LIKE conditions sent to Gmail, which matches whole words
	local []string // conditions not sent
	hints []string // conditions that are probably a mistake
	later []string // conditions that wait for a subquery
}

func (t *translator) text(n ast.Node) string { return t.src[n.Pos():n.End()] }

// where translates e, or NOT e when neg is set. All mail columns are non-NULL,
// so NOT can be pushed through AND and OR.
func (t *translator) where(e ast.Expr, neg bool) *search {
	switch e := e.(type) {
	case nil:
		return nil
	case *ast.ParenExpr:
		return t.where(e.X, neg)
	case *ast.UnaryExpr:
		if e.Op == ast.OpNot {
			return t.where(e.X, !neg)
		}
	case *ast.BinaryExpr:
		if e.Op == ast.OpAnd || e.Op == ast.OpOr {
			x, y := t.where(e.X, neg), t.where(e.Y, neg)
			if (e.Op == ast.OpAnd) != neg {
				return and(x, y)
			}
			return or(x, y)
		}
	case *ast.InExpr:
		col := t.column(e.X)
		if neg || e.Not || t.strict || e.Select == nil || !slices.Contains(fromColumns, col) || !t.runFirst(e.Select) {
			break
		}
		values, done := t.answers[e.Select]
		if !done {
			t.later = append(t.later, t.text(e))
			return nil
		}
		if s := senders(col, values); s != nil {
			return s
		}
	}
	s := t.condition(e, neg)
	if s == nil {
		c := t.text(e)
		if neg {
			c = "NOT " + c
		}
		t.local = append(t.local, c)
	}
	return s
}

func (t *translator) condition(e ast.Expr, neg bool) *search {
	if s := t.flag(e, neg); s != nil {
		return s
	}
	if neg {
		return nil // only exact conditions may be negated
	}
	switch e := e.(type) {
	case *ast.BinaryExpr:
		return t.compare(e)
	case *ast.BetweenExpr:
		if e.Not {
			return nil
		}
		switch t.column(e.X) {
		case "date":
			return and(t.date(ast.OpGe, e.Lo), t.date(ast.OpLe, e.Hi))
		case "size":
			return and(t.size(ast.OpGe, e.Lo), t.size(ast.OpLe, e.Hi))
		}
		return nil
	case *ast.InExpr:
		if e.Not || len(e.List) == 0 {
			return nil
		}
		var alts []*search
		for _, v := range e.List {
			alts = append(alts, t.equals(t.column(e.X), v))
		}
		return or(alts...)
	case *ast.LikeExpr:
		return t.like(e)
	}
	return nil
}

var flags = map[string]string{"unread": "is:unread", "has_attachment": "has:attachment"}

// flag translates the exact conditions: unread and has_attachment, bare or
// compared with 0 or 1.
func (t *translator) flag(e ast.Expr, neg bool) *search {
	x, want := e, int64(1)
	var y ast.Expr
	switch e := e.(type) {
	case *ast.BinaryExpr:
		if e.Op != ast.OpEq && e.Op != ast.OpNe {
			return nil
		}
		x, y = e.X, e.Y
		neg = neg != (e.Op == ast.OpNe)
	case *ast.IsExpr:
		// IS [NOT] DISTINCT FROM reads the other way round; leave it to SQLite.
		if e.Distinct {
			return nil
		}
		x, y = e.X, e.Y
		neg = neg != e.Not
	}
	if y != nil {
		if t.column(x) == "" {
			x, y = y, x
		}
		v, ok := t.constant(y)
		if want, ok = v.(int64); !ok || want != 0 && want != 1 {
			return nil
		}
	}
	op := flags[t.column(x)]
	if op == "" {
		return nil
	}
	if neg == (want == 1) {
		op = "-" + op
	}
	return term(op)
}

func (t *translator) compare(e *ast.BinaryExpr) *search {
	x, y, op := e.X, e.Y, e.Op
	if t.column(x) == "" {
		x, y = y, x
		switch op {
		case ast.OpLt:
			op = ast.OpGt
		case ast.OpLe:
			op = ast.OpGe
		case ast.OpGt:
			op = ast.OpLt
		case ast.OpGe:
			op = ast.OpLe
		}
	}
	col := t.column(x)
	if op == ast.OpEq {
		return t.equals(col, y)
	}
	switch col {
	case "date":
		return t.date(op, y)
	case "size":
		return t.size(op, y)
	}
	return nil
}

func (t *translator) equals(col string, e ast.Expr) *search {
	if col == "date" {
		return and(t.date(ast.OpGe, e), t.date(ast.OpLe, e))
	}
	if col == "size" {
		return and(t.size(ast.OpGe, e), t.size(ast.OpLe, e))
	}
	v, _ := t.constant(e)
	s, ok := v.(string)
	if ok && strings.Contains(s, "%") && slices.Contains(textColumns, col) {
		t.hints = append(t.hints, fmt.Sprintf("%% only works with LIKE: %s LIKE %s", col, t.text(e)))
	}
	if !ok || t.strict {
		return nil
	}
	if col == "sender" {
		return fromSender(s)
	}
	return contains(col, s)
}

var textColumns = []string{"sender", "address", "domain", "recipient", "subject", "body"}

// fromColumns are the columns that Gmail searches with from:.
var fromColumns = []string{"sender", "address", "domain"}

// maxSenders keeps a search built from a subquery to a reasonable length.
const maxSenders = 100

// senders searches for mail whose col, one of fromColumns, is any of the values
// a subquery found.
func senders(col string, values []any) *search {
	seen := map[string]bool{}
	alts := []*search{nothing}
	for _, v := range values {
		if v == nil {
			continue // equal to no sender
		}
		s, ok := v.(string)
		if !ok || col != "domain" && !strings.Contains(s, "@") {
			return nil
		}
		from := fromSender(s)
		if from == nil {
			return nil
		}
		if !seen[from.term] {
			seen[from.term] = true
			alts = append(alts, from)
		}
	}
	if len(seen) > maxSenders {
		return nil
	}
	return or(alts...)
}

// fromSender searches for one value of the sender column. The address alone is
// the most reliable thing to search for.
func fromSender(s string) *search {
	if address, _ := addressOf(s); address != "" {
		s = address
	}
	return contains("sender", s)
}

func (t *translator) like(e *ast.LikeExpr) *search {
	if e.Not || t.strict || !strings.EqualFold(e.Op.Name, "like") {
		return nil
	}
	v, _ := t.constant(e.Y)
	pattern, ok := v.(string)
	if !ok {
		return nil
	}
	var esc rune
	if e.Escape != nil {
		v, _ := t.constant(e.Escape)
		s, _ := v.(string)
		r := []rune(s)
		if len(r) != 1 {
			return nil
		}
		esc = r[0]
	}
	// Every literal piece between % must be present. A _ stands for a letter
	// inside a word, which Gmail cannot search for.
	pieces := []string{""}
	for _, p := range parsePattern(pattern, esc) {
		switch {
		case !p.wild:
			pieces[len(pieces)-1] += string(p.r)
		case p.r == '%':
			pieces = append(pieces, "")
		default:
			return nil
		}
	}
	var all []*search
	for _, p := range pieces {
		all = append(all, contains(t.column(e.X), p))
	}
	s := and(all...)
	if s != nil {
		t.words = append(t.words, t.text(e))
	}
	return s
}

// contains searches one column for a piece of text.
func contains(col, text string) *search {
	if col == "recipient" {
		// The column joins To, Cc and Bcc with commas, and each has its own
		// operator, so a piece must not reach across a comma.
		var all []*search
		for _, part := range strings.Split(text, ",") {
			if q := quote(part); q != "" {
				all = append(all, or(term("to:"+q), term("cc:"+q), term("bcc:"+q)))
			}
		}
		return and(all...)
	}
	q := quote(text)
	if q == "" {
		return nil
	}
	switch col {
	case "sender", "address", "domain":
		return term("from:" + q)
	case "subject":
		return term("subject:" + q)
	case "body":
		return &search{term: q, text: true}
	}
	return nil
}

const dateFormat = "2006-01-02 15:04:05"

// date translates a comparison with the date column. That column is text, so
// any prefix of the format, such as '2024-01', is a valid bound: every row
// from the start of that period sorts after it.
func (t *translator) date(op ast.Operator, e ast.Expr) *search {
	v, _ := t.constant(e)
	s, _ := v.(string)
	if !slices.Contains([]int{4, 7, 10, 13, 16, 19}, len(s)) {
		return nil
	}
	at, err := time.ParseInLocation(dateFormat[:len(s)], s, t.loc)
	if err != nil {
		return nil
	}
	// Around a clock change a local time can happen twice or not at all.
	slack := int64(1)
	full := s + "0000-01-01 00:00:00"[len(s):]
	if at.Format(dateFormat) != full ||
		at.Add(time.Hour).Format(dateFormat) == full ||
		at.Add(-time.Hour).Format(dateFormat) == full {
		slack += 3600
	}
	switch op {
	case ast.OpGe, ast.OpGt:
		return term(fmt.Sprintf("after:%d", at.Unix()-slack))
	case ast.OpLt:
		return term(fmt.Sprintf("before:%d", at.Unix()+slack))
	case ast.OpLe:
		// The column holds whole seconds, so all of the last one counts.
		return term(fmt.Sprintf("before:%d", at.Unix()+1+slack))
	}
	return nil
}

// size translates a comparison with the size column. Google does not say that
// its search measures a mail the way sizeEstimate does, so the bounds leave room.
func (t *translator) size(op ast.Operator, e ast.Expr) *search {
	if t.strict {
		return nil
	}
	var n float64
	switch v, _ := t.constant(e); v := v.(type) {
	case int64:
		n = float64(v)
	case float64:
		n = v
	}
	if !(n > 0 && n < 1e12) {
		return nil
	}
	slack := n/10 + 1000
	switch op {
	case ast.OpGe, ast.OpGt:
		if low := int64(n - slack); low > 0 {
			return term(fmt.Sprintf("larger:%d", low))
		}
	case ast.OpLe, ast.OpLt:
		return term(fmt.Sprintf("smaller:%d", int64(n+slack)+1))
	}
	return nil
}

// column returns the mail column e refers to in this reference, or "".
func (t *translator) column(e ast.Expr) string {
	var id *ast.Ident
	switch e := e.(type) {
	case *ast.ParenExpr:
		return t.column(e.X)
	case *ast.Ident:
		id = e
	case *ast.QualifiedRef:
		if len(e.Parts) != 2 || !strings.EqualFold(e.Parts[0].Name, t.name) {
			return ""
		}
		id = e.Parts[1]
	default:
		return ""
	}
	if c := strings.ToLower(id.Name); slices.Contains(columns, c) {
		return c
	}
	return ""
}

// constant evaluates e with SQLite if it does not depend on any row.
func (t *translator) constant(e ast.Expr) (any, bool) {
	if !t.isConstant(e) {
		return nil, false
	}
	v, err := t.eval(t.text(e))
	return v, err == nil
}

func (t *translator) isConstant(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Literal:
		return true
	case *ast.Ident:
		n := strings.ToLower(e.Name)
		return t.quoted[e] || e.Quote == ast.QuoteNone && (n == "true" || n == "false")
	case *ast.ParenExpr:
		return t.isConstant(e.X)
	case *ast.UnaryExpr:
		return t.isConstant(e.X)
	case *ast.BinaryExpr:
		return t.isConstant(e.X) && t.isConstant(e.Y)
	case *ast.FuncCall:
		switch strings.ToLower(e.Name.Name) {
		case "date", "datetime", "strftime", "lower", "upper":
		default:
			return false
		}
		return !e.Star && e.Filter == nil && e.Over == nil && len(e.OrderBy) == 0 &&
			!slices.ContainsFunc(e.Args, func(a ast.Expr) bool { return !t.isConstant(a) })
	}
	return false
}
