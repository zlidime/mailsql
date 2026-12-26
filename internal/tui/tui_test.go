package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/zlidime/mailsql/internal/engine"
	"github.com/zlidime/mailsql/internal/fake"
	"github.com/zlidime/mailsql/internal/text"
)

type app struct {
	*testing.T
	*model
	box  *fake.Mailbox
	quit bool
}

func open(t *testing.T) *app {
	box := fake.Demo()
	e := &engine.Engine{Mailbox: box, MaxDelete: 500, MaxScan: 10000, Location: time.UTC}
	a := &app{T: t, model: newModel(context.Background(), e, DemoSQL), box: box}
	a.send(tea.WindowSizeMsg{Width: 100, Height: 30})
	return a
}

// send delivers a message and everything that follows from it.
func (a *app) send(msg tea.Msg) {
	a.Helper()
	for msg != nil {
		if _, ok := msg.(tea.QuitMsg); ok {
			a.quit = true
			return
		}
		_, cmd := a.Update(msg)
		a.screen()
		if msg = nil; cmd != nil {
			msg = cmd()
		}
	}
}

var special = map[string]tea.KeyPressMsg{
	"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab},
	"down": {Code: tea.KeyDown}, "up": {Code: tea.KeyUp}, "end": {Code: tea.KeyEnd}, "right": {Code: tea.KeyRight},
	"space": {Code: tea.KeySpace, Text: " "}, "f5": {Code: tea.KeyF5}, "ctrl+c": {Code: 'c', Mod: tea.ModCtrl},
}

func (a *app) press(keys ...string) {
	a.Helper()
	for _, k := range keys {
		msg, ok := special[k]
		if !ok {
			msg = tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		}
		a.send(msg)
	}
}

func (a *app) query(sql string) {
	a.Helper()
	a.editor.SetValue(sql)
	a.press("f5")
}

// screen returns what is shown, and checks that it fits the window exactly.
func (a *app) screen() string {
	a.Helper()
	s := ansi.Strip(a.View().Content)
	if a.width < minWidth || a.height < minHeight {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) != a.height {
		a.Fatalf("%d lines in a window of %d:\n%s", len(lines), a.height, s)
	}
	for _, l := range lines {
		if w := ansi.StringWidth(l); w != a.width {
			a.Fatalf("line is %d wide in a window of %d: %q", w, a.width, l)
		}
	}
	return s
}

func (a *app) shows(want ...string) {
	a.Helper()
	s := a.screen()
	for _, w := range want {
		if !strings.Contains(s, w) {
			a.Fatalf("screen does not show %q:\n%s", w, s)
		}
	}
}

const bySender = `SELECT sender, count(*) FROM mail WHERE unread GROUP BY sender ORDER BY 2 DESC`

func TestDrillDownAndTrash(t *testing.T) {
	a := open(t)
	a.query(bySender)
	a.shows("Gmail: is:unread", "391 mails read", "6 rows.", "deals@shop.example", "232 mails")
	searches, fetched := len(a.box.Searches), len(a.box.Fetched)

	a.press("down", "enter")
	a.shows("Mails: Tech Weekly")
	if n := len(a.views[1].rows); n != 105 {
		t.Fatalf("%d mails behind the row, want 105", n)
	}
	if len(a.box.Searches) != searches || len(a.box.Fetched) != fetched {
		t.Error("opening a group used Gmail")
	}

	a.press("space", "space")
	want := []string{a.views[1].behind[0][0], a.views[1].behind[1][0]}
	a.shows("2 mails marked.", "* ")
	here := a.view().selected()[0]
	a.press("d")
	a.shows("Move 2 mails to Trash?")
	if a.box.Trashed != nil {
		t.Fatal("trashed before asking")
	}
	a.press("y")
	if !slices.Equal(slices.Sorted(slices.Values(a.box.Trashed)), slices.Sorted(slices.Values(want))) {
		t.Errorf("trashed %v, want %v", a.box.Trashed, want)
	}
	a.shows("Moved 2 mails to Trash.")
	if got := a.view().selected()[0]; got != here {
		t.Errorf("the cursor moved from %s to %s", here, got)
	}
	if n := len(a.views[1].rows); n != 103 {
		t.Errorf("%d mails left in the list, want 103", n)
	}
	a.press("esc")
	if len(a.views) != 1 || len(a.view().selected()) != 103 {
		t.Error("the group still holds the trashed mails")
	}
	a.press("f5")
	a.shows("103")
}

func TestOnlyYesTrashes(t *testing.T) {
	for _, k := range []string{"enter", "esc", "n", "q"} {
		a := open(t)
		a.query(bySender)
		a.press("end", "D")
		a.shows("Move 2 mails to Trash?")
		a.press("x") // not an answer
		a.press(k)
		a.shows("Nothing was moved.")
		if a.box.Trashed != nil || a.quit {
			t.Errorf("%s: trashed %v, quit %v", k, a.box.Trashed, a.quit)
		}
	}
}

func TestMarkGroup(t *testing.T) {
	a := open(t)
	a.query(bySender)
	a.press("end", "space")
	a.shows("2 mails marked.", "* Јелена")
	a.press("enter", "space")
	a.press("esc")
	a.shows("1 mail marked.", "- Јелена")
}

func TestLettersInEditor(t *testing.T) {
	a := open(t)
	a.query(bySender)
	a.press("tab")
	a.editor.SetValue("")
	a.press("d", "q", "D", "Q", "space", "j", "enter", "y")
	if got := a.editor.Value(); got != "dqDQ j\ny" || a.quit || a.ask != nil {
		t.Errorf("editor holds %q, quit %v", got, a.quit)
	}
	a.press("tab", "q")
	if !a.quit {
		t.Error("Q does not quit from the table")
	}
}

func TestDeleteStatement(t *testing.T) {
	a := open(t)
	a.query(`DELETE FROM mail WHERE sender LIKE '%vlada%'`)
	a.shows("Move 40 mails to Trash?", "Vlada Petrović")
	if a.box.Trashed != nil {
		t.Fatal("trashed before asking")
	}
	a.press("y")
	if len(a.box.Trashed) != 40 {
		t.Errorf("trashed %d", len(a.box.Trashed))
	}
}

func TestReadMail(t *testing.T) {
	a := open(t)
	a.query(`SELECT subject FROM mail WHERE sender LIKE '%vlada%'`)
	a.shows("Warning: Gmail matches whole words")
	if a.box.Bodies {
		t.Fatal("fetched bodies for the table")
	}
	i := slices.IndexFunc(a.view().rows, func(r []string) bool { return r[0] == "Contract draft" })
	for range i {
		a.press("down")
	}
	a.press("enter")
	a.shows("Here is the contract draft.", "From:    Vlada")
	a.press("esc")
	a.shows("Preview")
}

func TestExplain(t *testing.T) {
	a := open(t)
	a.query("EXPLAIN " + bySender)
	a.shows("EXPLAIN", "Gmail search: is:unread", "API calls: 392")
	if a.box.Fetched != nil {
		t.Error("EXPLAIN fetched mail")
	}
}

func TestErrors(t *testing.T) {
	a := open(t)
	a.query(`SELECT nope FROM mail`)
	a.shows("no such column: nope")
	a.query(`DELETE FROM mail`)
	a.shows("refusing DELETE without WHERE")
	a.query(`SELECT DISTINCT sender FROM mail`)
	a.press("d")
	a.shows("cannot tell which mails")
	a.engine.MaxDelete = 1
	a.query(bySender)
	a.press("d")
	a.shows("the limit is 1")
	a.engine.MaxScan = 10
	a.query(bySender)
	a.shows("Stopped at 10 mails")
	a.press("d")
	a.shows("a scan stopped")
	if a.ask != nil || a.box.Trashed != nil {
		t.Error("allowed a delete it should refuse")
	}
	a.query(`SELECT count(*) FROM mail WHERE size < 0`)
	a.press("enter", "space", "d")
	a.query(`SELECT id FROM mail WHERE size < 0`)
	a.press("enter", "space", "d", "down", "up")
}

// Esc stops a running query and keeps the old result.
func TestCancel(t *testing.T) {
	a := open(t)
	a.query(bySender)
	a.editor.SetValue(`SELECT * FROM mail`)
	_, cmd := a.Update(special["f5"])
	a.shows("Esc cancels.")
	a.press("d", "q", "f5") // ignored while busy
	a.press("esc")
	a.send(cmd())
	a.shows("Cancelled.")
	if len(a.view().rows) != 6 || a.quit || a.busy != "" {
		t.Error("lost the old result")
	}
}

func TestSizes(t *testing.T) {
	for _, s := range [][2]int{{1, 1}, {40, 16}, {60, 20}, {200, 70}, {80, 24}} {
		a := open(t)
		a.send(tea.WindowSizeMsg{Width: s[0], Height: s[1]})
		a.query(`SELECT * FROM mail`)
		a.press("end", "right", "right", "enter", "esc", "d", "n", "tab")
	}
}

func TestStartQueries(t *testing.T) {
	a := open(t)
	a.press("f5")
	a.shows("deals@shop.example", "260")
	a.box.Messages = append(a.box.Messages, fake.Message{ID: "new", From: "New <new@x.example>",
		Date: time.Now().Add(-time.Hour), Labels: []string{"UNREAD"}})
	a.query(StartSQL)
	a.shows("new@x.example")
	if s := a.box.Searches[len(a.box.Searches)-1]; !strings.HasPrefix(s, "is:unread after:") {
		t.Errorf("searched %q", s)
	}
	if strings.Contains(a.screen(), "deals@") {
		t.Error("shows old mail")
	}
}

// Groups that Gmail sorted are read before they are listed or trashed.
func TestApproximate(t *testing.T) {
	a := open(t)
	a.query(DemoSQL)
	a.shows("approximate", "deals@shop.example", "260", "Not read yet")
	read := len(a.box.Fetched)
	if read > 150 {
		t.Errorf("read %d mails", read)
	}
	a.press("enter")
	a.shows("Mails: deals@shop.example", "Last chance to save")
	if len(a.box.Fetched) < 250 {
		t.Error("did not read the group")
	}
	a.press("esc", "end", "d")
	a.shows("Move 25 mails to Trash?", "Јелена")
	a.press("y")
	a.shows("Moved 25 mails")
	for _, x := range a.box.Messages {
		if slices.Contains(x.Labels, "TRASH") != strings.Contains(x.From, "jelena@") {
			t.Fatalf("%s: %v", x.From, x.Labels)
		}
	}
}

func TestMarkAll(t *testing.T) {
	a := open(t)
	a.query(bySender)
	a.press("a")
	if len(a.marked) != 0 {
		t.Fatal("marked every mail of every sender")
	}
	a.press("end", "enter") // 2 mails from Jelena
	a.shows("A all")
	a.press("a")
	a.shows("2 mails marked.")
	a.press("a")
	a.shows("0 mails marked.")
	a.press("space", "a") // the rest too
	a.shows("2 mails marked.")
	a.press("d")
	a.shows("Move 2 mails to Trash?")
	if a.box.Trashed != nil {
		t.Fatal("trashed before asking")
	}
	a.press("y")
	a.shows("Moved 2 mails to Trash.")
	for _, x := range a.box.Messages {
		gone := strings.Contains(x.From, "jelena@") && slices.Contains(x.Labels, "UNREAD")
		if slices.Contains(x.Labels, "TRASH") != gone {
			t.Errorf("%s: %v", x.From, x.Labels)
		}
	}
}

func TestMistakes(t *testing.T) {
	a := open(t)
	a.query(`SELECT address, count(*) FROM mail`)
	a.shows("add GROUP BY address")
	a.query(`SELECT address FROM mail WHERE address = '%deals%'`)
	a.shows("0 rows.", "% only works with LIKE: address LIKE '%deals%'")
	a.query(`SELECT address FROM mail WHERE address = '%deals%' AND subject LIKE '%off%'`)
	a.shows("% only works with LIKE", "LIKE can miss mails")
}

func TestInbox(t *testing.T) {
	a := open(t)
	a.send(tea.WindowSizeMsg{Width: 117, Height: 30})
	corner := func(line int) string { // 1 is the last line
		l := strings.Split(a.screen(), "\n")
		return strings.TrimRight(l[len(l)-line], " ")
	}
	if strings.Contains(a.screen(), "Inbox") {
		t.Error("shows the inbox before it is known")
	}
	a.send(a.Init()())
	in, _ := a.box.Inbox(t.Context())
	want := text.Inbox(in)
	if in.Mails == 0 || !strings.HasSuffix(corner(1), " "+want) {
		t.Fatalf("got %q, want %q at the end", corner(1), want)
	}

	// Moving mail to Trash updates it.
	a.query(bySender)
	a.press("end", "d", "y")
	in.Mails -= 2
	if now, _ := a.box.Inbox(t.Context()); now.Mails != in.Mails || !strings.HasSuffix(corner(1), text.Inbox(now)) {
		t.Errorf("got %q after moving 2 mails to Trash, want %d", corner(1), in.Mails)
	}

	// An answer from before that comes too late.
	before := corner(1)
	a.send(inboxMsg{engine.Inbox{Mails: 99999}, nil, a.inboxAsk - 1})
	a.send(inboxMsg{engine.Inbox{}, context.Canceled, a.inboxAsk})
	if corner(1) != before {
		t.Errorf("got %q, want %q", corner(1), before)
	}

	a.press("enter")
	if !strings.HasSuffix(corner(1), a.inbox) {
		t.Errorf("got %q in a list of mails", corner(1))
	}
	// Without room next to the key help it goes one line up.
	a.send(tea.WindowSizeMsg{Width: 100, Height: 30})
	if strings.Contains(corner(1), "Inbox") || !strings.HasSuffix(corner(2), a.inbox) || !strings.HasSuffix(corner(1), "Q quit") {
		t.Errorf("got %q and %q", corner(2), corner(1))
	}
	for w := minWidth; w < 160; w++ {
		a.send(tea.WindowSizeMsg{Width: w, Height: 30})
	}
	if !strings.HasSuffix(corner(1), a.inbox) {
		t.Errorf("got %q in a wide window", corner(1))
	}
}

func TestComplete(t *testing.T) {
	a := open(t)
	typed := func(sql string) {
		t.Helper()
		a.editor.SetValue("")
		for _, r := range sql {
			if r == '\n' {
				a.press("enter")
			} else {
				a.send(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
		}
	}
	is := func(want string) {
		t.Helper()
		if got := a.editor.Value(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	typed("SELECT s")
	a.shows("│ sender  │", "│ subject │", "│ size    │", "Enter or Tab take it")
	lines := strings.Split(a.screen(), "\n")
	if !strings.HasPrefix(lines[1], "│ SELECT s") || !strings.HasPrefix(ansi.Cut(lines[3], 7, 40), "│ sender  │") {
		t.Errorf("the list is not below the word:\n%s", a.screen())
	}
	a.press("down", "enter")
	is("SELECT subject")
	if a.offer != nil {
		t.Error("the list stays open")
	}
	typed("SELECT date,\n lower(m.S")
	a.press("up", "tab") // from the first to the last
	is("SELECT date,\n lower(m.size")

	// Typing on narrows the list. Esc closes it, and Enter is then a new line.
	typed("SELECT su")
	if len(a.offer.names) != 1 {
		t.Errorf("offers %v", a.offer.names)
	}
	a.press("esc")
	if !a.editing || strings.Contains(a.screen(), "│ subject │") {
		t.Error("Esc does not just close the list")
	}
	a.press("enter")
	is("SELECT su\n")

	// It covers wide characters and fits at every edge.
	a.query(`SELECT '日本語日本語日本語日本語日本語' FROM mail`)
	a.press("tab")
	for w := minWidth; w < 60; w++ {
		a.send(tea.WindowSizeMsg{Width: w, Height: minHeight})
		a.editor.SetValue("x\n" + strings.Repeat("y ", (w-8)/2))
		if a.press("s"); a.offer == nil {
			t.Fatal("no list")
		}
	}
	a.send(tea.WindowSizeMsg{Width: 100, Height: 30})

	// In the middle of a line.
	typed("SELECT  FROM mail -- č")
	a.editor.SetCursorColumn(7)
	a.press("h", "a", "s", "tab")
	is("SELECT has_attachment FROM mail -- č")
	a.editor.SetCursorColumn(0) // right before a word
	if a.press("s"); a.offer != nil {
		t.Error("offers names inside a word")
	}

	for _, sql := range []string{"SELECT x", "SELECT subject", "WHERE subject LIKE 'sen", `WHERE "sen`, "-- sen",
		"/* \n sen", "SELECT s ", "WHERE subject = 'it''s sen", "sen\n"} {
		typed(sql)
		if a.offer != nil {
			t.Errorf("%q: offers %v", sql, a.offer.names)
		}
	}
	for _, sql := range []string{"WHERE subject LIKE 'x' AND sen", "-- it's\nsen", "/* ' */ sen"} {
		typed(sql)
		if a.offer == nil {
			t.Errorf("%q: offers nothing", sql)
		}
	}

	// Tab still goes to the table when there is nothing to complete.
	a.query(bySender)
	a.press("tab", "end", "tab")
	if a.editing {
		t.Error("Tab does not leave the editor")
	}
	a.press("tab")
	typed("SELECT su")
	a.press("esc", "esc")
	if a.editing || a.offer != nil {
		t.Error("Esc does not leave the editor")
	}
}
