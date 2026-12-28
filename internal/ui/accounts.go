package ui

import (
	"fmt"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/vendor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// A provider is selectable even when it has no quota source. In particular,
// an expanded remote reading must never shift the local edit target.
type accountsPage struct {
	cursor int
	// offset scrolls a remote provider that is taller than the viewport.
	offset, overflow int
	filter           textinput.Model
	filtering        bool
}

func newAccountsPage() *accountsPage {
	f := textinput.New()
	f.Prompt = "/ "
	f.Placeholder = "Provider or command"
	return &accountsPage{filter: f}
}
func (p *accountsPage) title() string     { return "Providers" }
func (p *accountsPage) capturing() bool   { return p.filtering }
func (p *accountsPage) consumesEsc() bool { return p.filter.Value() != "" }
func (p *accountsPage) help(*app) []string {
	if p.filtering {
		return []string{"enter keep", "esc clear"}
	}
	return []string{"enter edit", "/ find", "r refresh", "a sign in", "n new"}
}
func (p *accountsPage) shown(a *app) tea.Cmd {
	if !a.quotas.started {
		return a.quotas.read(a.cfg)
	}
	a.quotas.reset(a.cfg)
	return nil
}
func (p *accountsPage) visible(a *app) []*card {
	var result []*card
	add := func(name string, isAccount bool, pr config.Provider) {
		key := holderKey(isAccount, name)
		c := a.quotas.byKey[key]
		if c == nil {
			c = &card{key: key, title: name, p: pr}
		}
		q := strings.ToLower(strings.TrimSpace(p.filter.Value()))
		if q != "" && !strings.Contains(strings.ToLower(name+" "+c.sub+" "+usedBy(a.cfg, c)+" "+safeAddress(pr.BaseURL)), q) {
			// Matching a remote account keeps the parent as the edit target.
			for _, child := range c.readings() {
				if strings.Contains(strings.ToLower(child.title), q) {
					result = append(result, c)
					break
				}
			}
			return
		}
		result = append(result, c)
	}
	for _, n := range a.cfg.AccountNames() {
		pr, _ := a.cfg.QuotaProvider(n)
		add(n, true, pr)
	}
	for _, n := range a.cfg.Names() {
		pr := a.cfg.Providers[n]
		if pr.Account == "" && !pr.IsPool() {
			add(n, false, pr)
		}
	}
	return result
}
func (p *accountsPage) selected(a *app) (*card, bool) {
	list := p.visible(a)
	if len(list) == 0 {
		return nil, false
	}
	p.cursor = clamp(p.cursor, 0, len(list)-1)
	return list[p.cursor], true
}

func (p *accountsPage) update(a *app, msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	if p.filtering {
		switch k.String() {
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
	switch k.String() {
	case "/":
		p.offset, p.overflow = 0, 0
		p.filtering = true
		return p.filter.Focus()
	case "esc":
		p.offset, p.overflow = 0, 0
		p.filter.SetValue("")
		p.cursor = 0
		return nil
	case "up", "k":
		if p.offset > 0 {
			p.offset--
			return nil
		}
		p.overflow = 0
		p.cursor = max(p.cursor-1, 0)
		return nil
	case "down", "j":
		if p.offset < p.overflow {
			p.offset++
			return nil
		}
		if p.cursor+1 >= len(p.visible(a)) {
			return nil
		}
		p.offset, p.overflow = 0, 0
		p.cursor++
		p.selected(a)
		return nil
	case "home", "g":
		p.offset, p.overflow = 0, 0
		p.cursor = 0
		return nil
	case "end", "G":
		p.offset, p.overflow = 0, 0
		p.cursor = max(len(p.visible(a))-1, 0)
		return nil
	case "a":
		return a.open(newLoginOverlay(vendor.Vendor{}, "", nil))

	case "p":
		return a.open(newPoolEditorOverlay(a.cfg, "", config.KindClaude))
	case "r":
		return a.quotas.read(a.cfg)
	}
	c, ok := p.selected(a)
	if k.String() == "n" && (!ok || !strings.HasPrefix(c.key, "account:")) {
		return a.open(newCreateIntentOverlay(""))
	}
	if !ok {
		return nil
	}
	name := c.title
	isAccount := strings.HasPrefix(c.key, "account:")
	if !isAccount {
		if k.String() == "l" && c.p.UsesEngineLogin() {
			return a.launch(Selection{Provider: name, SignIn: true})
		}
		// An independent command owns its endpoint.
		if k.String() == "enter" || k.String() == "e" {
			return a.open(newFormOverlay(EditDraft(a.cfg, name)))
		}
		return nil
	}
	v, _ := vendor.Lookup(a.cfg.Accounts[name].Vendor)
	switch k.String() {
	case "enter", "e":
		return a.open(newConnectionForm(name))
	case "l":
		return a.open(newLoginOverlay(v, name, nil))
	case "m":
		return a.open(newAccountModelOverlay(name, a.cfg.Accounts[name].Model))
	case "n":
		kinds := v.Kinds()
		if len(kinds) == 0 {
			return a.notify(v.Name+" serves no engines", true)
		}
		d := NewDraft("")
		d.Kind = kinds[0]
		if len(kinds) == 1 {
			d.UseAccount(a.cfg, name)
			return a.open(&formOverlay{draft: d, picking: false})
		}
		d.choice = choiceAccount + name
		return a.open(newFormOverlay(d))
	case "d":
		return a.open(newConfirmOverlay("Remove provider "+name+" and its key?", func(a *app) tea.Cmd {
			if err := core.RemoveAccount(a.cfg, name); err != nil {
				return a.notify(err.Error(), true)
			}
			a.quotas.reset(a.cfg)
			return a.notify("removed provider "+name, false)
		}))
	}
	return nil
}

func (p *accountsPage) view(a *app, w, h int) string {
	owners := p.visible(a)
	// Cursor positions count local providers. Only the viewport and columns
	// count physical rows, so a late quota reply cannot move an edit target.
	p.cursor = clamp(p.cursor, 0, max(0, len(owners)-1))
	var cards []*card
	start, stop := 0, 0
	for i, c := range owners {
		if i == p.cursor {
			start = len(cards)
		}
		cards = append(cards, c.readings()...)
		if i == p.cursor {
			stop = len(cards)
		}
	}
	layout := balanceLayout(w-2, cards)
	header := "  " + layout.heading()

	if p.filtering || p.filter.Value() != "" {
		p.filter.Width = max(1, w-5)
		header = "  " + p.filter.View()
	}
	if len(cards) == 0 {
		p.offset, p.overflow = 0, 0
		return header + "\n" + dimStyle.Render("No providers · a sign in · n new")
	}
	c := owners[p.cursor]
	var lines []string
	if h > 2 || p.filtering {
		lines = append(lines, header)
		if h >= 4 && (p.filtering || p.filter.Value() != "") {
			lines = append(lines, "  "+layout.heading())
		}
	}
	detail := contextHeight(h - len(lines))
	limit := max(1, h-len(lines))
	var info, target string
	if detail > 0 {
		info, target = providerContext(a, c)
		limit -= 2 // separator and selection
		if detail > 1 && lipgloss.Width(info+target)+4 > w {
			limit--
		}
	}
	p.overflow = max(0, stop-start-limit)
	p.offset = clamp(p.offset, 0, p.overflow)
	first := clamp(start+p.offset-max(0, limit-(stop-start))/2, 0, max(0, len(cards)-limit))
	end := min(len(cards), first+limit)
	for i := first; i < end; i++ {
		picked := i >= start && i < stop
		r := &row{picked: picked}
		if picked && i == max(first, start) {
			r.add(focus, "› ")
		} else {
			r.add(rowStyle, "  ")
		}
		layout.render(r, cards[i], a.spinner.View())
		lines = append(lines, r.render(w))
	}
	if detail > 0 {
		if p.overflow > 0 {
			info = fmt.Sprintf("  %d–%d/%d", p.offset+1, p.offset+limit, stop-start) + info
		}
		if lipgloss.Width(info+target)+4 <= w {
			info = spread(info, muted.Render(target), w)
			target = ""
		}
		lines = append(lines, "", info)
		if target != "" && len(lines) < h {
			lines = append(lines, "  "+muted.Render(target))
		}
	}
	return strings.Join(lines, "\n")
}

func providerContext(a *app, c *card) (string, string) {
	pr := c.p
	if strings.HasPrefix(c.key, "account:") {
		pr, _ = a.cfg.AccountProvider(c.title)
	}
	label := keySummary(pr)
	if pr.UsesEngineLogin() {
		label = authSummary(a.cfg, pr)
	}

	used := usedBy(a.cfg, c)
	info := "  " + secondary.Render(used) + "   " + muted.Render(label)
	target := strings.TrimSpace(ansi.Strip(quotaTarget(c.p)))
	if len(c.q.Accounts) > 0 {
		info = "  " + secondary.Render(c.title) + muted.Render("   "+used+"   "+label)
	}
	return info, target
}

// fullest is the share left of the holder's tightest window, coloured, six
// cells wide: the one number that says whether it can take more work.
func fullest(c *card, spin string) (lipgloss.Style, string) {
	switch {
	case c.reading && !c.read:
		return dimStyle, pad(spin, 6)
	case !c.read || c.q.NoSource:
		return dimStyle, pad("-", 6)
	case c.q.Error != "":
		return errStyle, pad("✗", 6)
	}
	most := -1.0
	least := 100.0
	for _, w := range c.q.Windows {
		most = max(most, w.Used)
		least = min(least, w.Left())
	}
	if most < 0 {
		if c.q.Balance != nil {
			return rowStyle, pad(money(*c.q.Balance), 6)
		}
		return dimStyle, pad("-", 6)
	}
	return lipgloss.NewStyle().Foreground(usedColor(most, accentColor)), pad(fmt.Sprintf("%.0f%%", least), 6)
}

// usedBy is who uses the holder: an account's providers, or a provider's
// engine.
func usedBy(cfg *config.Config, c *card) string {
	name, ok := strings.CutPrefix(c.key, "account:")
	if !ok {
		return c.p.Kind.CommandName() + "  " + safeAddress(c.p.BaseURL)
	}
	users := cfg.UsersOf(name)
	if len(users) == 0 {
		return "no commands yet"
	}
	return strings.Join(users, ", ")
}
