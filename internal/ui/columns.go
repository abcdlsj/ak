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
	if v != nil && v.read && v.q.Error == "" && len(v.q.Accounts) > 0 {
		r.add(secondary, right(remoteCount(len(v.q.Accounts)), c.amount+c.period))
		return
	}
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
	width, name, cash int
	periods           []periodColumn
}
type periodColumn struct {
	label         string
	amount, reset int
}

func balanceLayout(w int, cards []*card) balanceColumns {
	b := balanceColumns{width: w, name: 13}
	var labels []string
	timed := map[string]bool{}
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
			b.cash = 13
		}
		rowNames := map[string]bool{}
		for _, win := range v.q.Windows {
			k := windowName(win.Name)
			if k == "" || rowNames[k] {
				collision = true
			}
			rowNames[k] = true
			if _, ok := timed[k]; !ok {
				labels = append(labels, k)
			}
			timed[k] = timed[k] || win.Resets != nil
		}
	}
	b.name = min(b.name, max(8, w/3))
	room := w - b.name - b.cash
	// Prefer percentages to reset times. A wide label such as "overflow"
	// costs cells only in its own column.
	resetWidth := 0
	for _, label := range labels {
		room -= max(4, lipgloss.Width(label)) + 2
		if timed[label] {
			resetWidth += 8
		}
	}
	if room < 0 && room >= -3 && b.name+room >= 12 {
		b.name += room
		room = 0
	}
	if collision || values < 2 || room < 0 {
		b.cash = 0
		return b
	}
	showReset := room >= resetWidth
	if showReset {
		room -= resetWidth
	}
	// Ordered by duration for the common names. Other labels stay in source order.
	order := []string{"1h", "3h", "4h", "5h", "6h", "12h", "day", "24h", "week", "7d", "month", "30d"}
	rank := func(label string) int {
		if i := slices.Index(order, label); i >= 0 {
			return i
		}
		return len(order)
	}
	slices.SortStableFunc(labels, func(a, b string) int { return rank(a) - rank(b) })
	extra := min(7, room/max(1, len(labels)))
	for _, label := range labels {
		col := periodColumn{label: label, amount: max(4, lipgloss.Width(label)) + extra}
		if showReset && timed[label] {
			col.reset = 8
		}
		b.periods = append(b.periods, col)
	}
	// Cash can be the only measurement.
	if len(labels) == 0 && b.cash > 0 {
		b.cash = min(18, w-b.name)
	}
	return b
}

func (b balanceColumns) heading() string {
	name := "Provider"
	if b.name < 10 {
		name = "Name"
	}
	s := left(name, b.name)
	if len(b.periods) == 0 && b.cash == 0 {
		return muted.Render(s + "Quota left")
	}
	for _, col := range b.periods {
		s += right(col.label, col.amount) + right("Reset", col.reset) + "  "
	}
	return muted.Render(s + right("Balance", b.cash))
}

func (b balanceColumns) render(r *row, v *card, spin string) {
	style := rowStyle
	if r.picked {
		style = focus
	}
	r.add(style, left(singleLine(v.title), b.name))
	q := v.q
	if len(b.periods) == 0 && b.cash == 0 {
		r.add(quotaLine(v, spin, b.width-b.name))
		return
	}
	if !v.read || q.Error != "" || q.NoSource || len(q.Windows) == 0 && q.Balance == nil {
		st, s := quotaLine(v, spin, b.width-b.name)
		first := b.cash
		if len(b.periods) > 0 {
			first = b.periods[0].amount
		}
		// Status text spans the values area. A missing reading occupies the
		// first numeric cell and cannot be mistaken for a balance of zero.
		if q.NoSource || s == "—" || s == "no source" {
			st, s = muted, "—"
		}
		r.add(st, right(s, max(first, lipgloss.Width(s))))
		return
	}
	for _, col := range b.periods {
		value, reset := "", ""
		st := muted
		for _, win := range q.Windows {
			if windowName(win.Name) == col.label {
				value = fmt.Sprintf("%.0f%%", win.Left())
				reset = resetCell(win)
				st = allowanceStyle(win.Left())
				break
			}
		}
		r.add(st, right(value, col.amount))
		r.add(muted, right(reset, col.reset)+"  ")
	}
	if b.cash != 0 && q.Balance != nil {
		style := rowStyle
		if *q.Balance <= 0 {
			style = errStyle
		}
		r.add(style, right(strings.TrimSpace(singleLine(q.Currency)+" "+money(*q.Balance)), b.cash))
	}
}
