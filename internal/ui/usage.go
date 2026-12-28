package ui

import (
	"fmt"
	"strings"

	"github.com/abcdlsj/ak/internal/usage"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// usageRange is a selectable time window.
type usageRange struct {
	label string
	days  int // 0 means all history
}

var usageRanges = []usageRange{{"7 days", 7}, {"30 days", 30}, {"90 days", 90}, {"all", 0}}

// usagePage shows usage for a window, optionally narrowed to one provider.
type usagePage struct {
	rng      int
	cursor   int    // row in the provider table
	provider string // drill-down filter; empty means every provider

	// The drill-down timeline, kept until its inputs change: the page is
	// redrawn on every spinner tick.
	tlKey timelineKey
	tl    []usage.Point
}

type timelineKey struct {
	filter usage.Filter
	rows   *usage.Row
	n      int
}

func (p *usagePage) timeline(rows []usage.Row) []usage.Point {
	k := timelineKey{filter: p.filter(), n: len(rows)}
	if len(rows) > 0 {
		k.rows = &rows[0]
	}
	if k != p.tlKey {
		p.tlKey, p.tl = k, usage.Timeline(rows, k.filter)
	}
	return p.tl
}

func newUsagePage() *usagePage { return &usagePage{rng: len(usageRanges) - 1} }

func (p *usagePage) title() string { return "Usage" }

func (p *usagePage) capturing() bool { return false }

func (p *usagePage) consumesEsc() bool { return p.provider != "" }

func (p *usagePage) help(*app) []string {
	h := []string{"←/→ range", "r rescan"}
	if p.provider != "" {
		return append(h, "esc all providers")
	}
	return append(h, "↑/↓ provider", "enter focus")
}

func (p *usagePage) filter() usage.Filter {
	return usage.Filter{Since: usage.SinceDays(usageRanges[p.rng].days), Provider: p.provider}
}

func (p *usagePage) update(a *app, msg tea.Msg) tea.Cmd {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	switch key.String() {
	case "]", "right", "l":
		p.rng = (p.rng + 1) % len(usageRanges)
	case "[", "left", "h":
		p.rng = (p.rng + len(usageRanges) - 1) % len(usageRanges)
	case "r":
		return a.loadUsage()
	case "up", "k":
		p.cursor = max(p.cursor-1, 0)
	case "down", "j":
		p.cursor++
	case "enter":
		if p.provider == "" {
			rows := usage.Summarize(a.usage.rows, a.cfg, p.filter()).ByProvider
			if p.cursor >= 0 && p.cursor < len(rows) {
				p.provider = rows[p.cursor].Name
				p.cursor = 0
			}
		}
	case "esc", "backspace":
		p.provider = ""
	}
	return nil
}

func (p *usagePage) charts(a *app, width, height int) string {
	switch {
	case a.usage.err != nil:
		return errStyle.Render(fmt.Sprintf("Failed to read usage: %v", a.usage.err))
	case !a.usage.loaded:
		return a.spinner.View() + dimStyle.Render(" Scanning session logs…  (the first scan reads the whole history)")
	}

	sum := usage.Summarize(a.usage.rows, a.cfg, p.filter())
	var agyRows []usage.AgyActivity
	for _, r := range a.usage.agy[usageRanges[p.rng].days] {
		if r.Conversations > 0 && (p.provider == "" || r.Provider == p.provider) {
			agyRows = append(agyRows, r)
		}
	}
	var b strings.Builder
	b.WriteString(p.rangeBar())
	b.WriteString("\n\n")
	if sum.TotalTokens == 0 && len(agyRows) == 0 {
		b.WriteString(dimStyle.Render("No usage recorded in this window."))
		return b.String()
	}

	if sum.TotalTokens > 0 {
		b.WriteString(statTiles(sum))
		b.WriteString("\n\n")
		heat := section("Daily tokens", width) + "\n" + renderHeatmap(buildHeatmap(sum.ByDate), width) + "\n"
		if p.provider != "" {
			// Room left after the heatmap and a few model rows, minus the
			// chart's heading and axis.
			chartH := clamp(height-lipgloss.Height(b.String())-lipgloss.Height(heat)-8, 3, 8)
			if c := timelineChart(p.timeline(a.usage.rows), p.filter().Since, width, chartH); c != "" {
				b.WriteString(c)
				b.WriteString("\n\n")
			}
		}
		b.WriteString(heat)

		used := lipgloss.Height(b.String())
		agyNeed := 0
		if len(agyRows) > 0 {
			agyNeed = len(agyRows) + 3
		}
		limit := clamp(height-used-agyNeed-3, 3, 12)

		// Side by side when there is room; stacked, each table gets the full width
		// and half the rows, so the models stay on a normal-height terminal.
		side := width >= 96
		tableW := width
		if side {
			tableW = width/2 - 2
		} else {
			limit = max(limit/2, 3)
		}
		right := modelTable(sum.ByModel, tableW, limit)
		if p.provider != "" {
			b.WriteString(modelTable(sum.ByModel, width, limit*2))
		} else {
			p.cursor = clamp(p.cursor, 0, max(len(sum.ByProvider)-1, 0))
			left := providerTable(sum.ByProvider, tableW, limit, p.cursor)
			if side {
				b.WriteString(lipgloss.JoinHorizontal(lipgloss.Top, lipgloss.NewStyle().Width(width/2).Render(left), right))
			} else {
				b.WriteString(left + right)
			}
		}
	}
	if len(agyRows) > 0 {
		if sum.TotalTokens > 0 {
			b.WriteString("\n")
		}
		b.WriteString(agyTable(agyRows, width))
	}
	return b.String()
}

// rangeBar shows the window choices and the drill-down, if any.
func (p *usagePage) rangeBar() string {
	parts := make([]string, len(usageRanges))
	for i, r := range usageRanges {
		if i == p.rng {
			parts[i] = chipActiveStyle.Render(r.label)
		} else {
			parts[i] = chipStyle.Render(r.label)
		}
	}
	bar := strings.Join(parts, " ")
	if p.provider != "" {
		bar += "   " + labelStyle.Render("provider ") + badgeStyle.Render(p.provider)
	}
	return bar
}

// statTiles is the headline row: the numbers someone opens this page for.
func statTiles(s usage.Summary) string {
	tiles := []string{tile("TOKENS", humanize(s.TotalTokens))}
	if s.TotalCost > 0 {
		tiles = append(tiles, tile("EST. COST", "$"+humanizeMoney(s.TotalCost)))
	}
	tiles = append(tiles,
		tile("REQUESTS", humanize(int64(s.Requests))),
		tile("ACTIVE DAYS", fmt.Sprintf("%d", len(s.ByDate))))

	// Join with a gap: flush borders read as one wide box instead of
	// separate numbers.
	spaced := make([]string, 0, len(tiles)*2-1)
	for i, t := range tiles {
		if i > 0 {
			spaced = append(spaced, "  ")
		}
		spaced = append(spaced, t)
	}
	row := lipgloss.JoinHorizontal(lipgloss.Top, spaced...)
	if s.UnpricedTokens > 0 {
		row += "\n" + dimStyle.Render(fmt.Sprintf("%s tokens have no pricing data and are left out of the cost.",
			humanize(s.UnpricedTokens)))
	}
	return row
}

func providerTable(rows []usage.ProviderRow, width, limit, cursor int) string {
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(section("By provider", width))
	b.WriteString("\n")

	nameW := 14
	barW := max(width-nameW-24, 4)
	start := 0
	if cursor >= limit {
		start = cursor - limit + 1
	}
	for i := start; i < len(rows) && i < start+limit; i++ {
		r := rows[i]
		ln := row{picked: i == cursor}
		if ln.picked {
			ln.add(rowStyle, "▌ ")
		} else {
			ln.add(rowStyle, "  ")
		}
		ln.add(rowStyle, pad(truncate(r.Name, nameW), nameW)+right(humanize(r.Tokens), 9)+" ")
		if r.Cost > 0 {
			ln.add(rowStyle, fmt.Sprintf("%9s", "$"+humanizeMoney(r.Cost)))
		} else {
			ln.add(dimStyle, fmt.Sprintf("%9s", "-"))
		}
		ln.add(rowStyle, "  ")
		ln.add(barStyle, bar(r.Tokens, rows[0].Tokens, barW))
		b.WriteString(ln.render(width))
		b.WriteString("\n")
	}
	if more := len(rows) - start - limit; more > 0 {
		b.WriteString(dimStyle.Render(fmt.Sprintf("  … %d more", more)) + "\n")
	}
	return b.String()
}

func modelTable(rows []usage.ModelRow, width, limit int) string {
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(section("By model", width))
	b.WriteString("\n")

	nameW := max(width-22, 12)
	for i, r := range rows {
		if i >= limit {
			b.WriteString(dimStyle.Render(fmt.Sprintf("  … %d more", len(rows)-limit)) + "\n")
			break
		}
		b.WriteString("  " + pad(truncate(r.Model, nameW), nameW) + right(humanize(r.Tokens), 9) + " " + costCell(r.Cost) + "\n")
	}
	return b.String()
}

func costCell(c float64) string {
	if c <= 0 {
		return dimStyle.Render(fmt.Sprintf("%9s", "-"))
	}
	return fmt.Sprintf("%9s", "$"+humanizeMoney(c))
}

func agyTable(rows []usage.AgyActivity, width int) string {
	if len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(section("Antigravity · conversations & steps (unpriced)", width))
	b.WriteString("\n")
	nameW := 16
	for _, r := range rows {
		nameW = max(nameW, lipgloss.Width(r.Provider))
	}
	nameW = min(nameW, max(width-36, 12))
	for _, r := range rows {
		last := "-"
		if !r.Last.IsZero() {
			last = r.Last.Local().Format("01-02 15:04")
		}
		b.WriteString(fmt.Sprintf("  %s %6d conv  %8s steps  %s\n", pad(truncate(r.Provider, nameW), nameW), r.Conversations, humanize(r.Steps), dimStyle.Render(last)))
	}
	return b.String()
}

// The command picker reads history only on demand. Charts live in ak board.
func (p *usagePage) shown(a *app) tea.Cmd {
	if a.usage.loaded {
		return nil
	}
	return a.loadUsage()
}
func (p *usagePage) view(a *app, w, h int) string {
	if a.usage.err != nil {
		return errStyle.Render(a.usage.err.Error())
	}
	if !a.usage.loaded {
		return a.spinner.View() + "  Reading session logs…"
	}
	sum := usage.Summarize(a.usage.rows, a.cfg, p.filter())
	title := "Command"
	if p.provider != "" {
		title = "Model  /  " + p.provider
	}
	width := min(w-2, 78)
	moneyW := 0
	if width >= 34 && sum.TotalCost > 0 {
		moneyW = 14
	}
	shareW := 0
	if width-moneyW >= 45 {
		shareW = 12
	}
	nw := max(7, width-moneyW-shareW-11)
	if w < 56 {
		title += "  ·  " + usageRanges[p.rng].label
	}
	head := "  " + muted.Render(left(title, nw)+right("Tokens", 11)+right("Share", shareW)+right("Est. cost", moneyW))

	var rows []string
	add := func(name string, tokens int64, cost float64) {
		amount := right(humanize(tokens), 11)
		if shareW > 0 && sum.TotalTokens > 0 {
			amount += right(fmt.Sprintf("%.1f%%", 100*float64(tokens)/float64(sum.TotalTokens)), shareW)
		}
		if moneyW > 0 {
			value := "—"
			if cost > 0 {
				value = "$" + humanizeMoney(cost)
			}
			amount += right(value, moneyW)
		}
		rows = append(rows, left(singleLine(name), nw)+amount)
	}
	if p.provider == "" {
		for _, r := range sum.ByProvider {
			add(r.Name, r.Tokens, r.Cost)
		}
	} else {
		for _, r := range sum.ByModel {
			add(r.Model, r.Tokens, r.Cost)
		}
	}
	// Native activity has no token or price data. Keep its units in a
	// separate section, with its own header even after scrolling.
	tokenRows := len(rows)
	convW, stepsW := 14, 15
	if width < 42 {
		convW, stepsW = 10, 11
	}
	activityName := max(7, width-convW-stepsW)
	for _, r := range a.usage.agy[usageRanges[p.rng].days] {
		if r.Conversations > 0 && (p.provider == "" || p.provider == r.Provider) {
			rows = append(rows, left(singleLine(r.Provider), activityName)+right(fmt.Sprintf("%d conv", r.Conversations), convW)+right(humanize(r.Steps)+" steps", stepsW))
		}
	}
	if len(rows) == 0 {
		return "  " + muted.Render("No activity in this range")
	}
	p.cursor = clamp(p.cursor, 0, len(rows)-1)
	summary := ""
	if h >= 6 && sum.TotalTokens > 0 {
		summary = fmt.Sprintf("  %s tokens   %d requests", humanize(sum.TotalTokens), sum.Requests)
		if sum.TotalCost > 0 {
			summary += "   $" + humanizeMoney(sum.TotalCost) + " estimated"
		}
		h -= 2
	}
	count := max(1, h-1)
	first, end := windowRows(len(rows), p.cursor, count)
	if first < tokenRows && end > tokenRows {
		first, end = windowRows(len(rows), p.cursor, count-1)
	}
	var lines []string
	for i := first; i < end; i++ {
		if h >= 2 && i == first && i < tokenRows {
			lines = append(lines, head)
		}
		if h >= 2 && i == max(first, tokenRows) {
			title := "Antigravity"
			conversationTitle := "Conversations"
			if convW < 14 {
				conversationTitle = "Chats"
			}
			if activityName < 13 {
				title = "agy"
			}
			lines = append(lines, "  "+muted.Render(left(title, activityName)+right(conversationTitle, convW)+right("Steps", stepsW)))
		}
		r := selectedRow(i == p.cursor)
		style := rowStyle
		if r.picked {
			style = focus
		}
		r.add(style, rows[i])
		lines = append(lines, r.render(w))
	}
	if summary != "" {
		lines = append(lines, "", secondary.Render(summary))
	}
	return strings.Join(lines, "\n")
}
