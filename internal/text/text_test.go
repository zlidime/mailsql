package text

import (
	"testing"

	"github.com/zlidime/mailsql/internal/engine"
)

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

func TestInbox(t *testing.T) {
	for want, in := range map[string]engine.Inbox{
		"Inbox: 0 mails, 0.0 MB":     {},
		"Inbox: 1 mail, 2.5 MB":      {Mails: 1, Sized: 1, Bytes: 2_500_000},
		"Inbox: 1000 mails":          {Mails: 1000, Sized: 99, Bytes: 99_000_000},
		"Inbox: 1000 mails, ~100 MB": {Mails: 1000, Sized: 200, Bytes: 20_000_000},
		"Inbox: 1000 mails, 20 MB":   {Mails: 1000, Sized: 1000, Bytes: 20_000_000},
	} {
		if got := Inbox(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
