package ui

import (
	"cmp"
	"fmt"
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

// providersPage is the home page: an engine-filtered launcher with live quota
// visibility, direct Enter launch, a routing-decision inspector beside it, and
// a focused 6-key footer plus the `x` action menu.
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

func (p *providersPage) help() []string {
	if p.filtering {
		return []string{"enter keep filter", "esc clear"}
	}
	return []string{"enter launch", "v variant", "b bind", "e edit", "n new", "/ filter", "x actions"}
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
		hay := strings.ToLower(strings.Join([]string{n, pr.Display, pr.Model, pr.Account, pr.BaseURL, string(pr.Kind)}, " "))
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
	case "e":
		if a.cfg.Providers[name].IsPool() {
			return a.open(newPoolEditorOverlay(a.cfg, name, a.cfg.Providers[name].Kind))
		}
		return a.open(newFormOverlay(EditDraft(a.cfg, name)))
	case "d":
		return a.open(newConfirmOverlay(
			fmt.Sprintf("Delete provider %s and its command %s%s?", name, a.cfg.Settings.Prefix, name),
			func(a *app) tea.Cmd {
				if err := core.Remove(a.cfg, name); err != nil {
					return a.notify(err.Error(), true)
				}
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

func (p *providersPage) engineBar() string {
	labels := []string{"All"}
	for _, k := range config.Kinds {
		labels = append(labels, k.CommandName())
	}
	var chips []string
	for i, l := range labels {
		if i == p.engineIdx {
			chips = append(chips, chipActiveStyle.Render(l))
		} else {
			chips = append(chips, chipStyle.Render(l))
		}
	}
	return strings.Join(chips, " ") + "  " + dimStyle.Render("←/→ filter")
}

func (p *providersPage) view(a *app, width, height int) string {
	if len(a.cfg.Providers) == 0 {
		return dimStyle.Render("No providers yet. Press n to add one, or run `ak import --from cc-switch`.")
	}
	top := p.engineBar() + "\n"
	if p.filtering || p.filter.Value() != "" {
		top += p.filter.View() + "\n"
	}
	top += "\n"
	names := p.visible(a.cfg)
	if len(names) == 0 {
		return top + dimStyle.Render("No provider matches the filter.")
	}
	name, _ := p.selected(a.cfg)
	// The detail beside the list when there is room; below a narrow list,
	// only what would make the launch fail.
	if width >= 100 {
		listW := width - min(max(width*2/5, 46), 60) - 2
		availH := height - lipgloss.Height(top)
		list := p.list(a, names, listW, availH)
		detail := detailPanel(a, name, width-listW-2, availH)
		return top + lipgloss.JoinHorizontal(lipgloss.Top,
			lipgloss.NewStyle().Width(listW).Render(list), "  ", detail)
	}
	list := p.list(a, names, width, height-lipgloss.Height(top)-2)
	if pr := problemLine(a, name); pr != "" {
		list = strings.TrimRight(list, "\n") + "\n\n" + truncate(pr, width)
	}
	return top + list
}

func (p *providersPage) list(a *app, names []string, width, height int) string {
	cfg := a.cfg
	nameW, kindW, quotaW := len("PROVIDER"), len("ENGINE"), 14
	for _, n := range names {
		displayN := n + rowBadges(a, n)
		nameW = max(nameW, lipgloss.Width(displayN))
		kindW = max(kindW, len(cfg.Providers[n].Kind.CommandName()))
	}
	nameW = min(nameW, max(width/2, 18))
	modelW := max(width-nameW-kindW-quotaW-12, 8)

	var b strings.Builder
	head := fmt.Sprintf("    %-*s  %-*s  %-*s  %s", nameW, "PROVIDER", kindW, "ENGINE", quotaW, "QUOTA", "MODEL")
	b.WriteString(headStyle.Render(head) + "\n")

	rows := max(height-1, 3)
	start := 0
	if p.cursor >= rows {
		start = p.cursor - rows + 1
	}
	for i := start; i < len(names) && i < start+rows; i++ {
		n := names[i]
		pr := cfg.Providers[n]
		r := row{picked: i == p.cursor}
		if r.picked {
			r.add(rowStyle, "▌ ")
		} else {
			r.add(rowStyle, "  ")
		}
		st, mark := statusMark(a, n)
		r.add(st, mark)
		nameLabel := truncate(n+rowBadges(a, n), nameW)
		r.add(rowStyle, " "+pad(nameLabel, nameW)+"  ")
		r.add(dimStyle, pad(pr.Kind.CommandName(), kindW)+"  ")
		qSt, qTxt := compactQuotaCell(a, n)
		r.add(qSt, pad(truncate(qTxt, quotaW), quotaW)+"  ")
		model := truncate(modelCell(a, n), modelW)
		if model == "" {
			r.add(dimStyle, "-")
		} else {
			r.add(rowStyle, model)
		}
		b.WriteString(r.render(width) + "\n")
	}
	if len(names) > start+rows {
		b.WriteString(dimStyle.Render(fmt.Sprintf("  … %d more", len(names)-start-rows)))
	}
	return b.String()
}

func rowBadges(a *app, name string) string {
	p := a.cfg.Providers[name]
	var tags []string
	if p.IsPool() {
		tags = append(tags, "pool")
	}
	if a.bound[p.Kind] == name {
		tags = append(tags, "bound")
	} else if a.cfg.Settings.EngineDefault(p.Kind) == name {
		tags = append(tags, "global")
	}
	if len(tags) == 0 {
		return ""
	}
	return " [" + strings.Join(tags, "·") + "]"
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

// saysMore reports whether the models a provider answers with say something
// its own model field does not.
func saysMore(models []string, model string) bool {
	return len(models) > 1 || (len(models) == 1 && models[0] != model)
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

// rowNumber is the launch digit for row i, blank past nine or for the header.
func rowNumber(i int) string {
	if i < 0 || i >= 9 {
		return "   "
	}
	return fmt.Sprintf("%d  ", i+1)
}

// statusMark is a one-cell health indicator; unknown until checks finish.
func statusMark(a *app, name string) (lipgloss.Style, string) {
	st, ok := a.statuses[name]
	switch {
	case !ok:
		return dimStyle, "·"
	case st.OK():
		return okStyle, "●"
	case st.NoEngine || st.NoKey || st.NeedsLogin:
		return errStyle, "●"
	default:
		return warnStyle, "●"
	}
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

// detailPanel shows one provider at a glance: what it runs on and how it
// signs in, its models, what is left of its plan when that has been read,
// and its recent usage. A field with nothing to say is left out.
func detailPanel(a *app, name string, width, maxHeight int) string {
	cfg := a.cfg
	p := cfg.Providers[name]
	inner := max(width-4, 10)

	var b strings.Builder
	title := titleStyle.Render(name)
	if cfg.Settings.Default == name {
		title += badgeStyle.Render("  ★ default")
	}
	b.WriteString(title + "\n")
	sub := string(p.Kind) + " · " + cfg.Settings.Prefix + name
	if p.Display != "" && p.Display != name {
		sub = p.Display + " · " + sub
	}
	b.WriteString(dimStyle.Render(truncate(sub, inner)) + "\n\n")

	// Each block is its fields; an empty block takes no room, and the
	// blocks are a blank line apart.
	var blocks []string
	var cur strings.Builder
	field := func(label, value string) {
		if value != "" {
			cur.WriteString(labelStyle.Render(pad(label, detailLabelW)) + truncate(value, inner-detailLabelW) + "\n")
		}
	}
	block := func(text string) {
		if text != "" {
			blocks = append(blocks, strings.TrimRight(text, "\n"))
		}
	}
	flush := func() { block(cur.String()); cur.Reset() }

	if p.IsPool() {
		field("mode", poolModeLabel(cfg, name))
		field("mapping", mappingSummary(p))
	} else {
		if p.Account != "" {
			field("account", accountSummary(cfg, p.Account))
		}
		if !p.UsesEngineLogin() && p.PiProvider == "" {
			field("endpoint", p.BaseURL)
		}
		if home := p.HomeDir(); home != "" {
			field("directory", shortHome(home))
		}
	}
	field("sign-in", authSummary(cfg, p))
	if here := boundEngines(a, name); len(here) > 0 {
		field("here", strings.Join(here, ", "))
	}
	flush()

	field("model", p.Model)
	if models := core.ModelNames(cfg, name, a.routes.Models); saysMore(models, p.Model) {
		field("serves", strings.Join(models, ", "))
	}
	switch p.Kind {
	case config.KindClaude:
		if p.Opus != p.Model || p.Sonnet != p.Model || p.Haiku != p.Model {
			field("tiers", tiersSummary(p))
		}
	case config.KindCodex:
		if !p.UsesEngineLogin() {
			field("wire api", p.WireAPI)
		}
		field("effort", p.Reasoning)
	case config.KindPi:
		if p.PiProvider == "" && !p.IsPool() && !p.UsesEngineLogin() {
			field("pi api", cmp.Or(p.PiAPI, "anthropic-messages"))
		}
	}
	if p.ContextWindow > 0 || p.MaxTokens > 0 {
		var parts []string
		if p.ContextWindow > 0 {
			parts = append(parts, fmt.Sprintf("ctx %d", p.ContextWindow))
		}
		if p.MaxTokens > 0 {
			parts = append(parts, fmt.Sprintf("max %d", p.MaxTokens))
		}
		field("limits", strings.Join(parts, " · "))
	}
	field("launch", launchSummary(cfg, name))
	if chk := checkLine(a, name); chk != "" {
		field("check", chk)
	}
	flush()

	block(planSummary(a, name, inner))
	block(usageSummary(a, name))
	if p.IsPool() {
		block(poolDecisionTree(a, name, inner))
		block(poolFlow(a, name, inner))
	}
	if st, ok := a.statuses[name]; ok && !st.OK() {
		for _, pr := range st.Problems() {
			cur.WriteString(errStyle.Render("✗ "+pr) + "\n")
		}
		flush()
	}
	b.WriteString(strings.Join(blocks, "\n\n"))
	content := strings.TrimRight(b.String(), "\n")
	if maxHeight > 4 {
		lines := strings.Split(content, "\n")
		if len(lines) > maxHeight-2 {
			lines = lines[:maxHeight-2]
			content = strings.Join(lines, "\n")
		}
	}
	return panelStyle.Width(width - 2).Render(content)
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

// detailLabelW is the width of the detail panel's labels.
const detailLabelW = 10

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

// tiersSummary lists the claude model tiers.
func tiersSummary(p config.Provider) string {
	return fmt.Sprintf("opus %s · sonnet %s · haiku %s", dash(p.Opus), dash(p.Sonnet), dash(p.Haiku))
}

// launchSummary is what a bare launch picks: the default variant, or that
// it asks among the variants.
func launchSummary(cfg *config.Config, name string) string {
	if v := cfg.Providers[name].DefaultVariant; v != "" {
		return "always " + v
	}
	if vs := variantNames(cfg, name); len(vs) > 0 {
		return "asks: " + strings.Join(vs, " ")
	}
	return ""
}

// planSummary is what is left of the provider's account or own plan, once
// the Accounts page has read it this run.
func planSummary(a *app, name string, width int) string {
	q, ok := a.quotaOf(name)
	if !ok || q.Error != "" || q.NoSource {
		return ""
	}
	return planBars(q, width)
}

// accountSummary names an account and its vendor.
func accountSummary(cfg *config.Config, name string) string {
	acc, ok := cfg.Accounts[name]
	if !ok {
		return errStyle.Render(name + " (missing)")
	}
	s := name
	if v, ok := vendor.Lookup(acc.Vendor); ok {
		s += " · " + v.Name
	}
	if acc.User != "" {
		s += " · " + acc.User
	}
	return s
}

func keySummary(p config.Provider) string {
	switch {
	case p.APIKeyRef != "":
		return "ref " + p.APIKeyRef
	case p.APIKey != "":
		return "set (" + maskKey(p.APIKey) + ")"
	default:
		return errStyle.Render("missing")
	}
}

func maskKey(k string) string {
	if len(k) <= 8 {
		return strings.Repeat("*", len(k))
	}
	return k[:4] + "…" + k[len(k)-4:]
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
