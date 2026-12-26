// Package tui is the full-screen interface.
package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/zlidime/mailsql/internal/engine"
	"github.com/zlidime/mailsql/internal/text"
)

// Queries to start with. Reading a whole Gmail mailbox can take hours, so the
// one for live mail is small. The demo mails are too old for it.
const (
	StartSQL = "SELECT address, count(*) FROM mail\n" +
		"WHERE unread AND date >= date('now', 'localtime', '-30 days')\n" +
		"GROUP BY address ORDER BY 2 DESC"
	DemoSQL = "SELECT address, count(*) FROM mail\nGROUP BY address ORDER BY 2 DESC"
)

// Run shows the interface, with sql in the editor, until the user quits.
func Run(ctx context.Context, e *engine.Engine, sql string) error {
	_, err := tea.NewProgram(newModel(ctx, e, sql), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrInterrupted) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

type model struct {
	ctx    context.Context
	engine *engine.Engine
	width  int
	height int

	editor  textarea.Model
	editing bool        // keys go to the editor
	offer   *completion // column names for the word just typed, or nil

	result *engine.Result
	views  []*view         // the result, then what was opened from it
	marked map[string]bool // message IDs
	reader *reader         // covers the table while open
	ask    *engine.Preview // waiting for a yes or no

	// Only one task uses the mailbox at a time.
	busy   string // what is running, or ""
	cancel context.CancelFunc

	search  []string // Gmail searches of the last query
	fetched string   // progress of the last query
	warning string
	status  string
	failed  bool // status is an error

	inbox    string // how full the inbox is, or "" if not known yet
	inboxAsk int    // the last time it was asked for; older answers are dropped
}

// view is a table: a query result, or the mails behind one of its rows.
type view struct {
	title   string
	columns []string
	rows    [][]string
	behind  [][]string // message IDs per row; nil if unknown
	grouped bool       // Enter opens a list of mails rather than one mail
	cursor  int
	top     int // first row shown
	left    int // first column shown
}

// reader shows a long text.
type reader struct {
	title string
	text  string
	top   int
}

// Messages from the running task.
type (
	event struct { // msg came from a task, and more will follow
		msg  tea.Msg
		next <-chan tea.Msg
	}
	scanMsg  engine.Scan
	fetchMsg engine.Progress
	doneMsg  struct { // always the last one
		err error
		msg tea.Msg
	}
	resultMsg  struct{ *engine.Result }
	previewMsg struct{ *engine.Preview }
	trashedMsg struct{ ids []string }
	checkedMsg struct { // mails of an approximate result, now read
		*engine.Result
		dropped []string // do not belong to their rows
		preview *engine.Preview
		open    string // title of the list to open, if there is no preview
		ids     []string
	}
	readMsg  reader
	inboxMsg struct {
		engine.Inbox
		err error
		ask int
	}
)

func newModel(ctx context.Context, e *engine.Engine, sql string) *model {
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.CharLimit = 0
	ta.SetVirtualCursor(false)
	plain := textarea.StyleState{Selection: lipgloss.NewStyle().Reverse(true)}
	ta.SetStyles(textarea.Styles{Focused: plain, Blurred: plain})
	ta.SetValue(sql)
	ta.Focus()
	return &model{ctx: ctx, engine: e, editor: ta, editing: true, marked: map[string]bool{},
		status: "Write SQL and press F5 to run it."}
}

func (m *model) Init() tea.Cmd { return m.countInbox() }

// countInbox asks how full the inbox is. It does not count as the one task that
// uses the mailbox, so nobody has to wait for it.
func (m *model) countInbox() tea.Cmd {
	m.inboxAsk++
	ctx, box, ask := m.ctx, m.engine.Mailbox, m.inboxAsk
	return func() tea.Msg {
		in, err := box.Inbox(ctx)
		return inboxMsg{in, err, ask}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.editor.SetWidth(max(1, m.width-4))
		m.editor.SetHeight(m.editorHeight())
		return m, nil
	case event:
		m.handle(msg.msg)
		if done, last := msg.msg.(doneMsg); last {
			switch done.msg.(type) {
			case resultMsg, checkedMsg, trashedMsg: // more sizes are known, or mails gone
				return m, m.countInbox()
			}
			return m, nil
		}
		return m, wait(msg.next)
	case inboxMsg:
		// An error is not worth a message: the next query shows it, if it lasts.
		if msg.err == nil && msg.ask == m.inboxAsk {
			m.inbox = text.Inbox(msg.Inbox)
		}
		return m, nil
	case tea.KeyPressMsg:
		return m, m.key(msg)
	case tea.PasteMsg:
		m.offer = nil
	}
	if m.editing && m.ask == nil && m.reader == nil {
		var cmd tea.Cmd
		m.editor, cmd = m.editor.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) key(msg tea.KeyPressMsg) tea.Cmd {
	k := msg.String()
	offer := m.offer
	m.offer = nil // only typing brings it back
	switch {
	case k == "ctrl+c":
		if m.cancel != nil {
			m.cancel()
		}
		return tea.Quit
	case m.busy != "":
		if k == "esc" && m.cancel != nil {
			m.cancel()
		}
		return nil
	case m.ask != nil:
		pr := m.ask
		switch k {
		case "y", "Y":
			m.ask = nil
			return m.trash(pr)
		case "n", "N", "esc", "enter", "q", "Q":
			m.ask = nil
			m.say("Nothing was moved.")
		}
		return nil
	case k == "f5" || k == "ctrl+r":
		return m.run()
	case m.reader != nil:
		m.readerKey(k)
		return nil
	case offer != nil && m.offerKey(offer, k):
		return nil
	case k == "tab" || k == "shift+tab":
		m.edit(!m.editing)
		return nil
	case m.editing:
		if k == "esc" {
			m.edit(false)
			return nil
		}
		var cmd tea.Cmd
		m.editor, cmd = m.editor.Update(msg)
		if msg.Text != "" || k == "backspace" {
			m.offer = m.complete()
		}
		return cmd
	}
	return m.tableKey(k)
}

// edit moves the focus to the editor or away from it.
func (m *model) edit(on bool) {
	if !on && len(m.views) == 0 {
		return
	}
	m.editing = on
	if on {
		m.editor.Focus()
	} else {
		m.editor.Blur()
	}
}

func (m *model) tableKey(k string) tea.Cmd {
	if k == "q" || k == "Q" {
		return tea.Quit
	}
	if len(m.views) == 0 {
		return nil
	}
	v := m.view()
	page := max(1, m.tableHeight()-1)
	switch k {
	case "up", "k":
		v.cursor--
	case "down", "j":
		v.cursor++
	case "pgup":
		v.cursor -= page
	case "pgdown":
		v.cursor += page
	case "home", "g":
		v.cursor = 0
	case "end", "G":
		v.cursor = len(v.rows)
	case "left", "h":
		v.left = max(0, v.left-1)
	case "right", "l":
		v.left = min(len(v.columns)-1, v.left+1)
	case "esc", "backspace":
		if len(m.views) > 1 {
			m.views = m.views[:len(m.views)-1]
		}
	case "enter":
		return m.open()
	case "space":
		ids := v.selected()
		if v.behind == nil {
			m.fail(errUnknown)
			return nil
		}
		m.mark(ids)
		v.cursor++
	case "a", "A":
		switch {
		case v.behind == nil:
			m.fail(errUnknown)
		case v.grouped: // too easy to mark far more than meant
			m.fail(errors.New("A marks all mails in a list of mails; press Enter to open one"))
		default:
			m.mark(slices.Concat(v.behind...))
		}
	case "d", "D":
		return m.askTrash()
	}
	m.clamp()
	return nil
}

var errUnknown = errors.New("cannot tell which mails are behind this row; " +
	"use one SELECT from mail, without a join, DISTINCT or UNION")

func (m *model) view() *view { return m.views[len(m.views)-1] }

// clamp keeps the cursor on a row, and that row on the screen.
func (m *model) clamp() {
	v := m.view()
	v.cursor = max(0, min(v.cursor, len(v.rows)-1))
	h := m.tableHeight()
	v.top = max(0, min(v.top, v.cursor, len(v.rows)-h))
	v.top = max(v.top, v.cursor-h+1)
}

// selected returns the IDs behind the row under the cursor.
func (v *view) selected() []string {
	if v.behind == nil || len(v.rows) == 0 {
		return nil
	}
	return v.behind[v.cursor]
}

// mark marks these mails, or takes the marks off if all of them have one.
func (m *model) mark(ids []string) {
	on := !m.allMarked(ids)
	for _, id := range ids {
		if on {
			m.marked[id] = true
		} else {
			delete(m.marked, id)
		}
	}
	m.say(text.Plural(len(m.marked), "mail") + " marked.")
}

func (m *model) allMarked(ids []string) bool {
	return len(ids) > 0 && !slices.ContainsFunc(ids, func(id string) bool { return !m.marked[id] })
}

func (m *model) anyMarked(ids []string) bool {
	return slices.ContainsFunc(ids, func(id string) bool { return m.marked[id] })
}

// open drills down: from a group to its mails, or from a mail to its text.
func (m *model) open() tea.Cmd {
	v := m.view()
	if len(v.rows) == 0 {
		return nil
	}
	if v.behind == nil {
		m.fail(errUnknown)
		return nil
	}
	ids := m.newestFirst(v.selected())
	if len(ids) == 0 {
		return nil
	}
	if v.grouped {
		title := text.Cell(v.rows[v.cursor][0], 40)
		if !m.result.Checked(ids) {
			return m.check(ids, title)
		}
		m.list(title, ids)
		m.say("")
		return nil
	}
	return m.start("opening the mail", func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
		x, err := e.Read(ctx, ids[0])
		if err != nil {
			return nil, err
		}
		return readMsg{title: text.Cell(x.Subject, 60), text: strings.Join([]string{
			"From:    " + x.Sender, "To:      " + x.Recipient, "Date:    " + e.FormatDate(x.Date),
			"Subject: " + x.Subject, "Labels:  " + strings.Join(x.Labels, ", "), "", x.Body}, "\n")}, nil
	})
}

// list opens a table of mails.
func (m *model) list(title string, ids []string) {
	mails := &view{title: title, columns: []string{"date", "sender", "subject"}}
	for _, id := range m.newestFirst(ids) {
		x := m.result.Mails[id]
		mails.rows = append(mails.rows, cells([]any{m.engine.FormatDate(x.Date), x.Sender, x.Subject}))
		mails.behind = append(mails.behind, []string{id})
	}
	m.views = append(m.views, mails)
}

// check reads mails that Gmail put behind a row of an approximate result, and
// then opens them as a list, or asks about trashing them if title is "".
func (m *model) check(ids []string, title string) tea.Cmd {
	r := m.result
	return m.start("reading "+text.Plural(len(ids), "mail"), func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
		r, kept, err := e.Check(ctx, r, ids)
		if err != nil {
			return nil, err
		}
		msg := checkedMsg{Result: r, open: title, ids: kept}
		msg.dropped = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(kept, id) })
		if title == "" && len(kept) > 0 {
			msg.preview, err = e.PreviewIDs(r, kept)
		}
		return msg, err
	})
}

func (m *model) newestFirst(ids []string) []string {
	ids = slices.Clone(ids)
	slices.SortStableFunc(ids, func(a, b string) int {
		return m.result.Mails[b].Date.Compare(m.result.Mails[a].Date)
	})
	return ids
}

// askTrash asks about the marked mails, or the row under the cursor if none are.
func (m *model) askTrash() tea.Cmd {
	v := m.view()
	ids := m.markedIDs()
	if len(ids) == 0 {
		if v.behind == nil {
			m.fail(errUnknown)
			return nil
		}
		ids = v.selected()
	}
	if len(ids) == 0 {
		return nil
	}
	if err := m.engine.AllowPick(m.result, ids); err != nil {
		m.fail(err)
		return nil
	}
	if !m.result.Checked(ids) {
		return m.check(ids, "")
	}
	pr, err := m.engine.PreviewIDs(m.result, ids)
	if err != nil {
		m.fail(err)
		return nil
	}
	m.ask = pr
	return nil
}

func (m *model) markedIDs() []string {
	var ids []string
	for id := range m.marked {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (m *model) readerKey(k string) {
	r := m.reader
	page := max(1, m.readerHeight()-1)
	switch k {
	case "up", "k":
		r.top--
	case "down", "j":
		r.top++
	case "pgup":
		r.top -= page
	case "pgdown", "space":
		r.top += page
	case "home", "g":
		r.top = 0
	case "end", "G":
		r.top = 1 << 30
	case "esc", "enter", "q", "Q", "backspace":
		m.reader = nil
		return
	}
	r.top = max(0, min(r.top, len(m.readerLines())-m.readerHeight()))
}

// run runs the SQL in the editor.
func (m *model) run() tea.Cmd {
	p, err := m.engine.NewPlan(m.editor.Value())
	if err != nil {
		m.fail(err)
		return nil
	}
	m.reader = nil
	m.search, m.fetched, m.warning = nil, "", ""
	switch {
	case p.Explain:
		return m.start("asking Gmail", func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
			c, err := e.Cost(ctx, p)
			if err != nil {
				return nil, err
			}
			var b strings.Builder
			text.Explain(&b, p, c)
			return readMsg{title: "EXPLAIN", text: b.String()}, nil
		})
	case p.Delete:
		return m.start("finding mails", func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
			pr, err := e.PreviewDelete(ctx, p)
			return previewMsg{pr}, err
		})
	}
	return m.start("running", func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
		r, err := e.Select(ctx, p)
		return resultMsg{r}, err
	})
}

func (m *model) trash(pr *engine.Preview) tea.Cmd {
	cmd := m.start("moving "+text.Plural(len(pr.IDs), "mail")+" to Trash",
		func(ctx context.Context, e *engine.Engine) (tea.Msg, error) {
			return trashedMsg{pr.IDs}, e.Trash(ctx, pr)
		})
	m.cancel = nil // stopping halfway would leave it unclear what was moved
	return cmd
}

// start runs a task in the background. Its messages arrive as events.
func (m *model) start(what string, task func(context.Context, *engine.Engine) (tea.Msg, error)) tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	m.busy, m.cancel = what, cancel
	m.say("")
	ch := make(chan tea.Msg, 1)
	send := func(msg tea.Msg) {
		select {
		case ch <- msg:
		case <-m.ctx.Done():
		}
	}
	e := *m.engine
	e.OnScan = func(s engine.Scan) { send(scanMsg(s)) }
	e.OnFetch = func(p engine.Progress) { send(fetchMsg(p)) }
	go func() {
		defer cancel()
		msg, err := task(ctx, &e)
		send(doneMsg{err, msg})
	}()
	return wait(ch)
}

func wait(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg { return event{<-ch, ch} }
}

// handle takes a message from the running task.
func (m *model) handle(msg tea.Msg) {
	switch msg := msg.(type) {
	case scanMsg:
		m.search = append(m.search, text.Search(engine.Scan(msg)))
		switch {
		case len(msg.Words) > 0 && len(msg.Hints) > 0:
			m.warning = text.OneLine(msg.Hints[0]) + "; LIKE can miss mails (--strict avoids it)"
		case len(msg.Words) > 0:
			m.warning = "Gmail matches whole words, so LIKE can miss mails (--strict avoids it)"
		case len(msg.Hints) > 0:
			m.warning = text.OneLine(msg.Hints[0])
		}
	case fetchMsg:
		m.fetched = text.Plural(msg.Total, "mail") + " to read"
		if msg.Done < msg.Total {
			m.fetched += fmt.Sprintf(" | fetching %d%%", msg.Done*100/msg.Total)
		}
		if msg.Left > 0 {
			m.fetched += " | " + text.Minutes(msg.Left) + " left"
		}
	case doneMsg:
		m.busy, m.cancel = "", nil
		switch {
		case errors.Is(msg.err, context.Canceled):
			m.fetched = ""
			m.say("Cancelled.")
		case msg.err != nil:
			m.fail(msg.err)
		default:
			m.finish(msg.msg)
		}
	}
}

func (m *model) finish(msg tea.Msg) {
	switch msg := msg.(type) {
	case resultMsg:
		m.result = msg.Result
		clear(m.marked)
		v := &view{title: "Result", columns: msg.Columns, behind: msg.Behind, grouped: msg.Grouped}
		for _, row := range msg.Rows {
			v.rows = append(v.rows, cells(row))
		}
		m.views = []*view{v}
		m.fetched = text.Plural(msg.Fetched, "mail") + " read"
		if msg.Cached > 0 {
			m.fetched += fmt.Sprintf(", %d from the cache", msg.Cached)
		}
		if msg.Approximate {
			m.fetched = text.Used(msg.Result, "mail")
			m.warning = "Counts are " + text.Approximate
		}
		if msg.Incomplete {
			m.warning = fmt.Sprintf("Stopped at %d mails (--max-scan), so rows and counts may be wrong", m.engine.MaxScan)
		}
		m.say(text.Plural(len(v.rows), "row") + ".")
		m.edit(false)
	case previewMsg:
		m.fetched = text.Plural(msg.Fetched, "mail") + " read"
		if len(msg.IDs) == 0 {
			m.say("Nothing matches.")
			return
		}
		m.ask = msg.Preview
	case checkedMsg:
		m.result = msg.Result
		m.fetched = text.Used(msg.Result, "mail")
		m.say("")
		if len(msg.dropped) > 0 {
			m.remove(msg.dropped)
			m.say(text.Plural(len(msg.dropped), "mail") + " left out: not from this sender, or changed since.")
		}
		switch {
		case msg.preview != nil:
			m.ask = msg.preview
		case len(msg.ids) > 0:
			m.list(msg.open, msg.ids)
		}
	case trashedMsg:
		m.remove(msg.ids)
		m.say("Moved " + text.Plural(len(msg.ids), "mail") + " to Trash. Press F5 to refresh the counts.")
	case readMsg:
		m.reader = (*reader)(&msg)
	}
}

// remove takes trashed mails out of the open tables. Values such as counts stay
// as they were.
func (m *model) remove(ids []string) {
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
		delete(m.marked, id)
	}
	for _, v := range m.views {
		if v.behind == nil {
			continue
		}
		var rows, behind [][]string
		cursor := v.cursor // stays on its mail
		for i, old := range v.behind {
			left := slices.DeleteFunc(slices.Clone(old), func(id string) bool { return gone[id] })
			if len(left) > 0 || len(old) == 0 {
				rows, behind = append(rows, v.rows[i]), append(behind, left)
			} else if i < v.cursor {
				cursor--
			}
		}
		v.rows, v.behind, v.cursor = rows, behind, cursor
	}
	for len(m.views) > 1 && len(m.view().rows) == 0 {
		m.views = m.views[:len(m.views)-1]
	}
	if len(m.views) > 0 {
		m.clamp()
	}
}

func (m *model) say(s string)   { m.status, m.failed = s, false }
func (m *model) fail(err error) { m.status, m.failed = text.OneLine(err.Error()), true }

func cells(row []any) []string {
	out := make([]string, len(row))
	for i, v := range row {
		out[i] = text.Cell(v, 200)
	}
	return out
}
