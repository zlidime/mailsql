package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"mailsql/internal/text"
)

const minWidth, minHeight = 40, 16

// Only the terminal's own colors, so it suits light and dark themes.
var (
	bold    = lipgloss.NewStyle().Bold(true)
	faint   = lipgloss.NewStyle().Faint(true)
	reverse = lipgloss.NewStyle().Reverse(true)
	accent  = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
	yellow  = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	red     = lipgloss.NewStyle().Foreground(lipgloss.Red)
)

// Heights are of the inside of a box. Around them go 6 border lines, the
// status line and the key help.
func (m *model) editorHeight() int  { return min(5, max(2, m.height/6)) }
func (m *model) previewHeight() int { return min(8, max(2, m.height/5)) }
func (m *model) tableHeight() int { // without the column names
	return max(1, m.height-m.editorHeight()-m.previewHeight()-8-1)
}
func (m *model) readerHeight() int { // covers the table and the preview
	return m.tableHeight() + 1 + m.previewHeight() + 2
}

func (m *model) View() tea.View {
	v := tea.View{AltScreen: true, WindowTitle: "mailsql"}
	if m.width < minWidth || m.height < minHeight {
		v.Content = fmt.Sprintf("Make the window at least %dx%d.", minWidth, minHeight)
		return v
	}
	covered := m.ask != nil || m.reader != nil
	out := m.box("SQL", strings.Split(m.editor.View(), "\n"), m.editorHeight(), m.editing && !covered)
	switch {
	case m.ask != nil:
		out = append(out, m.box("Move to Trash?", m.askLines(), m.readerHeight(), true)...)
	case m.reader != nil:
		lines := m.readerLines()
		lines = lines[min(m.reader.top, len(lines)):]
		out = append(out, m.box(m.reader.title, lines, m.readerHeight(), true)...)
	default:
		out = append(out, m.box(m.tableTitle(), m.tableLines(), m.tableHeight()+1, !m.editing)...)
		out = append(out, m.box("Preview", m.previewLines(), m.previewHeight(), false)...)
	}
	out = append(out, m.bottomLines()...)
	v.Content = strings.Join(out, "\n")
	if m.editing && !covered && m.busy == "" {
		if c := m.editor.Cursor(); c != nil {
			c.X += 2
			c.Y++
			v.Cursor = c
		}
	}
	return v
}

// fit cuts or pads s to exactly width cells.
func (m *model) fit(s string, width int) string {
	s = ansi.Truncate(s, width, "…")
	return s + strings.Repeat(" ", max(0, width-ansi.StringWidth(s)))
}

func (m *model) box(title string, lines []string, height int, focused bool) []string {
	border := faint
	if focused {
		border = accent
	}
	inside := m.width - 4
	title = ansi.Truncate(title, inside-2, "…")
	out := []string{border.Render("╭ ") + title +
		border.Render(" "+strings.Repeat("─", m.width-4-ansi.StringWidth(title))+"╮")}
	for i := range height {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		out = append(out, border.Render("│ ")+m.fit(line, inside)+border.Render(" │"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", m.width-2)+"╯"))
}

func (m *model) tableTitle() string {
	parts := []string{"Result"}
	if len(m.search) > 0 {
		parts[0] = "Gmail: " + text.Cell(strings.Join(m.search, "  +  "), max(20, m.width/2))
	}
	if m.fetched != "" {
		parts = append(parts, m.fetched)
	}
	if len(m.views) > 1 {
		parts = append(parts, "Mails: "+m.view().title)
	}
	return strings.Join(parts, " | ")
}

func (m *model) tableLines() []string {
	if len(m.views) == 0 {
		return []string{faint.Render("No result yet.")}
	}
	v := m.view()
	widths := v.widths(m.width - 4 - 2)
	line := func(cells []string) string {
		var b strings.Builder
		for i := v.left; i < len(cells); i++ {
			b.WriteString(m.fit(cells[i], widths[i]) + "  ")
		}
		return b.String()
	}
	out := []string{bold.Render(m.fit("  "+line(v.columns), m.width-4))}
	for i := v.top; i < min(len(v.rows), v.top+m.tableHeight()); i++ {
		mark := "  "
		if v.behind != nil {
			if ids := v.behind[i]; m.allMarked(ids) {
				mark = "* "
			} else if m.anyMarked(ids) {
				mark = "- "
			}
		}
		s := m.fit(mark+line(v.rows[i]), m.width-4)
		if i == v.cursor && !m.editing {
			s = reverse.Render(s)
		}
		out = append(out, s)
	}
	return out
}

// widths returns the column widths. The widest columns give way until all fit
// or none is wider than 12; after that the table scrolls sideways.
func (v *view) widths(space int) []int {
	out := make([]int, len(v.columns))
	total := 0
	for i, c := range v.columns {
		out[i] = ansi.StringWidth(text.Cell(c, 0))
		for _, row := range v.rows {
			out[i] = max(out[i], ansi.StringWidth(row[i]))
		}
		total += out[i] + 2
	}
	for total > space {
		widest := 0
		for i := range out {
			if out[i] > out[widest] {
				widest = i
			}
		}
		if out[widest] <= 12 {
			break
		}
		out[widest]--
		total--
	}
	return out
}

func (m *model) previewLines() []string {
	if len(m.views) == 0 || len(m.view().rows) == 0 {
		return nil
	}
	v := m.view()
	ids := v.selected()
	switch {
	case v.behind == nil:
		return []string{faint.Render("Cannot tell which mails are behind this row.")}
	case len(ids) == 0:
		return []string{faint.Render("No mails are behind this row.")}
	case !v.grouped:
		x, ok := m.result.Mails[ids[0]]
		if !ok {
			return []string{faint.Render("Not read yet. Enter opens it.")}
		}
		return []string{bold.Render(text.Cell(x.Subject, 0)),
			"From:   " + text.Cell(x.Sender, 0), "To:     " + text.Cell(x.Recipient, 0),
			"Date:   " + m.engine.FormatDate(x.Date), "Labels: " + text.Cell(strings.Join(x.Labels, ", "), 0),
			fmt.Sprintf("Size:   %d bytes", x.Size)}
	}
	out := []string{bold.Render(text.Plural(len(ids), "mail"))}
	if !m.result.Checked(ids) {
		return append(out, faint.Render("Not read yet. Enter reads and lists them."))
	}
	for i, id := range m.newestFirst(ids) {
		if i == m.previewHeight()-1 {
			break
		}
		x := m.result.Mails[id]
		out = append(out, m.engine.FormatDate(x.Date)+"  "+text.Cell(x.Subject, 0))
	}
	return out
}

func (m *model) askLines() []string {
	n := len(m.ask.IDs)
	out := []string{bold.Render("Move " + text.Plural(n, "mail") + " to Trash?  y = yes, n = no (default)"), ""}
	room := m.readerHeight() - 3
	for i, row := range m.ask.Rows {
		if i == room {
			out = append(out, faint.Render(fmt.Sprintf("and %d more", n-i)))
			break
		}
		c := cells(row)
		out = append(out, m.fit(c[0], 19)+"  "+m.fit(c[1], (m.width-4)/3)+"  "+c[2])
	}
	return out
}

func (m *model) readerLines() []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(m.reader.text, "\r\n", "\n"), "\n") {
		line = text.Clean(strings.ReplaceAll(line, "\t", "    "))
		out = append(out, strings.Split(ansi.Wrap(line, m.width-4, ""), "\n")...)
	}
	return out
}

// bottomLines puts the inbox in the bottom right corner. If the key help leaves
// no room there it goes one line up, and if that is full too it is left out.
func (m *model) bottomLines() []string {
	lines := []string{m.statusLine(), faint.Render(m.help())}
	placed := m.inbox == ""
	for i := len(lines) - 1; i >= 0; i-- {
		room := m.width - ansi.StringWidth(m.inbox) - 1
		if !placed && ansi.StringWidth(lines[i])+2 <= room {
			lines[i] = m.fit(lines[i], room) + faint.Render(m.inbox)
			placed = true
		}
		lines[i] = m.fit(lines[i], m.width)
	}
	return lines
}

func (m *model) statusLine() string {
	switch {
	case m.offer != nil:
		var names []string
		for i, n := range m.offer.names {
			if i == m.offer.chosen {
				n = reverse.Render(n)
			}
			names = append(names, n)
		}
		return accent.Render(" Tab:") + " " + strings.Join(names, "  ")
	case m.busy != "":
		s := " " + strings.ToUpper(m.busy[:1]) + m.busy[1:] + "…"
		if m.cancel != nil {
			s += " Esc cancels."
		}
		return accent.Render(s)
	case m.failed:
		return red.Render(" " + m.status)
	case m.warning != "":
		return " " + m.status + " " + yellow.Render("Warning: "+m.warning)
	}
	return " " + m.status
}

func (m *model) help() string {
	switch {
	case m.busy != "":
		return " Esc cancel | Ctrl+C quit"
	case m.ask != nil:
		return " Y move to Trash | N keep"
	case m.reader != nil:
		return " ↑↓ scroll | Esc close | Ctrl+C quit"
	case m.offer != nil:
		return " F5 run | Tab complete | Esc to table | Ctrl+C quit"
	case m.editing:
		return " F5 run | Tab to table | Ctrl+C quit"
	case len(m.views) > 1:
		return " F5 run | Enter read | Space mark | A all | D trash | Esc back | Tab to SQL | Q quit"
	}
	return " F5 run | Enter open | Space mark | D trash | ←→ columns | Tab to SQL | Q quit"
}
