package tui

import (
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/zlidime/mailsql/internal/engine"
)

// completion offers the column names that start with the word just typed.
type completion struct {
	names  []string
	chosen int
	length int // of the word
}

// complete looks at the word before the cursor. It returns nil if there is
// nothing to offer.
func (m *model) complete() *completion {
	lines := strings.Split(m.editor.Value(), "\n")
	row := m.editor.Line()
	if row >= len(lines) {
		return nil
	}
	line := []rune(lines[row])
	end := min(m.editor.Column(), len(line))
	start := end
	for start > 0 && inWord(line[start-1]) {
		start--
	}
	if start == end || end < len(line) && inWord(line[end]) ||
		inText(strings.Join(lines[:row], "\n")+"\n"+string(line[:start])) {
		return nil
	}
	word := strings.ToLower(string(line[start:end]))
	names := slices.DeleteFunc(engine.Columns(), func(c string) bool { return c == word || !strings.HasPrefix(c, word) })
	if len(names) == 0 {
		return nil
	}
	return &completion{names: names, length: end - start}
}

// offerKey handles a key while the list is open. It reports false for keys that
// the list does not use; those close it.
func (m *model) offerKey(c *completion, k string) bool {
	switch k {
	case "up":
		c.chosen = (c.chosen + len(c.names) - 1) % len(c.names)
		m.offer = c
	case "down":
		c.chosen = (c.chosen + 1) % len(c.names)
		m.offer = c
	case "enter", "tab":
		for range c.length {
			m.editor, _ = m.editor.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		m.editor.InsertString(c.names[c.chosen])
	case "esc":
	default:
		return false
	}
	return true
}

// drawOffer puts the list over the screen, below the word at the cursor.
func (m *model) drawOffer(screen []string, cursor *tea.Cursor) {
	width := 0
	for _, n := range m.offer.names {
		width = max(width, len(n))
	}
	rule := strings.Repeat("─", width+2)
	list := []string{accent.Render("╭" + rule + "╮")}
	for i, n := range m.offer.names {
		n = " " + m.fit(n, width) + " "
		if i == m.offer.chosen {
			n = reverse.Render(n)
		}
		list = append(list, accent.Render("│")+n+accent.Render("│"))
	}
	list = append(list, accent.Render("╰"+rule+"╯"))
	width += 4
	x := max(0, min(cursor.X-m.offer.length-2, m.width-width)) // names line up with the word
	for i, l := range list {
		if y := cursor.Y + 1 + i; y < len(screen) {
			right := ansi.TruncateLeft(screen[y], x+width, "")
			gap := max(0, m.width-x-width-ansi.StringWidth(right)) // half of a wide character
			screen[y] = m.fit(ansi.Truncate(screen[y], x, ""), x) + l + strings.Repeat(" ", gap) + right
		}
	}
}

func inWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// inText reports whether SQL ends inside quotes or a comment.
func inText(sql string) bool {
	for sql != "" {
		end := ""
		switch {
		case sql[0] == '\'', sql[0] == '"', sql[0] == '`':
			end, sql = sql[:1], sql[1:]
		case strings.HasPrefix(sql, "--"):
			end = "\n"
		case strings.HasPrefix(sql, "/*"):
			end, sql = "*/", sql[2:]
		default:
			sql = sql[1:]
			continue
		}
		i := strings.Index(sql, end)
		if i < 0 {
			return true
		}
		sql = sql[i+len(end):] // a doubled quote just opens the text again
	}
	return false
}
