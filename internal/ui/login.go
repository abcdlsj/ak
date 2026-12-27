package ui

import (
	"context"
	"strings"

	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/login"
	"github.com/abcdlsj/ak/internal/vendor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// loginOverlay signs in to a vendor as an account: it asks the vendor and
// the account's name unless given, then how to sign in, and runs it. A
// device sign-in waits here, showing the code, until it is approved.
type loginOverlay struct {
	fixed    bool // the vendor was given; only the method is asked
	vendorID string
	name     string
	method   string
	key      string
	editor
	choosing     bool
	selectMethod bool
	filter       textinput.Model
	cursor       int

	// While a device sign-in waits: what to show, and how to stop it.
	waiting bool
	prompt  login.Prompt
	events  chan tea.Msg
	cancel  context.CancelFunc

	// then runs once the account is saved; nil just says so.
	then func(a *app, account string) tea.Cmd
}

type (
	devicePromptMsg login.Prompt
	signedInMsg     struct {
		creds login.Credentials
		err   error
	}
)

// newLoginOverlay signs in to v as account name; a zero v asks for both.
func newLoginOverlay(v vendor.Vendor, name string, then func(*app, string) tea.Cmd) *loginOverlay {
	return &loginOverlay{fixed: v.ID != "", vendorID: v.ID, name: name, then: then}
}

func (o *loginOverlay) vendor() vendor.Vendor {
	v, _ := vendor.Lookup(o.vendorID)
	return v
}

func (o *loginOverlay) init(a *app) tea.Cmd {
	if o.vendorID == "" {
		o.choosing = true
		o.filter = textinput.New()
		o.filter.Prompt = "/ "
		o.filter.Placeholder = "Find service"
		return o.filter.Focus()
	}
	o.choosing = false
	if len(login.Methods(o.vendor())) > 1 && o.method == "" {
		o.selectMethod = true
		o.cursor = 0
		return nil
	}
	o.selectMethod = false
	if !o.fixed || o.then != nil {
		if _, exists := a.cfg.Accounts[o.vendorID]; exists {
			o.name = ""
			o.fixed = false
			o.add("Connection", &o.name, "choose a new name", "This service is already connected · use a new name")
		} else if !o.fixed {
			o.add("Connection", &o.name, o.vendorID, "Blank uses "+o.vendorID)
		}
	}
	if o.chosen().Method == vendor.LoginPaste {
		acc := a.cfg.Accounts[o.name]
		hint := "Paste a key or use env:, keychain: or cmd:"
		if o.fixed && acc.HasKey() {
			hint = "Replaces the key for " + strings.Join(a.cfg.UsersOf(o.name), ", ")
		}
		o.editor.key("API key", &o.key, acc.APIKey, acc.APIKeyRef, hint)
	}
	if len(o.fields) > 0 {
		return o.focus(0)
	}
	return nil
}

func (o *loginOverlay) choices() []sourceChoice {
	var out []sourceChoice
	if o.selectMethod {
		for _, l := range login.Methods(o.vendor()) {
			out = append(out, sourceChoice{l.Method, login.Describe(l)})
		}
	} else {
		for _, v := range vendor.All() {
			label := v.Name + "  ·  " + v.ID
			if strings.Contains(strings.ToLower(label), strings.ToLower(o.filter.Value())) {
				out = append(out, sourceChoice{v.ID, label})
			}
		}
	}
	return out
}

// chosen is the login method picked, or the only one there is.
func (o *loginOverlay) chosen() vendor.Login {
	ms := login.Methods(o.vendor())
	for _, l := range ms {
		if l.Method == o.method {
			return l
		}
	}
	if len(ms) > 0 {
		return ms[0]
	}
	return vendor.Login{Method: vendor.LoginPaste}
}

func (o *loginOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	switch msg := msg.(type) {
	case devicePromptMsg:
		o.prompt = login.Prompt(msg)
		login.OpenBrowser(o.prompt.URL)
		return false, o.next()
	case signedInMsg:
		o.waiting = false
		if msg.err != nil {
			return true, a.notify("sign-in failed: "+msg.err.Error(), true)
		}
		return o.save(a, msg.creds)
	case tea.KeyMsg:
		if s := msg.String(); s == "esc" || s == "ctrl+c" {
			if o.cancel != nil {
				o.cancel()
			}
			return true, a.notify("sign-in cancelled", false)
		}
	}
	if o.waiting {
		return false, nil
	}
	if o.choosing || o.selectMethod {
		choices := o.choices()
		if k, ok := msg.(tea.KeyMsg); ok {
			switch k.String() {
			case "up":
				o.cursor = max(o.cursor-1, 0)
				return false, nil
			case "down":
				o.cursor = clamp(o.cursor+1, 0, len(choices)-1)
				return false, nil
			case "enter":
				if len(choices) == 0 {
					return false, nil
				}
				if o.selectMethod {
					o.method = choices[o.cursor].id
				} else {
					o.vendorID = choices[o.cursor].id
				}
				return false, o.init(a)
			}
		}
		if o.choosing {
			var cmd tea.Cmd
			o.filter, cmd = o.filter.Update(msg)
			if _, ok := msg.(tea.KeyMsg); ok {
				o.cursor = 0
			}
			return false, cmd
		}
		return false, nil
	}
	if k, ok := msg.(tea.KeyMsg); ok && (k.String() == "ctrl+s" || k.String() == "enter" && o.editor.cursor >= len(o.fields)-1) {
		o.hide()
		if !o.fixed {
			name := strings.TrimSpace(o.name)
			if name == "" {
				name = o.vendorID
			}
			if _, exists := a.cfg.Accounts[name]; exists {
				return false, a.notify("Name taken · choose a new one or renew with l", true)
			}
		}
		if o.chosen().Method == vendor.LoginPaste && strings.TrimSpace(o.key) == "" {
			return false, a.notify("Enter a key or esc to cancel", true)
		}
		return o.run(a)
	}
	if len(o.fields) > 0 {
		return false, o.editor.update(msg)
	}
	return false, nil
}

// run signs in by the method chosen: a pasted key or a file at once, a
// device sign-in in the background, reporting back through events.
func (o *loginOverlay) run(a *app) (bool, tea.Cmd) {
	l := o.chosen()
	switch l.Method {
	case vendor.LoginPaste:
		return o.save(a, login.Credentials{Key: strings.TrimSpace(o.key)})
	case vendor.LoginFile:
		c, err := login.File(l)
		if err != nil {
			return true, a.notify("sign-in failed: "+err.Error(), true)
		}
		return o.save(a, c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o.waiting, o.cancel, o.events = true, cancel, make(chan tea.Msg, 2)
	go func() {
		c, err := login.Device(ctx, *l.Device, func(p login.Prompt) { o.events <- devicePromptMsg(p) })
		o.events <- signedInMsg{creds: c, err: err}
	}()
	return false, o.next()
}

// next waits for the device sign-in's next event.
func (o *loginOverlay) next() tea.Cmd {
	return func() tea.Msg { return <-o.events }
}

func (o *loginOverlay) save(a *app, c login.Credentials) (bool, tea.Cmd) {
	if c.Key == "" {
		return true, a.notify("sign-in cancelled: no key", false)
	}
	name := strings.TrimSpace(o.name)
	if name == "" {
		name = o.vendorID
	}
	if err := core.SignIn(a.cfg, name, o.vendorID, c); err != nil {
		return true, a.notify(err.Error(), true)
	}
	if o.then != nil {
		return true, tea.Batch(o.then(a, name), a.quotas.refresh(a.cfg, holderKey(true, name)))
	}
	return true, a.saved(holderKey(true, name))
}

func (o *loginOverlay) view(a *app, width int) string {
	head := "Sign in  " + o.vendor().Name
	if o.choosing || o.selectMethod {
		list := o.choices()
		if o.choosing {
			head = o.filter.View()
		}
		lines := []string{head}
		first, end := windowRows(len(list), o.cursor, a.bodyHeight())
		for i := first; i < end; i++ {
			r := selectedRow(i == o.cursor)
			r.add(rowStyle, list[i].label)
			lines = append(lines, r.render(width))
		}
		return strings.Join(append(lines, hints(width, "enter select", "esc cancel")), "\n")
	}
	if !o.waiting {
		if len(o.fields) > 0 {
			return o.editor.view(a, width, head, o.name, "enter next")
		}
		return head + "  " + login.Describe(o.chosen()) + "\n" + hints(width, "enter continue", "esc cancel")
	}

	var b strings.Builder
	b.WriteString(head + "\n")
	if o.prompt.URL == "" {
		b.WriteString(a.spinner.View() + " starting the sign-in…\n")
	} else {
		b.WriteString("Approve the sign-in in the browser:\n\n  " + o.prompt.URL + "\n")
		if o.prompt.Code != "" {
			b.WriteString("\n  code  " + titleStyle.Render(o.prompt.Code) + "\n")
		}
		b.WriteString("\n" + a.spinner.View() + " waiting for the approval…\n")
	}
	return b.String() + "\n" + dimStyle.Render("esc cancel")
}
