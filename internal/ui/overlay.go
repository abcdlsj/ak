package ui

import (
	"strings"

	"github.com/abcdlsj/ak/internal/core"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// confirmOverlay asks a yes/no question before a destructive action.
type confirmOverlay struct {
	question string
	onYes    func(a *app) tea.Cmd
}

func newConfirmOverlay(q string, onYes func(a *app) tea.Cmd) *confirmOverlay {
	return &confirmOverlay{question: q, onYes: onYes}
}

func (o *confirmOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	switch strings.ToLower(k.String()) {
	case "y":
		return true, o.onYes(a)
	case "n", "esc", "q", "ctrl+c", "enter":
		return true, nil
	}
	return false, nil
}

func (o *confirmOverlay) view(a *app, width int) string {
	return warnStyle.Render(o.question) + "\n" + hints(width, "y confirm", "esc cancel")
}

// pickOverlay chooses a variant before launching.
type pickOverlay struct {
	provider string
	options  []string // the first option is "no variant"
	cursor   int
}

func newPickOverlay(provider string, variants []string) *pickOverlay {
	return &pickOverlay{provider: provider, options: append([]string{""}, variants...)}
}

func (o *pickOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	switch k.String() {
	case "up", "k":
		o.cursor = max(o.cursor-1, 0)
	case "down", "j":
		o.cursor = min(o.cursor+1, len(o.options)-1)
	case "enter":
		return true, a.launch(Selection{Provider: o.provider, Variant: o.options[o.cursor]})
	case "esc", "q", "ctrl+c":
		return true, nil
	default:
		// Typing a variant's first letter jumps to it.
		for i, v := range o.options {
			if v != "" && strings.HasPrefix(v, k.String()) {
				o.cursor = i
				break
			}
		}
	}
	return false, nil
}

func (o *pickOverlay) view(a *app, w int) string {
	lines := []string{titleStyle.Render("Run  " + o.provider)}
	first, end := windowRows(len(o.options), o.cursor, a.bodyHeight())
	for i := first; i < end; i++ {
		label := o.options[i]
		if label == "" {
			label = "default"
		}
		r := selectedRow(i == o.cursor)
		r.add(rowStyle, label)
		lines = append(lines, r.render(w))
	}
	return strings.Join(append(lines, hints(w, "enter launch", "esc back")), "\n")
}

type helpOverlay struct{ page, scroll int }

func newHelpOverlay(page int) *helpOverlay { return &helpOverlay{page: page} }
func (o *helpOverlay) update(_ *app, msg tea.Msg) (bool, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "down", "j":
			o.scroll++
		case "up", "k":
			o.scroll = max(0, o.scroll-1)
		case "?", "esc", "enter", "q", "ctrl+c":
			return true, nil
		}
	}
	return false, nil
}
func scrollText(a *app, title, body string, offset *int) string {
	lines := strings.Split(strings.TrimSpace(body), "\n")
	h := a.bodyHeight()
	*offset = clamp(*offset, 0, max(0, len(lines)-h))
	foot := "esc back"
	if len(lines) > h {
		foot = "↑↓ scroll    " + foot
	}
	return titleStyle.Render(title) + "\n" + strings.Join(lines[*offset:min(len(lines), *offset+h)], "\n") + "\n" + dimStyle.Render(foot)
}
func (o *helpOverlay) view(a *app, w int) string {
	var body string
	switch o.page {
	case pageHome:
		body = `enter   Run          v  Choose variant
e       Edit endpoint, key and model
o       Edit shared connection and quota
i       Inspect details and pool routing
/       Find         ←→ Filter by engine
n       New          p  New pool
b       Bind here    x  More actions
c       Run live health check
l       Sign in      r  Refresh
d       Delete       s  Sync commands
*       Set initial selection`
	case pageAccounts:
		body = `enter   Edit connection, addresses and keys
/       Find a connection or command
a       New sign-in   l  Renew login
n       Add a command using this connection
m       Plan model    r  Refresh quotas
d       Delete unused connection`
	case pageUsage:
		body = `←→      Change date range
enter   Show models for a command
esc     All commands
r       Rescan session logs`
	}
	body += "\n1 2 3   Switch view   tab  Next view\nq       Quit          ak board  Full charts"
	return scrollText(a, a.pages[o.page].title()+" shortcuts", body, &o.scroll)
}

// accountModelOverlay edits an account's plan model without touching its key.
type accountModelOverlay struct {
	account string
	input   textinput.Model
}

func newAccountModelOverlay(account, current string) *accountModelOverlay {
	ti := textinput.New()
	ti.Prompt = "model: "
	ti.Placeholder = "blank or - clears"
	ti.SetValue(current)
	ti.Focus()
	return &accountModelOverlay{account: account, input: ti}
}

func (o *accountModelOverlay) init(_ *app) tea.Cmd { return textinput.Blink }

func (o *accountModelOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "esc", "ctrl+c":
			return true, a.notify("cancelled", false)
		case "enter":
			model := strings.TrimSpace(o.input.Value())
			if model == "-" {
				model = ""
			}
			acc, ok := a.cfg.Accounts[o.account]
			if !ok {
				return true, a.notify("account not found", true)
			}
			acc.Model = model
			if err := core.SetAccount(a.cfg, o.account, acc); err != nil {
				return false, a.notify(err.Error(), true)
			}
			a.quotas.reset(a.cfg)
			if model == "" {
				return true, a.notify(o.account+" model cleared", false)
			}
			return true, a.notify(o.account+" runs on "+model, false)
		}
	}
	var cmd tea.Cmd
	o.input, cmd = o.input.Update(msg)
	return false, cmd
}

func (o *accountModelOverlay) view(_ *app, width int) string {
	var b strings.Builder
	o.input.Width = max(width-10, 1)
	b.WriteString(titleStyle.Render("Plan model for "+o.account) + "\n")
	b.WriteString(o.input.View() + "\n")
	b.WriteString(hints(width, "enter save", "esc cancel"))
	return b.String()
}
