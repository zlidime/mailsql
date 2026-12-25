package text

import "testing"

func TestCell(t *testing.T) {
	for _, c := range []struct {
		in    any
		width int
		want  string
	}{{nil, 5, "NULL"}, {"a\n b", 5, "a b"}, {"čćšžđč", 5, "čćšž…"}, {"čćšžđč", 0, "čćšžđč"}, {"\x1b[31mx", 0, "[31mx"}, {"a\u202eb", 0, "ab"}} {
		if got := Cell(c.in, c.width); got != c.want {
			t.Errorf("Cell(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
