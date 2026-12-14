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

func (o *actionMenuOverlay) view(_ *app, width int) string {
	inner := min(max(width-8, 46), 72)
	var b strings.Builder
	b.WriteString(titleStyle.Render(o.title) + "\n\n")
	for i, it := range o.items {
		r := row{picked: i == o.cursor}
		if r.picked {
			r.add(rowStyle, "▌ ")
		} else {
			r.add(rowStyle, "  ")
		}
		if it.key != "" {
			r.add(badgeStyle, "["+it.key+"] ")
		}
		r.add(rowStyle, pad(it.label, 24))
		r.add(dimStyle, " "+it.desc)
		b.WriteString(r.render(inner-2) + "\n")
	}
	b.WriteString("\n" + dimStyle.Render("enter choose  ·  esc close"))
	return panelStyle.Width(inner).Render(b.String())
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
				key: "1", label: "Vendor / API provider", desc: "connect a vendor account or custom endpoint + API key",
				action: func(a *app) tea.Cmd {
					d := NewDraft("")
					d.Kind = string(defaultKind)
					return a.open(newFormOverlay(d))
				},
			},
			{
				key: "2", label: "Native OAuth account", desc: "isolated claude / codex / pi / agy login directory",
				action: func(a *app) tea.Cmd {
					d := NewDraft("")
					d.Kind = string(defaultKind)
					d.Native = true
					return a.open(&formOverlay{draft: d, picking: false})
				},
			},
			{
				key: "3", label: "Multi-tier routing pool", desc: "combine accounts with smart quota switching & fallbacks",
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

func (o *newIntentOverlay) view(_ *app, width int) string {
	inner := min(max(width-8, 50), 76)
	var b strings.Builder
	b.WriteString(titleStyle.Render("New target") + "\n")
	b.WriteString(dimStyle.Render("Choose what you want to add:") + "\n\n")
	for i, it := range o.items {
		r := row{picked: i == o.cursor}
		if r.picked {
			r.add(rowStyle, "▌ ")
		} else {
			r.add(rowStyle, "  ")
		}
		r.add(badgeStyle, "["+it.key+"] ")
		r.add(rowStyle, pad(it.label, 24))
		r.add(dimStyle, " "+it.desc)
		b.WriteString(r.render(inner-2) + "\n")
	}
	b.WriteString("\n" + dimStyle.Render("enter / 1-3 choose  ·  esc cancel"))
	return panelStyle.Width(inner).Render(b.String())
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
	w.items = []menuItem{
		{
			key: "1", label: "Add a provider / vendor", desc: "sign in to a vendor or paste an API key",
			action: func(a *app) tea.Cmd { return a.open(newFormOverlay(NewDraft(""))) },
		},
		{
			key: "2", label: "Add a native OAuth account", desc: "isolated claude, codex, pi or agy login",
			action: func(a *app) tea.Cmd {
				d := NewDraft("")
				d.Native = true
				return a.open(&formOverlay{draft: d, picking: false})
			},
		},
		{
			key: "3", label: "Skip to dashboard", desc: "explore ak first (press n anytime to add)",
			action: func(a *app) tea.Cmd { return nil },
		},
	}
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

func (o *welcomeOverlay) view(_ *app, width int) string {
	inner := min(max(width-8, 52), 78)
	var b strings.Builder
	b.WriteString(titleStyle.Render("Welcome to ak") + "\n")
	b.WriteString(dimStyle.Render("Parallel launcher & multi-account quota router for AI coding CLIs") + "\n\n")
	if len(o.engines) > 0 {
		b.WriteString(labelStyle.Render("Detected engines: ") + okStyle.Render(strings.Join(o.engines, ", ")) + "\n")
	}
	if len(o.sources) > 0 {
		b.WriteString(labelStyle.Render("Importable configs: ") + badgeStyle.Render(strings.Join(o.sources, " · ")) + "\n")
	}
	if len(o.engines) > 0 || len(o.sources) > 0 {
		b.WriteString("\n")
	}
	for i, it := range o.items {
		r := row{picked: i == o.cursor}
		if r.picked {
			r.add(rowStyle, "▌ ")
		} else {
			r.add(rowStyle, "  ")
		}
		r.add(badgeStyle, "["+it.key+"] ")
		r.add(rowStyle, pad(it.label, 28))
		r.add(dimStyle, " "+it.desc)
		b.WriteString(r.render(inner-2) + "\n")
	}
	b.WriteString("\n" + dimStyle.Render("enter / 1-3 choose  ·  esc dismiss"))
	return panelStyle.Width(inner).Render(b.String())
}
