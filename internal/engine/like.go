package engine

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// sqlLikeFunc replaces SQLite's LIKE, which ignores case only for ASCII.
// SQLite calls it as like(pattern, text [, escape]).
func sqlLikeFunc(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if len(args) != 2 && len(args) != 3 {
		return nil, errors.New("wrong number of arguments to function like()")
	}
	var s [3]string
	for i, a := range args {
		switch a := a.(type) {
		case nil:
			return nil, nil
		case []byte:
			s[i] = string(a)
		default:
			s[i] = fmt.Sprint(a)
		}
	}
	var esc rune
	if len(args) == 3 {
		if utf8.RuneCountInString(s[2]) != 1 {
			return nil, errors.New("ESCAPE expression must be a single character")
		}
		esc, _ = utf8.DecodeRuneInString(s[2])
	}
	if like(parsePattern(s[0], esc), s[1]) {
		return int64(1), nil
	}
	return int64(0), nil
}

// patRune is one element of a LIKE pattern: a literal rune, or a wildcard.
type patRune struct {
	r    rune
	wild bool // r is '%' or '_'
}

// parsePattern splits a LIKE pattern. esc is 0 when there is no ESCAPE.
func parsePattern(pattern string, esc rune) []patRune {
	var out []patRune
	escaped := false
	for _, r := range pattern {
		switch {
		case escaped:
			out = append(out, patRune{r: r})
			escaped = false
		case esc != 0 && r == esc:
			escaped = true
		default:
			out = append(out, patRune{r: r, wild: r == '%' || r == '_'})
		}
	}
	return out
}

func fold(r rune) rune { return unicode.ToLower(unicode.ToUpper(r)) }

func like(p []patRune, text string) bool {
	t := []rune(text)
	pi, ti := 0, 0
	star, mark := -1, 0 // last '%' seen, and where its match currently ends
	for ti < len(t) {
		switch {
		case pi < len(p) && p[pi].wild && p[pi].r == '%':
			star, mark = pi, ti
			pi++
		case pi < len(p) && (p[pi].wild || fold(p[pi].r) == fold(t[ti])):
			pi++
			ti++
		case star >= 0:
			mark++
			pi, ti = star+1, mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi].wild && p[pi].r == '%' {
		pi++
	}
	return pi == len(p)
}
