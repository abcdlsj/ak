package ui

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/abcdlsj/ak/internal/bind"
	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/abcdlsj/ak/internal/probe"
	"github.com/abcdlsj/ak/internal/provider"
	"github.com/abcdlsj/ak/internal/usage"
	"github.com/abcdlsj/ak/internal/vendor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// providersPage lists runnable commands. The cursor owns a single compact summary.
type providersPage struct {
	cursor    int
	engineIdx int // 0 = All, 1..len(config.Kinds) = specific engine
	filter    textinput.Model
	filtering bool
}

func newProvidersPage() *providersPage {
	ti := textinput.New()
	ti.Prompt = "/ "
	ti.Placeholder = "filter by name, model, account or endpoint"
	return &providersPage{filter: ti}
}

func (p *providersPage) title() string { return "Launch" }

func (p *providersPage) capturing() bool { return p.filtering }

func (p *providersPage) consumesEsc() bool { return p.filter.Value() != "" || p.engineIdx != 0 }

func (p *providersPage) help(a *app) []string {
	if p.filtering {
		return []string{"enter keep filter", "esc clear"}
	}
	name, ok := p.selected(a.cfg)
	if !ok {
		return []string{"/ find", "n new"}
	}
	pr := a.cfg.Providers[name]
	action := "i details"
	switch {
	case pr.IsPool():
		action = "i routing"
	case pr.UsesEngineLogin():
		action = "l sign in"
	case pr.Account != "":
		action = "o provider"
	}
	return []string{"enter run", "e edit", pad(action, 10), "/ find", "n new", "x more"}
}

func (p *providersPage) activeEngine() config.Kind {
	if p.engineIdx <= 0 || p.engineIdx > len(config.Kinds) {
		return ""
	}
	return config.Kinds[p.engineIdx-1]
}

// focus puts the cursor on the named provider.
func (p *providersPage) focus(cfg *config.Config, name string) {
	for i, n := range p.visible(cfg) {
		if n == name {
			p.cursor = i
		}
	}
}

// visible returns the provider names matching the engine pill and text filter,
// ordered naturally: pools first, then direct providers (alphabetical inside).
func (p *providersPage) visible(cfg *config.Config) []string {
	q := strings.ToLower(strings.TrimSpace(p.filter.Value()))
	eng := p.activeEngine()
	var pools, direct []string
	for _, n := range cfg.Names() {
		pr := cfg.Providers[n]
		if eng != "" && pr.Kind != eng {
			continue
		}
		hay := strings.ToLower(strings.Join([]string{n, pr.Display, pr.Model, pr.Account, safeAddress(pr.BaseURL), string(pr.Kind)}, " "))
		if q == "" || strings.Contains(hay, q) {
			if pr.IsPool() {
				pools = append(pools, n)
			} else {
				direct = append(direct, n)
			}
		}
	}
	return append(pools, direct...)
}

func (p *providersPage) selected(cfg *config.Config) (string, bool) {
	names := p.visible(cfg)
	if len(names) == 0 {
		return "", false
	}
	p.cursor = clamp(p.cursor, 0, len(names)-1)
	return names[p.cursor], true
}

func (p *providersPage) update(a *app, msg tea.Msg) tea.Cmd {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	if p.filtering {
		switch key.String() {
		case "esc":
			p.filter.SetValue("")
			fallthrough
		case "enter":
			p.filtering = false
			p.filter.Blur()
			return nil
		}
		var cmd tea.Cmd
		p.filter, cmd = p.filter.Update(msg)
		p.cursor = 0
		return cmd
	}

	name, has := p.selected(a.cfg)
	switch key.String() {
	case "up", "k":
		p.cursor = max(p.cursor-1, 0)
	case "down", "j":
		p.cursor++
		p.selected(a.cfg)
	case "left", "h":
		n := len(config.Kinds) + 1
		p.engineIdx = (p.engineIdx + n - 1) % n
		p.cursor = 0
	case "right":
		n := len(config.Kinds) + 1
		p.engineIdx = (p.engineIdx + 1) % n
		p.cursor = 0
	case "home", "g":
		p.cursor = 0
	case "end", "G":
		p.cursor = len(p.visible(a.cfg)) - 1
	case "/":
		p.filtering = true
		return p.filter.Focus()
	case "esc":
		if p.filter.Value() != "" {
			p.filter.SetValue("")
		} else if p.engineIdx != 0 {
			p.engineIdx = 0
		}
	}
	switch key.String() {
	case "a", "n":
		return a.open(newCreateIntentOverlay(p.activeEngine()))
	case "p":
		return a.open(newPoolEditorOverlay(a.cfg, "", p.activeEngine()))
	case "s":
		return a.sync()
	case "r":
		cmds := []tea.Cmd{a.loadStatuses(), a.loadUsage(), a.quotas.read(a.cfg), a.notify("refreshing…", false)}
		return tea.Batch(cmds...)
	}
	if !has {
		return nil
	}

	switch key.String() {
	case "i":
		return a.open(&infoOverlay{name: name})
	case "x":
		return a.open(newActionMenuOverlay(a, name))
	case "b":
		return p.toggleBind(a, name)
	case "v":
		variants := variantNames(a.cfg, name)
		if len(variants) == 0 {
			return a.launch(Selection{Provider: name})
		}
		return a.open(newPickOverlay(name, variants))
	case "c":
		return a.checkProvider(name)
	case "l":
		pr := a.cfg.Providers[name]
		switch {
		case pr.Account != "":
			v, _ := vendor.Lookup(a.cfg.Accounts[pr.Account].Vendor)
			return a.open(newLoginOverlay(v, pr.Account, nil))
		case pr.UsesEngineLogin():
			return a.launch(Selection{Provider: name, SignIn: true})
		default:
			return a.notify("edit the provider (e) to change its API key", false)
		}
	case "o":
		if acc := a.cfg.Providers[name].Account; acc != "" {
			return a.open(newConnectionForm(acc))
		}
		fallthrough
	case "e":
		return a.editCommand(name)
	case "d":
		return a.open(newConfirmOverlay(
			fmt.Sprintf("Delete provider %s and its command %s%s?", name, a.cfg.Settings.Prefix, name),
			func(a *app) tea.Cmd {
				if err := core.Remove(a.cfg, name); err != nil {
					return a.notify(err.Error(), true)
				}
				a.quotas.reset(a.cfg)
				return a.sync()
			}))
	case "*":
		target := name
		if a.cfg.Settings.Default == name {
			target = ""
		}
		if err := core.SetDefault(a.cfg, target); err != nil {
			return a.notify(err.Error(), true)
		}
		if target == "" {
			return a.notify("default cleared", false)
		}
		return a.notify("default provider: "+target, false)
	}
	return p.launcherKeys(a, key.String())
}

func (p *providersPage) toggleBind(a *app, name string) tea.Cmd {
	if a.wd == "" {
		return a.notify("cannot determine working directory", true)
	}
	store, err := bind.Default()
	if err != nil {
		return a.notify(err.Error(), true)
	}
	pr := a.cfg.Providers[name]
	if cur := a.bound[pr.Kind]; cur == name {
		if _, _, err := store.Unset(a.wd, string(pr.Kind)); err != nil {
			return a.notify(err.Error(), true)
		}
		delete(a.bound, pr.Kind)
		return a.notify("unbound "+pr.Kind.CommandName()+" here", false)
	}
	if _, err := store.Set(a.wd, string(pr.Kind), name); err != nil {
		return a.notify(err.Error(), true)
	}
	a.bound[pr.Kind] = name
	return a.notify(pr.Kind.CommandName()+" here → "+name, false)
}

// launcherKeys handles Enter: launches directly with the provider's default
// configuration (use `v` when you want to pick a specific variant).
func (p *providersPage) launcherKeys(a *app, key string) tea.Cmd {
	names := p.visible(a.cfg)
	if key == "enter" && len(names) > 0 {
		name, _ := p.selected(a.cfg)
		return launchProviderDirect(a, name)
	}
	return nil
}

// launchProviderDirect launches name immediately without an extra modal.
func launchProviderDirect(a *app, name string) tea.Cmd {
	return a.launch(Selection{Provider: name, Variant: a.cfg.Providers[name].DefaultVariant})
}

// variantNames lists the variants the launcher offers for a provider.
func variantNames(cfg *config.Config, name string) []string {
	p := cfg.Providers[name]
	eng := provider.EngineFor(p.Kind)
	if eng == nil {
		return nil
	}
	l, err := eng.Launch(name, p, provider.Secret{}, provider.Context{})
	if err != nil {
		return nil
	}
	var out []string
	for _, v := range l.Variants {
		if !v.Quiet {
			out = append(out, v.Name)
		}
	}
	return out
}

func (p *providersPage) view(a *app, w, h int) string {
	if len(a.cfg.Names()) == 0 {
		return dimStyle.Render("n  New command    2  Providers")
	}
	names := p.visible(a.cfg)
	name, _ := p.selected(a.cfg)
	nw := 12
	for _, n := range names {
		nw = max(nw, lipgloss.Width(n)+3)
	}
	cols := launchLayout(w, nw)
	head := cols.labels()
	if p.filtering || p.filter.Value() != "" {
		p.filter.Width = max(1, w-5)
		head = "  " + p.filter.View()
	}
	if len(names) == 0 {
		return head + "\n  " + muted.Render("No matches · esc clears filter")
	}
	var lines []string
	if h > 2 || p.filtering {
		lines = append(lines, head)
	}
	context := launchContext(a, name, cols, w-2, h-len(lines))
	first, end := windowRows(len(names), p.cursor, h-len(lines)-len(context))
	for i := first; i < end; i++ {
		n := names[i]
		pr := a.cfg.Providers[n]
		r := selectedRow(i == p.cursor)
		style := rowStyle
		if r.picked {
			style = focus
		}
		if st, ok := a.statuses[n]; ok && (st.NoEngine || st.NoKey || st.NeedsLogin) {
			style = warnStyle
		}
		r.add(style, left(n, cols.name))
		engine := pr.Kind.CommandName()
		if pr.IsPool() {
			engine = "pool"
		}
		r.add(muted, left(engine, cols.engine))
		model := modelCell(a, n)
		if lipgloss.Width(model)+2 > cols.model && cols.model > 0 {
			if prefix, suffix, ok := strings.Cut(model, "/"); ok && strings.HasPrefix(suffix, prefix+"-") {
				model = suffix
			}
		}
		r.add(secondary, left(dash(model), cols.model))
		if pr.IsPool() {
			st, s := poolQuotaCell(a, n)
			r.add(st, right(s, cols.numberWidth()))
		} else {
			cols.reading(r, a.quotas.byKey[keyOf(pr, n)], a.spinner.View())
		}
		lines = append(lines, r.render(w))
	}
	return strings.Join(append(lines, context...), "\n")
}

func launchContext(a *app, name string, cols launchColumns, width, remaining int) []string {
	height := contextHeight(remaining)
	if height == 0 {
		return nil
	}
	summary, note, _ := strings.Cut(detailPanel(a, name, width, height), "\n")
	label := secondary.Render(name) + muted.Render("  ·  ")
	if lipgloss.Width(label+summary) <= width {
		summary = label + summary
	}
	if note == "" && cols.model == 0 && height > 1 {
		engine := a.cfg.Providers[name].Kind.CommandName()
		note = muted.Render(engine+"   ") + secondary.Render(modelCell(a, name))
	}
	lines := []string{"", "  " + summary}
	if note != "" {
		lines = append(lines, "  "+note)
	}
	return lines
}

// modelCell is what a provider answers with, in a list's width: the name a
// client asks when that is the model, else the model behind it and how many
// others would answer.
func modelCell(a *app, name string) string {
	p := a.cfg.Providers[name]
	models := core.ModelNames(a.cfg, name, a.routes.Models)
	if len(models) == 0 {
		return ""
	}
	rest := ""
	if len(models) > 1 {
		rest = fmt.Sprintf(" +%d", len(models)-1)
	}
	if p.Model == "" || p.Model == models[0] {
		return models[0] + rest
	}
	return p.Model + " → " + models[0] + rest
}

// runsOn names what a provider talks to, short: its account, a pool's
// strategy, the provider pi knows, or its endpoint's host.
func runsOn(cfg *config.Config, name string) string {
	p := cfg.Providers[name]
	switch {
	case p.Account != "":
		return p.Account
	case p.IsPool():
		return "pool · " + p.StrategyOrDefault()
	case p.Kind == config.KindAntigravity:
		auth := provider.ReadNativeAuth(p)
		switch {
		case auth.Account != "":
			return "agy · " + auth.Account
		case auth.State == "missing":
			return "agy · not signed in"
		default:
			return "agy"
		}
	case p.Kind == config.KindPi && p.PiProvider != "" && p.PiDir == "":
		return "pi · " + p.PiProvider
	case p.UsesEngineLogin():
		auth := provider.ReadNativeAuth(p)
		switch {
		case auth.Account != "":
			return string(p.Kind) + " · " + auth.Account
		case auth.State == "missing":
			return string(p.Kind) + " · not signed in"
		default:
			return string(p.Kind) + " · native"
		}
	case p.PiProvider != "":
		return "pi · " + p.PiProvider
	}
	return hostOf(p.BaseURL)
}

// problemLine names what would make the provider's command fail, if anything.
func problemLine(a *app, name string) string {
	st, ok := a.statuses[name]
	if !ok || st.OK() {
		return ""
	}
	return errStyle.Render("✗ " + a.cfg.Settings.Prefix + name + ": " + strings.Join(st.Problems(), "; "))
}

// mappingSummary lists a pool's per-member model overrides, sorted by member.
func mappingSummary(p config.Provider) string {
	names := make([]string, 0, len(p.MemberModels))
	for m := range p.MemberModels {
		names = append(names, m)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, m := range names {
		parts = append(parts, m+"="+p.MemberModels[m])
	}
	return strings.Join(parts, ", ")
}

// The two context lines never push the selected command off the screen.
func detailPanel(a *app, name string, width, maxHeight int) string {
	p := a.cfg.Providers[name]
	var summary, second string
	switch {
	case p.IsPool():
		summary = muted.Render(poolModeLabel(a.cfg, name) + "  " + strings.Join(p.AllMembers(), " → "))
	case p.UsesEngineLogin():
		summary = muted.Render(authSummary(a.cfg, p))
		if home := p.HomeDir(); home != "" {
			summary += muted.Render("   " + shortHome(home))
		}
	default:
		label := "Endpoint"
		if p.Account != "" {
			label = p.Account
		}
		key := keySummary(p)
		room := width - lipgloss.Width(label) - lipgloss.Width(key) - 6
		addr := safeAddress(p.BaseURL)
		if lipgloss.Width(addr) > room {
			addr = strings.TrimPrefix(strings.TrimPrefix(addr, "https://"), "http://")
		}
		summary = secondary.Render(label) + muted.Render("   "+truncate(addr, room)+"   "+key)
		if c := a.quotas.byKey[keyOf(p, name)]; c != nil && c.read && c.q.Error != "" && !c.q.NoSource {
			second = quotaTarget(c.p)
		}
	}
	notes := boundEngines(a, name)
	for i := range notes {
		notes[i] = muted.Render(notes[i])
	}
	if check := checkLine(a, name); check != "" {
		notes = append(notes, check)
	}
	if issue := problemLine(a, name); issue != "" {
		notes = append(notes, issue)
	}
	if len(notes) > 0 {
		second = strings.Join(notes, "  ")
	}
	if second == "" {
		return truncate(summary, width)
	}
	if lipgloss.Width(summary+second)+3 <= width {
		return summary + "   " + second
	}
	if maxHeight < 2 {
		return truncate(second, width)
	}
	return truncate(summary, width) + "\n" + truncate(second, width)
}

func boundEngines(a *app, name string) []string {
	var out []string
	for _, k := range config.Kinds {
		if target := a.bound[k]; target != "" {
			if tn, tv, _ := strings.Cut(target, ":"); tn == name {
				s := k.CommandName() + " bound here"
				if tv != "" {
					s += " (:" + tv + ")"
				}
				out = append(out, s)
				continue
			}
		}
		if def := a.cfg.Settings.EngineDefault(k); def != "" {
			if dn, dv, _ := strings.Cut(def, ":"); dn == name {
				s := k.CommandName() + " default"
				if dv != "" {
					s += " (:" + dv + ")"
				}
				out = append(out, s)
			}
		}
	}
	return out
}

func checkLine(a *app, name string) string {
	cs, ok := a.checks[name]
	if !ok {
		return ""
	}
	if cs.checking {
		return a.spinner.View() + " checking…"
	}
	if !cs.has {
		return ""
	}
	r := cs.res
	switch r.Status {
	case probe.StatusOK:
		return okStyle.Render(fmt.Sprintf("ok (%dms)", r.LatencyMS))
	case probe.StatusSlow:
		return warnStyle.Render(fmt.Sprintf("slow (%dms)", r.LatencyMS))
	case probe.StatusSkip:
		return dimStyle.Render(r.Detail)
	default:
		msg := string(r.Status)
		if r.Detail != "" {
			msg += ": " + out.Reason(r.Detail)
		}
		return errStyle.Render(msg)
	}
}

// authSummary says how a provider signs in. Only a provider that needs a
// key and has none says it is missing.
func authSummary(cfg *config.Config, p config.Provider) string {
	switch {
	case p.IsPool():
		return "each member's own"
	case p.Kind == config.KindAntigravity:
		auth := provider.ReadNativeAuth(p)
		switch {
		case auth.State == "missing":
			return errStyle.Render("not signed in")
		case auth.State == "expired":
			return warnStyle.Render("expired")
		case auth.State == "expiring":
			return warnStyle.Render("expiring")
		case auth.Account != "":
			return "agy · " + auth.Account
		default:
			return "agy sign-in"
		}
	case p.Kind == config.KindPi && p.PiProvider != "" && p.PiDir == "":
		return "pi's own sign-in"
	case p.UsesEngineLogin():
		auth := provider.ReadNativeAuth(p)
		if auth.Account != "" {
			return string(p.Kind) + " · " + auth.Account
		}
		if auth.SignedIn {
			return string(p.Kind) + "'s own sign-in"
		}
		if auth.State == "missing" {
			return dimStyle.Render("sign in on first launch")
		}
		return string(p.Kind) + "'s own sign-in"
	case p.PiProvider != "":
		return "pi's own sign-in"
	case p.Account != "":
		if !cfg.Accounts[p.Account].HasKey() {
			return errStyle.Render("the account has no key")
		}
		return "the account's key"
	}
	return keySummary(p)
}

func shortHome(path string) string {
	expanded := config.ExpandHome(path)
	if home, err := os.UserHomeDir(); err == nil && (expanded == home || strings.HasPrefix(expanded, home+string(filepath.Separator))) {
		return "~" + strings.TrimPrefix(expanded, home)
	}
	return path
}

func keySummary(p config.Provider) string {
	switch {
	case p.APIKeyRef != "":
		return refLabel(p.APIKeyRef)
	case p.APIKey != "":
		return "Key " + maskKey(p.APIKey)
	default:
		return errStyle.Render("missing")
	}
}

func maskKey(k string) string {
	r := []rune(k)
	if len(r) <= 10 {
		return "••••"
	}
	return "••••" + string(r[len(r)-4:])
}

// usageSummary is the provider's last 30 days, once the logs are scanned.
func usageSummary(a *app, name string) string {
	switch {
	case a.usage.err != nil:
		return ""
	case !a.usage.loaded:
		return dimStyle.Render("usage: scanning…") + "\n"
	}
	if a.cfg.Providers[name].Kind == config.KindAntigravity {
		for _, act := range a.usage.agy[30] {
			if act.Provider == name && act.Conversations > 0 {
				return labelStyle.Render("30 days  ") + fmt.Sprintf("%d conversations · %s steps", act.Conversations, humanize(act.Steps)) + "\n"
			}
		}
		return dimStyle.Render("no conversations in the last 30 days") + "\n"
	}
	s := usage.Summarize(a.usage.rows, a.cfg, usage.Filter{Since: usage.SinceDays(30), Provider: name})
	if s.TotalTokens == 0 {
		return dimStyle.Render("no usage in the last 30 days") + "\n"
	}
	line := fmt.Sprintf("%s tokens · %d requests", humanize(s.TotalTokens), s.Requests)
	if s.TotalCost > 0 {
		line += " · $" + humanizeMoney(s.TotalCost)
	}
	return labelStyle.Render("30 days  ") + line + "\n"
}

// open shows an overlay, running its initial command.
func (a *app) open(o overlay) tea.Cmd {
	a.overlay = o
	if i, ok := o.(interface{ init(*app) tea.Cmd }); ok {
		return i.init(a)
	}
	return nil
}

func clamp(v, lo, hi int) int {
	return max(lo, min(v, hi))
}

func poolModeLabel(cfg *config.Config, name string) string {
	if cfg.IsLaunchTimePool(name) {
		return "launch-time pick"
	}
	return "gateway relay"
}

func compactReset(t time.Time) string {
	d := time.Until(t)
	if d <= 0 {
		return ""
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", max(int(d.Minutes()), 1))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// poolDecisionTree renders each tier, its rule, each member's live quota and
// cooldown state, and highlights which member will run next.
func poolDecisionTree(a *app, name string, width int) string {
	p := a.cfg.Providers[name]
	tiers := p.EffectiveTiers()
	if len(tiers) == 0 {
		return ""
	}
	cooling := map[string]time.Duration{}
	if ps, ok := a.poolStats[name]; ok {
		for _, ms := range ps.Members {
			if ms.Cooling && ms.CoolingUntil != nil {
				if d := time.Until(*ms.CoolingUntil); d > 0 {
					cooling[ms.Name] = d
				}
			}
		}
	}

	var b strings.Builder
	pickedNext := false
	for ti, t := range tiers {
		rule := t.Strategy
		if t.Reserve != "" {
			rule += " · ≥" + t.Reserve
		}
		if t.Prefer != "" && t.Strategy == config.StrategySmart {
			rule += " · " + t.Prefer
		}
		b.WriteString(headStyle.Render(fmt.Sprintf("Tier %d", ti+1)) + "  " + dimStyle.Render(rule) + "\n")
		reserve, _ := config.ParseReserve(t.Reserve)
		for _, m := range t.Members {
			state := "ready"
			var note string
			if cd, ok := cooling[m]; ok {
				state = "cooling"
				note = fmt.Sprintf("cool %dm", max(int(cd.Minutes()), 1))
			} else if mp, ok := a.cfg.Providers[m]; ok {
				if c := a.quotas.byKey[keyOf(mp, m)]; c != nil && c.read && c.q.Error == "" {
					if spent, _ := c.q.Spent(); spent {
						state = "spent"
						note = "spent"
					} else if reserve > 0 && len(c.q.Windows) > 0 {
						minL := 100.0
						for _, w := range c.q.Windows {
							minL = min(minL, w.Left())
						}
						if minL < reserve {
							state = "reserved"
							note = fmt.Sprintf("skip <%.0f%%", reserve)
						}
					}
				}
			}
			var prefix string
			switch {
			case state == "ready" && !pickedNext:
				pickedNext = true
				prefix = okStyle.Render("▶ ")
			case state == "ready":
				prefix = dimStyle.Render("· ")
			case state == "reserved":
				prefix = warnStyle.Render("⊘ ")
			default:
				prefix = errStyle.Render("✗ ")
			}
			qSt, qTxt := compactQuotaCell(a, m)
			right := qSt.Render(qTxt)
			if note != "" {
				right = warnStyle.Render(note)
			}
			line := prefix + pad(truncate(m, max(width-18, 10)), max(width-18, 10)) + " " + right
			b.WriteString(truncate(line, width) + "\n")
		}
	}
	if len(p.Routes) > 0 {
		b.WriteString(headStyle.Render("Routes") + "\n")
		keys := make([]string, 0, len(p.Routes))
		for k := range p.Routes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(dimStyle.Render("  "+k+" → ") + p.Routes[k] + "\n")
		}
	}
	return b.String()
}

func safeAddress(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "—"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

func refLabel(ref string) string {
	scheme, _, _ := strings.Cut(ref, ":")
	if scheme == "env" {
		return ref
	}
	return scheme + " reference"
}

type infoOverlay struct {
	name   string
	scroll int
}

func (o *infoOverlay) update(_ *app, msg tea.Msg) (bool, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "down", "j":
			o.scroll++
		case "up", "k":
			o.scroll = max(0, o.scroll-1)
		case "esc", "i", "enter", "q", "ctrl+c":
			return true, nil
		}
	}
	return false, nil
}
func (o *infoOverlay) view(a *app, w int) string {
	n := o.name
	p := a.cfg.Providers[n]
	lines := []string{p.Kind.CommandName() + "  " + modelCell(a, n), detailPanel(a, n, w, 2)}
	if p.IsPool() {
		lines = append(lines, mappingSummary(p), poolDecisionTree(a, n, w), poolFlow(a, n, w))
	} else {
		if p.Account != "" {
			lines = append(lines, "Shared by  "+strings.Join(a.cfg.UsersOf(p.Account), ", "))
		}
		if c := a.quotas.byKey[keyOf(p, n)]; c != nil {
			lines = append(lines, quotaTarget(c.p))
			if c.q.Error != "" {
				lines = append(lines, quotaError(c))
			} else if len(c.q.Accounts) > 0 {
				lines = append(lines, balanceTable(c.readings(), w))
			} else {
				lines = append(lines, planBars(c.q, w))
			}
		}
	}
	if p.Display != "" {
		lines = append(lines, "Display  "+p.Display)
	}
	if p.DefaultVariant != "" {
		lines = append(lines, "Variant  "+p.DefaultVariant)
	}
	if p.HomeDir() != "" {
		lines = append(lines, "Directory  "+shortHome(p.HomeDir()))
	}
	if a.usage.loaded {
		lines = append(lines, usageSummary(a, n))
	}
	return scrollText(a, "ak "+n, strings.Join(lines, "\n"), &o.scroll)
}

func (a *app) editCommand(name string) tea.Cmd {
	if p := a.cfg.Providers[name]; p.IsPool() {
		return a.open(newPoolEditorOverlay(a.cfg, name, p.Kind))
	}
	return a.open(newFormOverlay(EditDraft(a.cfg, name)))
}
