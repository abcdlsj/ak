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

// A connection is selectable even when it has no quota source. In particular,
// an expanded remote reading must never shift the local edit target.
type accountsPage struct {
	cursor    int
	filter    textinput.Model
	filtering bool
}

func newAccountsPage() *accountsPage {
	f := textinput.New()
	f.Prompt = "/ "
	f.Placeholder = "Connection or command"
	return &accountsPage{filter: f}
}
func (p *accountsPage) title() string     { return "Connections" }
func (p *accountsPage) capturing() bool   { return p.filtering }
func (p *accountsPage) consumesEsc() bool { return p.filter.Value() != "" }
func (p *accountsPage) help() []string {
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
		if q == "" || strings.Contains(strings.ToLower(name+" "+c.sub+" "+usedBy(a.cfg, c)+" "+safeAddress(pr.BaseURL)), q) {
			result = append(result, c)
		}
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
		p.filtering = true
		return p.filter.Focus()
	case "esc":
		p.filter.SetValue("")
		p.cursor = 0
		return nil
	case "up", "k":
		p.cursor = max(p.cursor-1, 0)
		return nil
	case "down", "j":
		p.cursor++
		p.selected(a)
		return nil
	case "home", "g":
		p.cursor = 0
		return nil
	case "end", "G":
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
		return a.open(newConfirmOverlay("Remove account "+name+" and its key?", func(a *app) tea.Cmd {
			if err := core.RemoveAccount(a.cfg, name); err != nil {
				return a.notify(err.Error(), true)
			}
			a.quotas.reset(a.cfg)
			return a.notify("removed account "+name, false)
		}))
	}
	return nil
}

func (p *accountsPage) view(a *app, w, h int) string {
	cards := p.visible(a)
	layout := balanceLayout(w-2, cards)
	header := "  " + layout.heading()

	if p.filtering || p.filter.Value() != "" {
		p.filter.Width = max(1, w-5)
		header = "  " + p.filter.View()
	}
	if len(cards) == 0 {
		return header + "\n" + dimStyle.Render("No connections · a sign in · n new")
	}
	c, _ := p.selected(a)
	var lines []string
	if h > 2 || p.filtering {
		lines = append(lines, header)
		if h >= 4 && (p.filtering || p.filter.Value() != "") {
			lines = append(lines, "  "+layout.heading())
		}
	}
	detail := clamp(h-len(lines)-2, 0, 2)
	first, end := windowRows(len(cards), p.cursor, h-len(lines)-detail)
	for i := first; i < end; i++ {
		r := selectedRow(i == p.cursor)
		layout.render(r, cards[i], a.spinner.View())
		lines = append(lines, r.render(w))
	}
	if detail > 0 {
		pr := c.p
		if strings.HasPrefix(c.key, "account:") {
			pr, _ = a.cfg.AccountProvider(c.title)
		}
		label := keySummary(pr)
		if pr.UsesEngineLogin() {
			label = authSummary(a.cfg, pr)
		}

		info := "  " + secondary.Render(usedBy(a.cfg, c)) + "   " + muted.Render(label)
		target := strings.TrimSpace(ansi.Strip(quotaTarget(c.p)))
		if lipgloss.Width(info+target)+4 <= w {
			info = spread(info, muted.Render(target), w)
			target = ""
		}
		if detail > 1 {
			if target != "" {
				target = "  " + muted.Render(target)
			}
			lines = append(lines, target)
		}
		lines = append(lines, info)
	}
	return strings.Join(lines, "\n")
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
		return "no providers yet"
	}
	return strings.Join(users, ", ")
}
