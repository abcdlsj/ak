package ui

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// poolEditorOverlay is an interactive visual orchestrator for creating or
// editing a multi-tier routing pool, replacing raw comma-separated inputs.
type poolEditorOverlay struct {
	orig         string // empty when creating a new pool
	nameInput    textinput.Model
	editingName  bool
	kindIdx      int
	tiers        []config.Tier
	activeTier   int
	cursor       int
	memberModels map[string]string
	routes       map[string]string
	base         config.Provider
}

var (
	poolStrategies = []string{config.StrategySmart, config.StrategyOrder, config.StrategyRotate, config.StrategyLeastUsed}
	poolReserves   = []string{"", "5%", "10%", "15%", "20%"}
	poolPrefers    = []string{config.PreferSoonestReset, config.PreferMostLeft}
)

func newPoolEditorOverlay(cfg *config.Config, existingName string, defaultKind config.Kind) *poolEditorOverlay {
	ti := textinput.New()
	ti.Prompt = "Name: "
	ti.Placeholder = "e.g. work"
	o := &poolEditorOverlay{
		orig:      existingName,
		nameInput: ti,
	}
	if existingName != "" {
		p := cfg.Providers[existingName]
		o.base = p
		o.nameInput.SetValue(existingName)
		o.kindIdx = kindIndex(p.Kind)
		o.tiers = append([]config.Tier(nil), p.EffectiveTiers()...)
		for i := range o.tiers {
			o.tiers[i].Members = append([]string(nil), o.tiers[i].Members...)
		}
		o.memberModels = p.MemberModels
		o.routes = p.Routes
	} else {
		if defaultKind == "" {
			defaultKind = config.KindClaude
		}
		o.kindIdx = kindIndex(defaultKind)
		o.tiers = []config.Tier{{Strategy: config.StrategySmart, Reserve: "10%", Prefer: config.PreferSoonestReset}}
		o.editingName = true
		o.nameInput.Focus()
	}
	if len(o.tiers) == 0 {
		o.tiers = []config.Tier{{Strategy: config.StrategySmart}}
	}
	return o
}

func kindIndex(k config.Kind) int {
	for i, kk := range config.Kinds {
		if kk == k {
			return i
		}
	}
	return 0
}

func (o *poolEditorOverlay) kind() config.Kind {
	return config.Kinds[clamp(o.kindIdx, 0, len(config.Kinds)-1)]
}

// candidateMembers lists every provider (of the pool's kind, excluding itself)
// and every account whose vendor serves that kind.
func (o *poolEditorOverlay) candidateMembers(cfg *config.Config) []string {
	k := o.kind()
	seen := map[string]bool{}
	var out []string
	// Already-selected members in the active tier come first in their exact order
	// so reordering with J/K is immediately visible.
	curTier := o.tiers[o.activeTier]
	for _, m := range curTier.Members {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for _, n := range cfg.Names() {
		if n == o.orig || seen[n] {
			continue
		}
		p := cfg.Providers[n]
		if p.Kind != k {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, acc := range cfg.AccountNames() {
		if seen[acc] {
			continue
		}
		if _, ok := cfg.OnAccount(acc, k); ok {
			seen[acc] = true
			out = append(out, acc)
		}
	}
	return out
}

func (o *poolEditorOverlay) tierOf(member string) int {
	for i, t := range o.tiers {
		if slices.Contains(t.Members, member) {
			return i
		}
	}
	return -1
}

func (o *poolEditorOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	if o.editingName {
		switch k.String() {
		case "esc":
			if o.orig == "" && strings.TrimSpace(o.nameInput.Value()) == "" {
				return true, a.notify("cancelled", false)
			}
			o.editingName = false
			o.nameInput.Blur()
			return false, nil
		case "enter", "tab", "down":
			o.editingName = false
			o.nameInput.Blur()
			return false, nil
		case "ctrl+s":
			return o.save(a)
		}
		var cmd tea.Cmd
		o.nameInput, cmd = o.nameInput.Update(msg)
		return false, cmd
	}

	cands := o.candidateMembers(a.cfg)
	switch k.String() {
	case "esc":
		return true, a.notify("cancelled", false)
	case "ctrl+s":
		return o.save(a)
	case "n":
		o.editingName = true
		return false, o.nameInput.Focus()
	case "e":
		if o.orig == "" {
			o.kindIdx = (o.kindIdx + 1) % len(config.Kinds)
			for i := range o.tiers {
				o.tiers[i].Members = nil
			}
			o.cursor = 0
		}
	case "up", "k":
		o.cursor = max(o.cursor-1, 0)
	case "down", "j":
		if len(cands) > 0 {
			o.cursor = min(o.cursor+1, len(cands)-1)
		}
	case " ":
		if len(cands) == 0 {
			return false, nil
		}
		o.cursor = clamp(o.cursor, 0, len(cands)-1)
		m := cands[o.cursor]
		cur := &o.tiers[o.activeTier]
		if idx := slices.Index(cur.Members, m); idx >= 0 {
			cur.Members = append(cur.Members[:idx], cur.Members[idx+1:]...)
		} else {
			// Remove from any other tier first so a member isn't duplicated.
			for ti := range o.tiers {
				if idx := slices.Index(o.tiers[ti].Members, m); idx >= 0 {
					o.tiers[ti].Members = append(o.tiers[ti].Members[:idx], o.tiers[ti].Members[idx+1:]...)
				}
			}
			cur.Members = append(cur.Members, m)
		}
	case "K":
		// Move selected member up inside current tier
		if len(cands) > 0 {
			m := cands[clamp(o.cursor, 0, len(cands)-1)]
			cur := &o.tiers[o.activeTier]
			if idx := slices.Index(cur.Members, m); idx > 0 {
				cur.Members[idx-1], cur.Members[idx] = cur.Members[idx], cur.Members[idx-1]
				o.cursor = max(o.cursor-1, 0)
			}
		}
	case "J":
		// Move selected member down inside current tier
		if len(cands) > 0 {
			m := cands[clamp(o.cursor, 0, len(cands)-1)]
			cur := &o.tiers[o.activeTier]
			if idx := slices.Index(cur.Members, m); idx >= 0 && idx+1 < len(cur.Members) {
				cur.Members[idx+1], cur.Members[idx] = cur.Members[idx], cur.Members[idx+1]
				o.cursor = min(o.cursor+1, len(cands)-1)
			}
		}
	case "[":
		if o.activeTier > 0 {
			o.activeTier--
			o.cursor = 0
		}
	case "]":
		if o.activeTier+1 < len(o.tiers) {
			o.activeTier++
			o.cursor = 0
		}
	case "t":
		o.tiers = append(o.tiers, config.Tier{Strategy: config.StrategyOrder})
		o.activeTier = len(o.tiers) - 1
		o.cursor = 0
	case "backspace", "d":
		if len(o.tiers) > 1 {
			o.tiers = append(o.tiers[:o.activeTier], o.tiers[o.activeTier+1:]...)
			o.activeTier = clamp(o.activeTier, 0, len(o.tiers)-1)
			o.cursor = 0
		}
	case "s":
		cur := &o.tiers[o.activeTier]
		cur.Strategy = cycleString(poolStrategies, cur.Strategy)
	case "r":
		cur := &o.tiers[o.activeTier]
		cur.Reserve = cycleString(poolReserves, cur.Reserve)
	case "p":
		cur := &o.tiers[o.activeTier]
		cur.Prefer = cycleString(poolPrefers, cur.Prefer)
	}
	return false, nil
}

func cycleString(opts []string, cur string) string {
	for i, o := range opts {
		if o == cur {
			return opts[(i+1)%len(opts)]
		}
	}
	return opts[0]
}

func (o *poolEditorOverlay) save(a *app) (bool, tea.Cmd) {
	name := strings.TrimSpace(o.nameInput.Value())
	if name == "" {
		o.editingName = true
		return false, tea.Batch(o.nameInput.Focus(), a.notify("enter a pool name first", true))
	}
	var nonEmpty []config.Tier
	for _, t := range o.tiers {
		if len(t.Members) > 0 {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if len(nonEmpty) == 0 {
		return false, a.notify("select at least one member with space", true)
	}

	p := o.base
	p.Kind = o.kind()
	p.BaseURL, p.APIKey, p.APIKeyRef, p.AuthKey, p.Account = "", "", "", "", ""
	p.ConfigDir, p.CodexHome, p.PiDir, p.GeminiDir = "", "", "", ""
	p.MemberModels = o.memberModels
	p.Routes = o.routes
	if len(nonEmpty) == 1 {
		p.Members = nonEmpty[0].Members
		p.Strategy = nonEmpty[0].Strategy
		p.Reserve = nonEmpty[0].Reserve
		p.Prefer = nonEmpty[0].Prefer
		p.Tiers = nil
	} else {
		p.Members = nil
		p.Strategy, p.Reserve, p.Prefer = "", "", ""
		p.Tiers = nonEmpty
	}

	var err error
	if o.orig == "" {
		err = core.Add(a.cfg, name, p)
	} else {
		err = core.Edit(a.cfg, o.orig, name, p)
	}
	if err != nil {
		return false, a.notify(err.Error(), true)
	}
	a.home().focus(a.cfg, name)
	return true, a.sync()
}

func (o *poolEditorOverlay) previewLine() string {
	var parts []string
	for i, t := range o.tiers {
		if len(t.Members) == 0 {
			continue
		}
		strat := t.Strategy
		if strat == "" {
			strat = config.StrategyOrder
		}
		args := strings.Join(t.Members, ", ")
		if t.Reserve != "" {
			args += ", ≥" + t.Reserve
		}
		parts = append(parts, fmt.Sprintf("T%d: %s(%s)", i+1, strat, args))
	}
	if len(parts) == 0 {
		return dimStyle.Render("(no members selected yet)")
	}
	return okStyle.Render(strings.Join(parts, "  →  "))
}

func (o *poolEditorOverlay) view(a *app, width int) string {
	inner := min(max(width-4, 48), 92)
	var b strings.Builder

	heading := "Create routing pool"
	if o.orig != "" {
		heading = "Edit pool · " + o.orig
	}
	b.WriteString(titleStyle.Render(heading) + "\n\n")

	// Name + Engine row
	namePart := o.nameInput.View()
	if !o.editingName {
		val := strings.TrimSpace(o.nameInput.Value())
		if val == "" {
			val = dimStyle.Render("(unset — press n)")
		} else {
			val = tileValueStyle.Render(val)
		}
		namePart = labelStyle.Render("Name: ") + val
	}
	engLabel := labelStyle.Render("Engine: ") + badgeStyle.Render(o.kind().CommandName())
	if o.orig == "" {
		engLabel += dimStyle.Render(" (e to switch)")
	}
	b.WriteString(namePart + "    " + engLabel + "\n\n")

	// Tier tabs
	var tabs []string
	for i, t := range o.tiers {
		lbl := fmt.Sprintf("Tier %d (%d)", i+1, len(t.Members))
		if i == o.activeTier {
			tabs = append(tabs, chipActiveStyle.Render(lbl))
		} else {
			tabs = append(tabs, chipStyle.Render(lbl))
		}
	}
	tabs = append(tabs, dimStyle.Render("[+t new tier]"))
	b.WriteString(strings.Join(tabs, " ") + "\n")

	// Active tier rule controls
	cur := o.tiers[o.activeTier]
	strat := cur.Strategy
	if strat == "" {
		strat = config.StrategyOrder
	}
	res := cur.Reserve
	if res == "" {
		res = "off"
	}
	pref := cur.Prefer
	if pref == "" {
		pref = config.PreferSoonestReset
	}
	ruleLine := fmt.Sprintf("%s %s   %s %s",
		labelStyle.Render("strategy(s):"), badgeStyle.Render(strat),
		labelStyle.Render("reserve(r):"), badgeStyle.Render(res),
	)
	if strat == config.StrategySmart {
		ruleLine += fmt.Sprintf("   %s %s", labelStyle.Render("prefer(p):"), badgeStyle.Render(pref))
	}
	b.WriteString(ruleLine + "\n")
	b.WriteString(ruleStyle.Render(strings.Repeat("─", inner-2)) + "\n")

	// Candidate member checklist
	cands := o.candidateMembers(a.cfg)
	if len(cands) == 0 {
		b.WriteString(dimStyle.Render("No compatible " + o.kind().CommandName() + " providers or accounts yet.\n"))
	} else {
		o.cursor = clamp(o.cursor, 0, len(cands)-1)
		maxShow := 10
		start := 0
		if o.cursor >= maxShow {
			start = o.cursor - maxShow + 1
		}
		for i := start; i < len(cands) && i < start+maxShow; i++ {
			m := cands[i]
			r := row{picked: !o.editingName && i == o.cursor}
			if r.picked {
				r.add(rowStyle, "▌ ")
			} else {
				r.add(rowStyle, "  ")
			}
			inTier := o.tierOf(m)
			switch {
			case inTier == o.activeTier:
				r.add(okStyle, "[✓] ")
			case inTier >= 0:
				r.add(warnStyle, fmt.Sprintf("[T%d]", inTier+1))
				r.add(rowStyle, " ")
			default:
				r.add(dimStyle, "[ ] ")
			}
			r.add(rowStyle, pad(m, 24))
			// Live quota hint if available
			qSt, qTxt := compactQuotaCell(a, m)
			if qTxt != "-" {
				r.add(qSt, "  "+pad(qTxt, 14))
			} else {
				r.add(dimStyle, "  "+pad(runsOn(a.cfg, m), 14))
			}
			b.WriteString(r.render(inner-2) + "\n")
		}
		if len(cands) > start+maxShow {
			b.WriteString(dimStyle.Render(fmt.Sprintf("  … %d more\n", len(cands)-start-maxShow)))
		}
	}

	b.WriteString("\n" + labelStyle.Render("Pipeline: ") + o.previewLine() + "\n\n")
	hints := []string{"space toggle", "J/K reorder", "[/] tier", "t +tier", "s strategy", "r reserve", "n name", "ctrl+s save", "esc cancel"}
	if len(o.tiers) > 1 {
		hints = append(hints[:4], append([]string{"d -tier"}, hints[4:]...)...)
	}
	b.WriteString(dimStyle.Render(truncate(strings.Join(hints, "  ·  "), inner-2)))

	_ = os.Stderr
	return panelStyle.Width(inner).Render(b.String())
}

// compactQuotaCell renders a short quota summary for a provider or account.
func compactQuotaCell(a *app, name string) (lipgloss.Style, string) {
	if p, ok := a.cfg.Providers[name]; ok {
		if p.IsPool() {
			return poolQuotaCell(a, name)
		}
		if c := a.quotas.byKey[keyOf(p, name)]; c != nil {
			return cardCompactQuota(c, a.spinner.View())
		}
	}
	if c := a.quotas.byKey[holderKey(true, name)]; c != nil {
		return cardCompactQuota(c, a.spinner.View())
	}
	return dimStyle, "-"
}

func cardCompactQuota(c *card, spin string) (lipgloss.Style, string) {
	switch {
	case c.reading && !c.read:
		return dimStyle, spin
	case !c.read || c.q.NoSource:
		return dimStyle, "-"
	case c.q.Error != "":
		return errStyle, "✗ err"
	}
	if len(c.q.Windows) > 0 {
		mostUsed := -1.0
		leastLeft := 100.0
		var nextReset string
		for _, w := range c.q.Windows {
			mostUsed = max(mostUsed, w.Used)
			if l := w.Left(); l < leastLeft {
				leastLeft = l
				if w.Resets != nil {
					nextReset = compactReset(*w.Resets)
				}
			}
		}
		barStr := miniBar(leastLeft, 5)
		txt := fmt.Sprintf("%s %3.0f%%", barStr, leastLeft)
		if nextReset != "" {
			txt += " " + nextReset
		}
		return lipgloss.NewStyle().Foreground(usedColor(mostUsed, accentColor)), txt
	}
	if c.q.Balance != nil {
		return rowStyle, money(*c.q.Balance)
	}
	return dimStyle, "-"
}

func miniBar(leftPct float64, width int) string {
	filled := int(leftPct/100.0*float64(width) + 0.5)
	filled = clamp(filled, 0, width)
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func poolQuotaCell(a *app, name string) (lipgloss.Style, string) {
	leaves := a.cfg.Leaves(name)
	if len(leaves) == 0 {
		return dimStyle, "-"
	}
	ready := 0
	bestName := ""
	bestLeft := -1.0
	cooling := map[string]bool{}
	if ps, ok := a.poolStats[name]; ok {
		for _, ms := range ps.Members {
			if ms.Cooling {
				cooling[ms.Name] = true
			}
		}
	}
	for _, leaf := range leaves {
		if cooling[leaf] {
			continue
		}
		lp := a.cfg.Providers[leaf]
		c := a.quotas.byKey[keyOf(lp, leaf)]
		if c != nil && c.read && c.q.Error == "" {
			if spent, _ := c.q.Spent(); spent {
				continue
			}
			ready++
			if len(c.q.Windows) > 0 {
				minL := 100.0
				for _, w := range c.q.Windows {
					minL = min(minL, w.Left())
				}
				if minL > bestLeft {
					bestLeft = minL
					bestName = leaf
				}
			}
		} else {
			ready++
		}
	}
	if bestName != "" {
		return okStyle, fmt.Sprintf("%d/%d · %.0f%%", ready, len(leaves), bestLeft)
	}
	if ready == 0 {
		return errStyle, fmt.Sprintf("0/%d ready", len(leaves))
	}
	return badgeStyle, fmt.Sprintf("%d/%d ready", ready, len(leaves))
}
