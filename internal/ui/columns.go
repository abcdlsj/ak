package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/abcdlsj/ak/internal/quota"
	"github.com/charmbracelet/lipgloss"
)

// Align in display cells. A shortened label keeps its right gutter.
func left(s string, n int) string {
	if n <= 0 {
		return ""
	}
	return pad(truncate(s, max(n-2, 1)), n)
}
func right(s string, n int) string {
	s = truncate(s, n)
	return strings.Repeat(" ", max(0, n-lipgloss.Width(s))) + s
}

var (
	muted     = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#687382", Dark: "#909cad"})
	secondary = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#485465", Dark: "#b4bfce"})
	focus     = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#096184", Dark: "#7dd3fc"}).Bold(true)
)

// The launch list reserves the right edge for its limiting window. Column
// widths only depend on the terminal, never on the order requests finish.
type launchColumns struct{ name, engine, model, period, amount, reset int }

func launchLayout(w, nw int) launchColumns {
	w -= 2 // selection marker
	c := launchColumns{amount: 7}
	if w < 28 {
		c.amount = 10
	}
	if w >= 45 {
		c.reset = 11
	}
	if w >= 28 {
		c.period = 10
	}
	if w >= 57 {
		c.engine = 10
	}
	c.name = min(nw, max(11, w/3))
	avail := w - c.amount - c.reset - c.period - c.engine
	if c.engine > 0 && avail-c.name >= 12 {
		c.model = avail - c.name
	} else {
		c.name = max(0, avail)
	}
	return c
}
func (c launchColumns) labels() string {
	return muted.Render("  " + left("Command", c.name) + left("Engine", c.engine) + left("Model", c.model) + left("Period", c.period) + right("Left", c.amount) + right("Reset in", c.reset))
}
func (c launchColumns) numberWidth() int { return c.period + c.amount + c.reset }

func allowanceStyle(left float64) lipgloss.Style {
	switch {
	case left <= 0:
		return errStyle
	case left <= 20:
		return warnStyle
	default:
		return rowStyle
	}
}

func limiting(q quota.Quota) quota.Window {
	worst := q.Windows[0]
	for _, win := range q.Windows[1:] {
		if win.Left() < worst.Left() {
			worst = win
		}
	}
	return worst
}

func (c launchColumns) reading(r *row, v *card, spin string) {
	if v == nil || !v.read || v.q.NoSource || v.q.Error != "" || len(v.q.Windows) == 0 && v.q.Balance == nil {
		style, s := quotaLine(v, spin, c.numberWidth())
		if v == nil || v.q.NoSource || s == "—" {
			s = "—"
			style = muted
		}
		if v != nil && v.p.QuotaIssue != "" {
			s = "Set quota key"
			style = warnStyle
		}
		if v != nil && v.q.Error != "" && !v.q.NoSource {
			r.add(style, right(s, c.numberWidth()))
		} else {
			r.add(style, right(s, c.amount+c.period))
		}
		return
	}
	q := v.q
	if len(q.Windows) == 0 || q.Balance != nil && *q.Balance <= 0 {
		value := strings.TrimSpace(singleLine(q.Currency) + " " + money(*q.Balance))
		style := rowStyle
		if *q.Balance <= 0 {
			style = errStyle
		}
		r.add(style, right(value, c.period+c.amount))
		return
	}
	win := limiting(q)
	r.add(muted, left(windowName(win.Name), c.period))
	r.add(allowanceStyle(win.Left()), right(fmt.Sprintf("%.0f%%", win.Left()), c.amount))
	r.add(secondary, right(resetCell(win), c.reset))
}

func resetCell(win quota.Window) string {
	return strings.ReplaceAll(shortReset(win.Resets), " ", "")
}

// The built-ins use both nouns and adjectives for the same duration.
func windowName(s string) string {
	switch singleLine(s) {
	case "daily":
		return "day"
	case "weekly":
		return "week"
	case "monthly":
		return "month"
	}
	return singleLine(s)
}

// Balance columns belong to windows, never to a position in a provider’s
// response. If labels collide, keep the full per-row breakdown instead.
type balanceColumns struct {
	timed             bool
	width, name, slot int
	labels            []string
	cash              bool
}

func balanceLayout(w int, cards []*card) balanceColumns {
	b := balanceColumns{width: w, name: 13}
	seen := map[string]bool{}
	collision := false
	values := 0
	for _, v := range cards {
		b.name = max(b.name, lipgloss.Width(v.title)+3)
		if !v.read {
			continue
		}
		if v.q.Balance != nil || len(v.q.Windows) > 0 {
			values++
		}
		if v.q.Balance != nil {
			b.cash = true
		}
		rowNames := map[string]bool{}
		for _, win := range v.q.Windows {
			k := windowName(win.Name)
			if k == "" || rowNames[k] {
				collision = true
			}
			rowNames[k] = true
			if win.Resets != nil {
				b.timed = true
			}
			if !seen[k] {
				seen[k] = true
				b.labels = append(b.labels, k)
			}
		}
	}
	b.name = min(b.name, max(8, w/3))
	room := w - b.name
	if b.cash {
		room -= 13
	}
	// Ordered by duration for the common names. Other labels stay in source order.
	order := []string{"1h", "3h", "4h", "5h", "6h", "12h", "day", "24h", "week", "7d", "month", "30d"}
	rank := func(label string) int {
		if i := slices.Index(order, label); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(b.labels, func(a, b string) int { return rank(a) - rank(b) })
	b.slot = min(20, room/max(1, len(b.labels)))
	b.timed = b.timed && b.slot >= 15
	for _, label := range b.labels {
		if lipgloss.Width(label) > b.slot-2 {
			collision = true
		}
		if lipgloss.Width(label) > b.slot-10 {
			b.timed = false
		}
	}
	// A lone reading needs no cross-row alignment. Keep its labels by the values.
	if collision || b.slot < 8 || values < 2 {
		b.slot = 0
	}
	return b
}
func (b balanceColumns) heading() string {
	s := left("Connection", b.name)
	if b.slot == 0 {
		return muted.Render(s + "Quota left")
	}
	for _, label := range b.labels {
		if b.timed {
			s += right(label, b.slot-10) + right("Reset", 8) + "  "
		} else {
			s += right(label, b.slot-2) + "  "
		}
	}
	if b.cash {
		s += right("Balance", 13)
	}
	return muted.Render(s)
}
func (b balanceColumns) render(r *row, v *card, spin string) {
	style := rowStyle
	if r.picked {
		style = focus
	}
	r.add(style, left(singleLine(v.title), b.name))
	q := v.q
	if b.slot == 0 || !v.read || q.Error != "" || q.NoSource || len(q.Windows) == 0 && q.Balance == nil {
		st, s := quotaLine(v, spin, b.width-b.name)
		if s == "—" {
			st = muted
		}
		if b.slot > 0 && s == "—" {
			n := b.slot - 2
			if b.timed {
				n -= 8
			}
			if len(b.labels) == 0 {
				n = 13
			}
			s = right(s, n)
		}
		r.add(st, s)
		return
	}
	for _, label := range b.labels {
		amount, reset := "", ""
		st := muted
		for _, win := range q.Windows {
			if windowName(win.Name) == label {
				amount = fmt.Sprintf("%.0f%%", win.Left())
				reset = resetCell(win)
				st = allowanceStyle(win.Left())
				break
			}
		}
		if b.timed {
			r.add(st, right(amount, b.slot-10))
			r.add(muted, right(reset, 8)+"  ")
		} else {
			r.add(st, right(amount, b.slot-2)+"  ")
		}
	}
	if b.cash {
		if q.Balance != nil {
			style := rowStyle
			if *q.Balance <= 0 {
				style = errStyle
			}
			r.add(style, right(strings.TrimSpace(singleLine(q.Currency)+" "+money(*q.Balance)), 13))
		} else {
			r.add(muted, right("", 13))
		}
	}
}
