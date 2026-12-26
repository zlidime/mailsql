package engine

import (
	"slices"
	"strings"
	"unicode"
)

// search is a Gmail search as a tree. A nil *search means "no restriction".
type search struct {
	term string // leaf, already quoted
	text bool   // leaf is a plain word with no operator
	or   bool   // for inner nodes: OR rather than AND
	kids []*search
}

// nothing is a search that cannot match, so there is no need to run it.
var nothing = &search{term: "(nothing)"}

func term(s string) *search { return &search{term: s} }

// and drops unrestricted sides: what is left still finds enough.
func and(list ...*search) *search {
	if slices.Contains(list, nothing) {
		return nothing
	}
	return combine(false, list)
}

// or is unrestricted as soon as one side is.
func or(list ...*search) *search {
	if len(list) == 0 || slices.Contains(list, nil) {
		return nil
	}
	list = slices.DeleteFunc(slices.Clone(list), func(s *search) bool { return s == nothing })
	if len(list) == 0 {
		return nothing
	}
	return combine(true, list)
}

func combine(isOr bool, list []*search) *search {
	var kids []*search
	for _, s := range list {
		switch {
		case s == nil:
		case s.kids != nil && s.or == isOr:
			kids = append(kids, s.kids...)
		default:
			kids = append(kids, s)
		}
	}
	switch len(kids) {
	case 0:
		return nil
	case 1:
		return kids[0]
	}
	return &search{or: isOr, kids: kids}
}

// String renders the search in Gmail syntax. Plain words go last.
func (s *search) String() string {
	if s == nil {
		return ""
	}
	return s.render(true)
}

// firstText returns the first text term in s (anything other than exact flags
// and dates), or "". A size counts as text: Gmail may measure it differently.
func (s *search) firstText() string {
	if s == nil || s == nothing {
		return ""
	}
	if s.kids != nil {
		for _, k := range s.kids {
			if t := k.firstText(); t != "" {
				return t
			}
		}
		return ""
	}
	if s.text {
		return s.term
	}
	for _, exact := range []string{"is:unread", "-is:unread", "has:attachment", "-has:attachment"} {
		if s.term == exact {
			return ""
		}
	}
	if strings.HasPrefix(s.term, "after:") || strings.HasPrefix(s.term, "before:") {
		return ""
	}
	return s.term
}

func (s *search) render(top bool) string {
	if s.kids == nil {
		return s.term
	}
	var ops, words []string
	for _, k := range s.kids {
		if r := k.render(false); k.text {
			words = append(words, r)
		} else {
			ops = append(ops, r)
		}
	}
	body := strings.Join(append(ops, words...), " ")
	switch {
	case s.or:
		return "{" + body + "}"
	case top:
		return body
	}
	return "(" + body + ")"
}

// quote makes user text safe inside a Gmail search, so it cannot add
// operators. It returns "" if there is nothing in it Gmail could match.
func quote(s string) string {
	s = strings.ReplaceAll(s, `"`, " ")
	s = strings.Join(strings.Fields(s), " ")
	if !strings.ContainsFunc(s, isWordRune) {
		return ""
	}
	if strings.ContainsFunc(s, func(r rune) bool { return !isWordRune(r) }) {
		return `"` + s + `"`
	}
	switch strings.ToUpper(s) {
	case "OR", "AND", "NOT", "AROUND":
		return `"` + s + `"`
	}
	return s
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}
