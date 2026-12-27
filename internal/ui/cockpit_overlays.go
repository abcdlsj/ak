package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/vendor"
	tea "github.com/charmbracelet/bubbletea"
)

type menuItem struct {
	key    string
	label  string
	desc   string
	action func(a *app) tea.Cmd
}

// actionMenuOverlay is a focused palette (`x`) for secondary provider actions,
// keeping the Launch footer uncluttered.
type actionMenuOverlay struct {
	title  string
	items  []menuItem
	cursor int
}

func newActionMenuOverlay(a *app, name string) *actionMenuOverlay {
	p := a.cfg.Providers[name]
	items := []menuItem{
		{key: "e", label: "Edit", desc: "endpoint, key, model or pool", action: func(a *app) tea.Cmd { return a.editCommand(name) }},
		{key: "i", label: "Inspect", desc: "model, quota and routing", action: func(a *app) tea.Cmd { return a.open(&infoOverlay{name: name}) }},
		{
			key: "c", label: "Check live health", desc: "send a minimal probe request",
			action: func(a *app) tea.Cmd { return a.checkProvider(name) },
		},
		{
			key: "l", label: "Sign in / renew login", desc: "authenticate account or native engine",
			action: func(a *app) tea.Cmd {
				switch {
				case p.Account != "":
					v, _ := vendor.Lookup(a.cfg.Accounts[p.Account].Vendor)
					return a.open(newLoginOverlay(v, p.Account, nil))
				case p.UsesEngineLogin():
					return a.launch(Selection{Provider: name, SignIn: true})
				default:
					return a.notify("edit the provider (e) to change its API key", false)
				}
			},
		},
		{
			key: "g", label: "Set as global default", desc: "make `" + p.Kind.CommandName() + "` run on " + name + " everywhere",
			action: func(a *app) tea.Cmd {
				target := name
				if a.cfg.Settings.EngineDefault(p.Kind) == name {
					target = ""
				}
				if err := core.SetEngineDefault(a.cfg, p.Kind, target); err != nil {
					return a.notify(err.Error(), true)
				}
				if target == "" {
					return a.notify(p.Kind.CommandName()+" global default cleared", false)
				}
				return a.notify(p.Kind.CommandName()+" global default: "+target, false)
			},
		},
		{
			key: "p", label: "Create routing pool", desc: "combine multiple accounts with tiers & reserve rules",
			action: func(a *app) tea.Cmd { return a.open(newPoolEditorOverlay(a.cfg, "", p.Kind)) },
		},
		{
			key: "r", label: "Refresh quotas & status", desc: "re-read balances, health and usage logs",
			action: func(a *app) tea.Cmd {
				return tea.Batch(a.loadStatuses(), a.loadUsage(), a.quotas.read(a.cfg), a.notify("refreshing…", false))
			},
		},
		{
			key: "s", label: "Sync commands", desc: "regenerate ak-* shims and pi models.json",
			action: func(a *app) tea.Cmd { return a.sync() },
		},
		{
			key: "d", label: "Delete provider", desc: "remove " + name + " and its command",
			action: func(a *app) tea.Cmd {
				return a.open(newConfirmOverlay(
					fmt.Sprintf("Delete provider %s and its command %s%s?", name, a.cfg.Settings.Prefix, name),
					func(a *app) tea.Cmd {
						if err := core.Remove(a.cfg, name); err != nil {
							return a.notify(err.Error(), true)
						}
						return a.sync()
					}))
			},
		},
	}
	if p.Account != "" {
		items = append(items[:1], append([]menuItem{{key: "o", label: "Shared connection", desc: "addresses, key and quota for " + p.Account, action: func(a *app) tea.Cmd { return a.open(newConnectionForm(p.Account)) }}}, items[1:]...)...)
	}
	return &actionMenuOverlay{title: "Actions · " + name, items: items}
}

func (o *actionMenuOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	switch k.String() {
	case "esc", "q", "x":
		return true, nil
	case "up", "k":
		o.cursor = max(o.cursor-1, 0)
	case "down", "j":
		o.cursor = min(o.cursor+1, len(o.items)-1)
	case "enter":
		return true, o.items[o.cursor].action(a)
	default:
		for _, it := range o.items {
			if it.key != "" && k.String() == it.key {
				return true, it.action(a)
			}
		}
	}
	return false, nil
}

func menuLines(a *app, w int, title string, items []menuItem, cur int) string {
	lines := []string{titleStyle.Render(title)}
	first, end := windowRows(len(items), cur, a.bodyHeight())
	for i := first; i < end; i++ {
		item := items[i]
		r := selectedRow(i == cur)
		r.add(badgeStyle, item.key+"  ")
		r.add(rowStyle, pad(item.label, 24))
		if w >= 54 {
			r.add(dimStyle, " "+item.desc)
		}
		lines = append(lines, r.render(w))
	}
	return strings.Join(append(lines, hints(w, "enter select", "esc back")), "\n")
}
func (o *actionMenuOverlay) view(a *app, w int) string {
	return menuLines(a, w, o.title, o.items, o.cursor)
}

// newIntentOverlay lets the user choose between the 3 clear creation paths
// instead of dumping every field into one giant form.
type newIntentOverlay struct {
	items  []menuItem
	cursor int
}

func newCreateIntentOverlay(defaultKind config.Kind) *newIntentOverlay {
	if defaultKind == "" {
		defaultKind = config.KindClaude
	}
	return &newIntentOverlay{
		items: []menuItem{
			{
				key: "1", label: "API connection", desc: "connect a vendor account or custom endpoint + API key",
				action: func(a *app) tea.Cmd {
					d := NewDraft("")
					d.Kind = string(defaultKind)
					return a.open(newFormOverlay(d))
				},
			},
			{
				key: "2", label: "Engine login", desc: "isolated claude / codex / pi / agy login directory",
				action: func(a *app) tea.Cmd {
					d := NewDraft("")
					d.Kind = string(defaultKind)
					d.Native = true
					return a.open(newFormOverlay(d))
				},
			},
			{
				key: "3", label: "Pool", desc: "combine accounts with smart quota switching & fallbacks",
				action: func(a *app) tea.Cmd {
					return a.open(newPoolEditorOverlay(a.cfg, "", defaultKind))
				},
			},
		},
	}
}

func (o *newIntentOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	switch k.String() {
	case "esc", "q":
		return true, nil
	case "up", "k":
		o.cursor = max(o.cursor-1, 0)
	case "down", "j":
		o.cursor = min(o.cursor+1, len(o.items)-1)
	case "enter":
		return true, o.items[o.cursor].action(a)
	default:
		for _, it := range o.items {
			if it.key == k.String() {
				return true, it.action(a)
			}
		}
	}
	return false, nil
}

func (o *newIntentOverlay) view(a *app, w int) string {
	return menuLines(a, w, "New command", o.items, o.cursor)
}

// welcomeOverlay is shown on first launch when no providers are configured yet,
// detecting installed engines and existing local configs for quick onboarding.
type welcomeOverlay struct {
	engines []string
	sources []string
	items   []menuItem
	cursor  int
}

func newWelcomeOverlay() *welcomeOverlay {
	w := &welcomeOverlay{}
	for _, k := range config.Kinds {
		if _, err := exec.LookPath(k.CommandName()); err == nil {
			w.engines = append(w.engines, k.CommandName())
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(filepath.Join(home, ".cc-switch", "cc-switch.db")); err == nil {
			w.sources = append(w.sources, "cc-switch (`ak import --from cc-switch`)")
		}
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "models.json")); err == nil {
			w.sources = append(w.sources, "pi models.json (`ak import --from pi`)")
		}
	}
	w.items = newCreateIntentOverlay(config.KindClaude).items
	return w
}

func (o *welcomeOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	switch k.String() {
	case "esc":
		return true, nil
	case "up", "k":
		o.cursor = max(o.cursor-1, 0)
	case "down", "j":
		o.cursor = min(o.cursor+1, len(o.items)-1)
	case "enter":
		return true, o.items[o.cursor].action(a)
	default:
		for _, it := range o.items {
			if it.key == k.String() {
				return true, it.action(a)
			}
		}
	}
	return false, nil
}

func (o *welcomeOverlay) view(a *app, w int) string {
	title := "New command"
	if len(o.engines) > 0 {
		title += "   " + strings.Join(o.engines, "  ")
	}
	s := menuLines(a, w, title, o.items, o.cursor)
	if len(o.sources) > 0 {
		s += "\n" + dimStyle.Render("Import  "+strings.Join(o.sources, " · "))
	}
	return s
}
