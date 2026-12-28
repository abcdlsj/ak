package ui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/charmbracelet/x/ansi"
)

// truncate cuts s to n display cells, measuring wide characters and ANSI
// sequences correctly.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if ansi.StringWidth(s) <= n {
		return s
	}
	return ansi.Truncate(s, n, "…")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func humanize(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// humanizeMoney keeps big totals short; cents only matter on small ones.
func humanizeMoney(v float64) string {
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%.2fM", v/1e6)
	case v >= 1_000:
		return fmt.Sprintf("%.1fK", v/1e3)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

// row assembles a table line from styled segments. Rendering the segments
// inside one outer style would not work: each inner style ends with a reset,
// which also clears the selection fill for the rest of the line. Instead every
// segment carries the fill itself.
type row struct {
	picked bool
	b      strings.Builder
}

func (r *row) add(s lipgloss.Style, text string) {
	if r.picked {
		s = s.Background(pickColor)
	}
	r.b.WriteString(s.Render(text))
}

// render pads the line to width so a selected row is filled edge to edge.
func (r *row) render(width int) string {
	line := truncate(r.b.String(), width)
	if gap := width - lipgloss.Width(line); gap > 0 && r.picked {
		line += pickStyle.Render(strings.Repeat(" ", gap))
	}
	return line
}

// Keep complete key hints. A half-visible shortcut is not actionable.
func hints(w int, items ...string) string {
	var line string
	for _, item := range items {
		key, desc, _ := strings.Cut(item, " ")
		part := secondary.Render(key) + muted.Render(" "+desc)
		if line != "" {
			part = "   " + part
		}
		if lipgloss.Width(line+part) <= w {
			line += part
		}
	}
	return line
}

// windowRows follows the cursor without adding empty rows below a short list.
func windowRows(n, cur, limit int) (int, int) {
	limit = max(limit, 1)
	start := clamp(cur-limit/2, 0, max(n-limit, 0))
	return start, min(start+limit, n)
}

func selectedRow(selected bool) *row {
	r := &row{picked: selected}
	marker := "  "
	if selected {
		marker = "› "
	}
	r.add(focus, marker)
	return r
}

// Reserve one blank line before the selection details and keep at least two table rows.
func contextHeight(remaining int) int {
	return clamp(remaining-3, 0, 2)
}
