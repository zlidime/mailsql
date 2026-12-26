// Package text formats engine data for people. The CLI and the TUI share it.
package text

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/zlidime/mailsql/internal/engine"
)

// Used says how many mails a result is made from.
func Used(r *engine.Result, noun string) string {
	s := Plural(r.Fetched, noun)
	switch {
	case r.Approximate:
		s += fmt.Sprintf(" (%d read, %d from the cache)", r.Read, r.Cached)
	case r.Cached > 0:
		s += fmt.Sprintf(" (%d from the cache)", r.Cached)
	}
	return s
}

// Approximate explains an approximate result.
const Approximate = "approximate, because Gmail sorted the mails by sender (--exact reads them all)"

// Search returns the Gmail search of a scan, or words for a special one.
func Search(s engine.Scan) string {
	switch {
	case s.Nothing:
		return "(none needed, nothing can match)"
	case s.Search == "":
		return "(whole mailbox)"
	}
	return s.Search
}

// Describe prints a Gmail search and what to know about it.
func Describe(w io.Writer, s engine.Scan) {
	fmt.Fprintln(w, "Gmail search:", Search(s))
	for _, c := range s.Later {
		fmt.Fprintln(w, "  will be narrowed to the senders found first by:", OneLine(c))
	}
	for _, c := range s.Local {
		fmt.Fprintln(w, "  checked locally:", OneLine(c))
	}
	for _, h := range s.Hints {
		fmt.Fprintln(w, "  Hint:", OneLine(h))
	}
	for _, c := range s.Words {
		fmt.Fprintf(w, "  Warning: Gmail matches whole words, so this can miss mails: %s (--strict avoids it)\n", OneLine(c))
	}
}

// Explain prints the searches of a plan and what they cost.
func Explain(w io.Writer, p *engine.Plan, c engine.Cost) {
	atLeast, atMost := "", ""
	for _, s := range p.Scans {
		Describe(w, s)
		if len(s.Later) > 0 {
			atMost = "at most "
		}
	}
	if c.Incomplete {
		atLeast, atMost = "at least ", ""
	}
	for i, n := range c.Matches {
		fmt.Fprintf(w, "Search %d matches: %s%d\n", i+1, atLeast, n)
	}
	get := fmt.Sprintf("%d get, metadata only", c.Gets)
	switch {
	case c.BodyGets > 0 && c.Gets > 0:
		get = fmt.Sprintf("%d get, metadata only + %d get, with body", c.Gets, c.BodyGets)
	case c.BodyGets > 0:
		get = fmt.Sprintf("%d get, with body", c.BodyGets)
	}
	fmt.Fprintf(w, "API calls: %s%d (%d list + %s)\n", atMost, c.ListCalls+c.Gets+c.BodyGets, c.ListCalls, get)
	if c.Cached > 0 {
		fmt.Fprintf(w, "Already in the cache: %s\n", Plural(c.Cached, "message"))
	}
	if d := engine.ReadTime(c.Gets, c.BodyGets); d > 0 {
		fmt.Fprintf(w, "Time: %s%s, because of Gmail's quota\n", atMost, Minutes(d))
	}
	if c.Quick {
		fmt.Fprintln(w, "It will take far fewer calls than that: Gmail sorts the mails by sender. "+
			"The result is then approximate, unless you use --exact.")
	}
	if p.Delete {
		fmt.Fprintln(w, "Moving the result to Trash needs further calls.")
	}
}

// Inbox says how full the inbox is: "Inbox: 7218 mails, ~512 MB". The ~ marks a
// size estimated from the mails whose size is known. With too few of those for
// an estimate, there is no size.
func Inbox(in engine.Inbox) string {
	s := "Inbox: " + Plural(in.Mails, "mail")
	if in.Sized < in.Mails && in.Sized < 100 {
		return s
	}
	about, mb := "", float64(in.Bytes)/1e6
	if in.Sized < in.Mails {
		about, mb = "~", mb*float64(in.Mails)/float64(in.Sized)
	}
	if mb < 10 {
		return fmt.Sprintf("%s, %s%.1f MB", s, about, mb)
	}
	return fmt.Sprintf("%s, %s%.0f MB", s, about, mb)
}

// Minutes formats an estimate.
func Minutes(d time.Duration) string { return fmt.Sprintf("about %d min", int(d.Minutes())) }

// Cell formats a value on one line, cut to width characters if width > 0.
func Cell(v any, width int) string {
	if v == nil {
		return "NULL"
	}
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	r := []rune(Clean(OneLine(fmt.Sprint(v))))
	if width > 0 && len(r) > width {
		r = append(r[:width-1], '…')
	}
	return string(r)
}

// Clean drops control characters. Mail is untrusted: it must not send escape
// codes to the terminal or change the direction of the text around it.
func Clean(s string) string {
	return strings.Map(func(c rune) rune {
		switch {
		case c < ' ', c >= 0x7f && c < 0xa0,
			c == 0x200e, c == 0x200f, c >= 0x202a && c <= 0x202e, c >= 0x2066 && c <= 0x2069:
			return -1
		}
		return c
	}, s)
}

// OneLine turns every run of white space into one space.
func OneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Plural counts things: "1 row", "2 rows".
func Plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
