// Command mailsql queries and cleans up Gmail with SQL.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"

	"github.com/zlidime/mailsql/internal/engine"
	"github.com/zlidime/mailsql/internal/fake"
	"github.com/zlidime/mailsql/internal/gmail"
	"github.com/zlidime/mailsql/internal/text"
	"github.com/zlidime/mailsql/internal/tui"
)

const usage = `Usage: mailsql [flags] ["SQL"]

Without SQL it opens the full-screen interface. The first run signs in to Gmail;
README.md says how to set that up. --demo needs no setup.

  mailsql "SELECT address, count(*) FROM mail WHERE unread GROUP BY address"
  mailsql "EXPLAIN SELECT * FROM mail WHERE unread"
  mailsql --demo "DELETE FROM mail WHERE sender LIKE '%deals%'"

Flags:
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "mailsql:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("mailsql", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {
		io.WriteString(errOut, usage)
		fs.PrintDefaults()
	}
	demo := fs.Bool("demo", false, "use a made-up mailbox instead of Gmail")
	strict := fs.Bool("strict", false, "do not send text conditions to Gmail; slower, but misses nothing")
	exact := fs.Bool("exact", false, "read every mail, even if a much faster approximate count is possible")
	maxScan := fs.Int("max-scan", 10000, "most messages to read per reference to mail; 0 means no limit")
	maxDelete := fs.Int("max-delete", 500, "most messages one DELETE may move to Trash")
	noCache := fs.Bool("no-cache", false, "neither use nor keep senders, subjects and so on in a file")
	clearCache := fs.Bool("clear-cache", false, "empty the cache of senders, subjects and so on, and do nothing else")
	width := fs.Int("width", 40, "cut values to this many characters; 0 shows them whole")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return errors.New("expected at most one SQL statement, in quotes")
	}
	if *clearCache {
		if fs.NArg() > 0 || fs.NFlag() > 1 {
			return errors.New("use --clear-cache on its own, without SQL or other flags")
		}
		cacheDir, err := gmail.CacheDir()
		if err != nil {
			return err
		}
		if err := gmail.ClearCache(cacheDir); err != nil {
			return err
		}
		fmt.Fprintln(out, "Cleared the mail cache.")
		return nil
	}
	e := &engine.Engine{Strict: *strict, Exact: *exact, MaxScan: *maxScan, MaxDelete: *maxDelete}
	if *demo {
		e.Mailbox = fake.Demo()
	} else {
		if fs.NArg() == 1 { // a mistake in the SQL should not need a sign-in to show
			if _, err := e.NewPlan(fs.Arg(0)); err != nil {
				return err
			}
		}
		dir, err := gmail.Dir()
		if err != nil {
			return err
		}
		cacheDir := ""
		if !*noCache {
			if cacheDir, err = gmail.CacheDir(); err != nil {
				return err
			}
		}
		if e.Mailbox, err = gmail.Open(ctx, dir, cacheDir, errOut); err != nil {
			return err
		}
	}
	if fs.NArg() == 0 {
		if *demo {
			return tui.Run(ctx, e, tui.DemoSQL)
		}
		return tui.Run(ctx, e, tui.StartSQL)
	}
	p, err := e.NewPlan(fs.Arg(0))
	if err != nil {
		return err
	}
	if p.Explain {
		c, err := e.Cost(ctx, p)
		if err != nil {
			return err
		}
		text.Explain(out, p, c)
		return nil
	}
	e.OnScan = func(s engine.Scan) { text.Describe(errOut, s) }
	if isTerminal(errOut) {
		e.OnFetch = func(p engine.Progress) { progress(errOut, p) }
	}
	if p.Delete {
		return remove(ctx, e, p, *width, in, out)
	}
	r, err := e.Select(ctx, p)
	if err != nil {
		return err
	}
	table(out, r.Columns, r.Rows, *width)
	fmt.Fprintf(errOut, "%s from %s\n", text.Plural(len(r.Rows), "row"), text.Used(r, "message"))
	if r.Approximate {
		fmt.Fprintln(errOut, "This is", text.Approximate)
	}
	if r.Incomplete {
		fmt.Fprintf(errOut, "Warning: stopped at %d messages (--max-scan), so rows and counts may be wrong\n", *maxScan)
	}
	return nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// progress keeps one line up to date, and clears it at the end.
func progress(w io.Writer, p engine.Progress) {
	fmt.Fprint(w, "\r\x1b[K")
	if p.Done == p.Total {
		return
	}
	fmt.Fprintf(w, "Read %d of %s", p.Done, text.Plural(p.Total, "message"))
	if p.Left > 0 {
		fmt.Fprintf(w, ", %s left (Ctrl+C stops)", text.Minutes(p.Left))
	}
}

func remove(ctx context.Context, e *engine.Engine, p *engine.Plan, width int, in io.Reader, out io.Writer) error {
	pr, err := e.PreviewDelete(ctx, p)
	if err != nil {
		return err
	}
	if len(pr.IDs) == 0 {
		fmt.Fprintln(out, "Nothing matches.")
		return nil
	}
	const sample = 5
	n := text.Plural(len(pr.IDs), "message")
	fmt.Fprintf(out, "Matches %s (%d read).", n, pr.Fetched)
	if len(pr.IDs) > sample {
		fmt.Fprintf(out, " The newest %d:", sample)
	}
	fmt.Fprint(out, "\n\n")
	table(out, []string{"date", "sender", "subject"}, pr.Rows[:min(sample, len(pr.Rows))], width)
	fmt.Fprintf(out, "\nMove %s to Trash? [y/N] ", n)
	answer, err := ask(ctx, in)
	if err != nil {
		fmt.Fprintln(out, "\nNothing was moved.")
		return err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
	default:
		fmt.Fprintln(out, "\nNothing was moved.")
		return nil
	}
	if err := e.Trash(ctx, pr); err != nil {
		return err
	}
	fmt.Fprintf(out, "Moved %s to Trash.\n", n)
	return nil
}

// ask reads one line, unless the user presses Ctrl+C first.
func ask(ctx context.Context, in io.Reader) (string, error) {
	var line string
	var err error
	done := make(chan struct{})
	go func() {
		line, err = bufio.NewReader(in).ReadString('\n')
		close(done)
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
	}
	if err == io.EOF {
		err = nil
	}
	return line, err
}

func table(out io.Writer, columns []string, rows [][]any, width int) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	line := make([]string, len(columns))
	rule := make([]string, len(columns))
	for i, c := range columns {
		line[i] = text.Cell(c, width)
		rule[i] = strings.Repeat("-", len([]rune(line[i])))
	}
	fmt.Fprintln(w, strings.Join(line, "\t"))
	fmt.Fprintln(w, strings.Join(rule, "\t"))
	for _, row := range rows {
		for i, v := range row {
			line[i] = text.Cell(v, width)
		}
		fmt.Fprintln(w, strings.Join(line, "\t"))
	}
	w.Flush()
}
