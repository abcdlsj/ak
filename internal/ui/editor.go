package ui

import (
	"cmp"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/vendor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// A field holds only a proposed replacement. A saved key never goes into
// textinput, clipboard handling, a placeholder, or a validation message.
type editField struct {
	group                 string
	label, fallback, hint string
	value                 *string
	secret                bool
	current, ref          string
	choices               []string
}
type editor struct {
	group  string
	fields []editField
	cursor int
	input  textinput.Model
	reveal bool
	offset int
}

func (e *editor) add(label string, v *string, fallback, hint string, choices ...string) {
	e.fields = append(e.fields, editField{group: e.group, label: label, value: v, fallback: fallback, hint: hint, choices: choices})
}
func (e *editor) key(label string, v *string, current, ref, hint string) {
	e.fields = append(e.fields, editField{group: e.group, label: label, value: v, current: current, ref: ref, secret: true, hint: hint})
}
func (e *editor) hide() { e.reveal = false; e.offset = 0 }
func (e *editor) focus(i int) tea.Cmd {
	e.hide()
	e.cursor = clamp(i, 0, len(e.fields)-1)
	f := e.fields[e.cursor]
	t := textinput.New()
	t.Prompt = ""
	t.PlaceholderStyle = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#475569", Dark: "#c1cede"})
	t.Cursor.Style = badgeStyle
	if f.secret {
		t.EchoMode = textinput.EchoPassword
	}
	t.SetValue(*f.value)
	t.CursorEnd()
	e.input = t
	return e.input.Focus()
}
func (e *editor) update(msg tea.Msg) tea.Cmd {
	f := e.fields[e.cursor]
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "up", "shift+tab":
			return e.focus((e.cursor + len(e.fields) - 1) % len(e.fields))
		case "down", "tab", "enter":
			return e.focus((e.cursor + 1) % len(e.fields))
		case "ctrl+r":
			if f.secret && (f.ref == "" || *f.value != "") {
				e.reveal = !e.reveal
				e.offset = 0
			}
			return nil
		case "ctrl+u":
			*f.value = ""
			return e.focus(e.cursor)
		case "right", "left":
			dir := 1
			if k.String() == "left" {
				dir = -1
			}
			if e.reveal {
				n := len([]rune(cmp.Or(*f.value, f.current)))
				e.offset = clamp(e.offset+dir*8, 0, max(n-8, 0))
				return nil
			}
			if n := len(f.choices); n > 0 {
				i := slices.Index(f.choices, *f.value)
				*f.value = f.choices[(max(i, 0)+n+dir)%n]
				return e.focus(e.cursor)
			}
		}
		e.hide()
	}
	var cmd tea.Cmd
	e.input, cmd = e.input.Update(msg)
	*f.value = e.input.Value()
	return cmd
}

// Section labels live in a gutter on wide terminals. The full field label
// also works on its own when the gutter would crowd the value.
func (f editField) caption(wide bool) string {
	if !wide {
		return f.label
	}
	switch f.group {
	case "Defaults":
		return strings.TrimSuffix(f.label, " default")
	case "Quota":
		switch f.label {
		case "Quota source":
			return "Source"
		case "Quota base":
			return "Base URL"
		case "Quota key":
			return "Key"
		case "Quota command":
			return "Command"
		}
	}
	return f.label
}
func (e *editor) lines(w, limit int) []string {
	groupW := 0
	if w >= 65 && e.group != "" {
		groupW = 13
	}
	nw := 0
	breaks := 0
	for i, f := range e.fields {
		nw = max(nw, lipgloss.Width(f.caption(groupW > 0))+3)
		if i > 0 && f.group != e.fields[i-1].group {
			breaks++
		}
	}
	nw = min(nw, max(10, w/3), 25)
	first, end := windowRows(len(e.fields), e.cursor, limit)
	gaps := len(e.fields)+breaks <= limit
	var lines []string
	for i := first; i < end; i++ {
		f := e.fields[i]
		group := ""
		if i == first || f.group != e.fields[i-1].group {
			group = f.group
			if i > first && gaps {
				lines = append(lines, "")
			}
		}
		prefix := ""
		if groupW != 0 {
			prefix = "  " + muted.Render(left(group, groupW-2))
		}
		marker := "  "
		labelStyle := secondary
		if i == e.cursor {
			marker = focus.Render("› ")
			labelStyle = focus
		}
		label := labelStyle.Render(left(f.caption(groupW > 0), nw))
		v := *f.value
		placeholder := f.fallback
		if f.secret {
			placeholder = cmp.Or(f.fallback, "paste key")
			if f.current != "" {
				placeholder = maskKey(f.current)
			}
			if f.ref != "" {
				placeholder = refLabel(f.ref)
			}
			if v != "" {
				v = "••••  replacement"
			}
		}
		var value string
		switch {
		case i == e.cursor && f.secret && e.reveal:
			raw := []rune(cmp.Or(*f.value, f.current))
			value = warnStyle.Render(string(raw[min(e.offset, len(raw)):]))
		case i == e.cursor:
			e.input.Width = max(1, w-groupW-nw-4)
			e.input.SetCursor(e.input.Position())
			e.input.Placeholder = truncate(placeholder, e.input.Width)
			value = e.input.View()
		case v == "":
			style := muted
			if f.secret && f.current != "" {
				style = rowStyle
			}
			value = style.Render(cmp.Or(placeholder, "—"))
		default:
			value = v
		}
		lines = append(lines, truncate(prefix+marker+label+value, w))
	}
	return lines
}
func (e *editor) view(a *app, w int, title, scope, extra string) string {
	f := e.fields[e.cursor]
	keys := []string{"ctrl+s save", "esc cancel", "↑↓ move"}
	if len(f.choices) > 0 {
		keys = append(keys, "←→ choose")
	}
	if f.secret && (f.ref == "" || *f.value != "") {
		toggle := "ctrl+r reveal"
		if e.reveal {
			toggle = "ctrl+r hide"
			keys = append(keys, "←→ scroll")
		}
		keys = append([]string{toggle}, keys...)
	} else {
		keys = append(keys, "ctrl+u clear")
	}
	if extra != "" {
		keys = append(keys, extra)
	}
	h := a.lineBudget()
	head := "  " + focus.Render(title)
	if room := w - lipgloss.Width(head) - 4; room >= 10 && scope != "" {
		head = spread(head, muted.Render(truncate(scope, room)), w)
	}
	hint := f.hint

	if e.reveal {
		hint = "Visible in this terminal · move away to hide"
	}
	showHint := h >= 5
	budget := h - 2
	if showHint {
		budget--
	}
	items := e.lines(w, budget)
	lines := []string{head}
	if len(items) < budget {
		lines = append(lines, "")
	}
	lines = append(lines, items...)
	if showHint {
		lines = append(lines, "  "+muted.Render(truncate(hint, w-2)))
	}
	return strings.Join(append(lines, "  "+hints(w-2, keys...)), "\n")
}

// One command and its connection share the editor, but save to their own
// owners. Unchanged inherited endpoints remain absent from providers.toml.
type formOverlay struct {
	command, replacementCommand string
	editor
	draft                        *Draft
	picking                      bool
	source                       int
	filter                       textinput.Model
	filtering                    bool
	connection                   string
	account                      config.Account
	endpoints, overrides         map[string]*string
	newKey, quotaKey, authHeader string
	scope                        string
}

func newFormOverlay(d *Draft) *formOverlay       { return &formOverlay{draft: d, picking: d.IsNew()} }
func newConnectionForm(name string) *formOverlay { return &formOverlay{connection: name} }

func (o *formOverlay) init(a *app) tea.Cmd {
	if o.picking {
		o.filter = textinput.New()
		o.filter.Prompt = "/ "
		return nil
	}
	o.editor = editor{}
	if o.connection != "" {
		o.connectionFields(a.cfg)
	} else {
		o.commandFields(a.cfg)
	}
	return o.focus(0)
}

func (o *formOverlay) connectionFields(cfg *config.Config) {
	n := o.connection
	acc := cfg.Accounts[n]
	o.account = acc
	v, _ := vendor.Lookup(acc.Vendor)
	o.scope = strings.Join(cfg.UsersOf(n), ", ")
	o.group = "Launch"
	o.key("API key", &o.newKey, acc.APIKey, acc.APIKeyRef, "Leave blank to keep the current key")
	o.overrides = map[string]*string{}
	for _, name := range cfg.UsersOf(n) {
		base := cfg.Stored(cfg.Providers[name]).BaseURL
		if base == "" {
			continue
		}
		o.overrides[name] = &base
		o.add(name, &base, "use shared endpoint", "Override for "+name+" only · ctrl+u restores inheritance")
	}
	o.group = "Defaults"
	o.endpoints = map[string]*string{}
	for _, protocol := range v.EndpointProtocols() {
		ep, _ := v.EndpointFor(protocol)
		base := acc.Endpoints[protocol]
		o.endpoints[protocol] = &base
		var engines []string
		for _, k := range v.Kinds() {
			if v.Engines[k].Protocol == protocol {
				engines = append(engines, k)
			}
		}
		label := cmp.Or(strings.Join(engines, "/"), protocol)
		o.add(label+" default", &base, ep.BaseURL, "Shared "+protocol+" default · individual overrides above take priority")
	}
	o.add("Plan model", &o.account.Model, "vendor preset", "Default for commands without their own model")
	o.group = "Quota"
	o.add("Quota source", &o.account.Quota, cmp.Or(v.Quota, "auto"), "← → source · blank follows preset · off disables", append([]string{"", "off"}, quota.Sources()...)...)
	qp, _ := cfg.AccountProvider(n)
	o.add("Quota base", &o.account.QuotaBaseURL, qp.BaseURL, "Base for relative quota requests")
	o.key("Quota key", &o.quotaKey, acc.QuotaKey, "", "Billing only · blank keeps current · type - to use API key")
	o.fields[len(o.fields)-1].fallback = "same as API key"

}

func (o *formOverlay) commandFields(cfg *config.Config) {
	d := o.draft
	kind := config.Kind(d.Kind)
	full := cfg.Providers[d.Orig()]
	o.group = "Launch"
	o.scope = kind.CommandName()
	if d.Account != "" && !d.IsNew() {
		o.scope += "   /   " + d.Account
	}
	if d.IsNew() {
		o.add("Name", &d.Name, core.SuggestName(cfg, d.Provider()), "Command after ak · blank uses suggested name")
	}
	if !d.Native {
		hint := "Address for this command"
		if d.Account != "" {
			hint += " · clear to follow " + d.Account
		}
		o.add("Endpoint", &d.BaseURL, d.defaults.BaseURL, hint)
		if d.Account == "" {
			d.Key = ""
			o.key("API key", &d.Key, full.APIKey, full.APIKeyRef, "Blank keeps current key · accepts env:, keychain: or cmd:")
		} else {
			acc := cfg.Accounts[d.Account]
			if !d.IsNew() {
				o.key("Shared key", &o.newKey, acc.APIKey, acc.APIKeyRef, "Changes "+d.Account+" · "+strings.Join(cfg.UsersOf(d.Account), ", "))
			}
		}
	}
	o.add("Model", &d.Model, cmp.Or(cfg.Accounts[d.Account].Model, d.defaults.Model, "engine default"), "Blank uses the default model")
	o.group = "Identity"
	if !d.IsNew() {
		o.add("Name", &d.Name, "", "Renames this command")
	}
	o.add("Display name", &d.Display, "optional", "")
	if !d.Native && d.Account == "" {
		o.group = "Quota"
		o.add("Quota source", &d.Quota, "auto", "← → source · off disables", append([]string{"", "off"}, quota.Sources()...)...)
		// A script may contain a literal credential. Show only its presence.
		if d.QuotaCmd == "" {
			o.add("Quota command", &d.QuotaCmd, "optional", "Local command overrides quota source")
		} else {
			o.command = d.QuotaCmd
			o.add("Quota command", &o.replacementCommand, "configured · unchanged", "Replace script, or type - to clear")
		}
	}
	o.group = "Engine"
	switch kind {
	case config.KindClaude:
		o.add("Opus", &d.Opus, d.defaults.Opus, "")
		o.add("Sonnet", &d.Sonnet, d.defaults.Sonnet, "")
		o.add("Haiku", &d.Haiku, d.defaults.Haiku, "")
		if !d.Native && d.Account == "" {
			o.add("Auth field", &d.KeyField, "", "", "auth_token", "api_key")
		}
	case config.KindCodex:
		if !d.Native && d.Account == "" {
			o.add("Wire API", &d.WireAPI, "", "", "responses", "chat")
		}
		o.add("Reasoning", &d.Reasoning, "default", "", append([]string{""}, config.ReasoningLevels()...)...)
	case config.KindPi:
		if d.Account == "" {
			o.add("Pi provider", &d.PiProvider, "optional", "")
			if !d.Native {
				o.add("Wire API", &d.PiAPI, "anthropic-messages", "", "", "anthropic-messages", "openai-completions", "openai-responses")
				o.authHeader = "no"
				if d.PiAuth {
					o.authHeader = "yes"
				}
				o.add("Bearer header", &o.authHeader, "", "", "yes", "no")
			}
		}
	}
	variants := variantNames(cfg, d.Orig())
	if d.IsNew() {
		switch kind {
		case config.KindClaude:
			variants = config.ClaudeTiers()
		case config.KindCodex:
			variants = config.ReasoningLevels()
		case config.KindPi:
			variants = config.ThinkingLevels()
		case config.KindAntigravity:
			variants = config.EffortLevels()
		}
	}
	o.add("Variant", &d.DefaultVariant, "default", "", append([]string{""}, variants...)...)
	if d.Native || d.HomeDir != "" {
		o.add("Directory", &d.HomeDir, "automatic", "Isolated login directory")
	}
}

func (o *formOverlay) update(a *app, msg tea.Msg) (bool, tea.Cmd) {
	if o.picking {
		return o.pick(a, msg)
	}
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "esc", "ctrl+c":
			o.hide()
			return true, nil
		case "ctrl+s":
			o.hide()
			return o.save(a)
		case "ctrl+o":
			if o.draft != nil && !o.draft.IsNew() && o.draft.Account != "" {
				if o.newKey != "" || !reflect.DeepEqual(o.draft.Provider(), EditDraft(a.cfg, o.draft.Orig()).Provider()) || o.draft.Name != o.draft.Orig() {
					return false, a.notify("Save or cancel command edits first", true)
				}
				return true, a.open(newConnectionForm(o.draft.Account))
			}
		}
	}
	return false, o.editor.update(msg)
}

func (o *formOverlay) save(a *app) (bool, tea.Cmd) {
	if o.connection != "" {
		acc := o.account
		acc.Endpoints = map[string]string{}
		for proto, u := range o.endpoints {
			if s := strings.TrimSpace(*u); s != "" {
				acc.Endpoints[proto] = s
			}
		}
		bases := map[string]string{}
		for n, u := range o.overrides {
			base := strings.TrimSpace(*u)
			if base != "" && !config.ValidEndpoint(base) {
				return false, a.notify("Invalid endpoint for "+n, true)
			}
			bases[n] = base
		}
		if k := strings.TrimSpace(o.newKey); k != "" && k != acc.APIKey && k != acc.APIKeyRef {
			acc.SetKey(k)
			acc.Secrets = nil
		}
		if k := strings.TrimSpace(o.quotaKey); k != "" {
			if k == "-" {
				// Clearing a pinned billing key must not send a relay key to its old host.
				old, _ := a.cfg.AccountProvider(o.connection)
				if acc.QuotaBaseURL == old.BaseURL || acc.QuotaBaseURL == a.cfg.Accounts[o.connection].QuotaBaseURL {
					acc.QuotaBaseURL = ""
				}
				k = ""
			}
			acc.QuotaKey = k
		}
		// A billing-only key stays on its current host if the shared launch address moves.
		if acc.QuotaKey != "" && acc.QuotaBaseURL == "" {
			old, _ := a.cfg.AccountProvider(o.connection)
			acc.QuotaBaseURL = old.BaseURL
		}
		if err := core.EditConnection(a.cfg, o.connection, acc, bases); err != nil {
			return false, a.notify(err.Error(), true)
		}
		a.savedName = o.connection
		return true, a.saved(holderKey(true, o.connection))
	}
	d := o.draft
	if d.BaseURL != "" && d.BaseURL != d.base.BaseURL && !config.ValidEndpoint(strings.TrimSpace(d.BaseURL)) {
		return false, a.notify("Use an http:// or https:// endpoint without credentials or query", true)
	}
	if o.command != "" {
		d.QuotaCmd = o.command
		if o.replacementCommand != "" {
			d.QuotaCmd = strings.TrimSpace(o.replacementCommand)
			if d.QuotaCmd == "-" {
				d.QuotaCmd = ""
			}
		}
	}
	if o.authHeader != "" {
		d.PiAuth = o.authHeader == "yes"
	}
	name := strings.TrimSpace(d.Name)
	var err error
	if d.IsNew() {
		name, err = core.NameFor(a.cfg, name, d.Provider())
	} else {
		err = config.ValidateName(name)
	}
	if err != nil {
		return false, a.notify(err.Error(), true)
	}
	pr := d.Finalize(name)
	if d.IsNew() {
		err = core.Add(a.cfg, name, pr)
	} else {
		err = core.EditWithKey(a.cfg, d.Orig(), name, pr, strings.TrimSpace(o.newKey))
	}
	if err != nil {
		return false, a.notify(err.Error(), true)
	}
	if dir := pr.HomeDir(); dir != "" {
		if err := os.MkdirAll(config.ExpandHome(dir), 0700); err != nil {
			return true, a.notify("Saved · "+err.Error(), true)
		}
	}
	a.home().focus(a.cfg, name)
	a.savedName = name
	return true, a.saved(keyOf(pr, name))
}
func (a *app) saved(key string) tea.Cmd {
	a.checks = map[string]checkState{}
	return tea.Batch(a.sync(), a.quotas.refresh(a.cfg, key))
}
func (o *formOverlay) view(a *app, w int) string {
	if o.picking {
		return o.pickView(a, w)
	}
	if o.connection != "" {
		title := "Connection  /  " + o.connection
		current := o.fields[o.cursor]
		if strings.HasPrefix(current.label, "Quota ") {
			qp, _ := a.cfg.AccountProvider(o.connection)
			v, _ := vendor.Lookup(o.account.Vendor)
			qp.Quota = cmp.Or(o.account.Quota, v.Quota)
			qp.BaseURL = cmp.Or(o.account.QuotaBaseURL, qp.BaseURL)
			if _, target := quota.Target(qp); target != "" {
				return o.editor.view(a, w, title, target, "")
			}
		}
		return o.editor.view(a, w, title, o.scope, "")
	}
	d := o.draft
	title := "Command  /  " + d.Orig()
	if d.IsNew() {
		title = "New command"
	}
	extra := ""
	if !d.IsNew() && d.Account != "" {
		extra = "ctrl+o connection"
	}
	return o.editor.view(a, w, title, o.scope, extra)
}

// A new command picks its engine horizontally, its connection vertically.
type sourceChoice struct{ id, label string }

func (o *formOverlay) choices(cfg *config.Config) []sourceChoice {
	d := o.draft
	if d.Native {
		return []sourceChoice{{choiceNative, "Sign in with " + config.Kind(d.Kind).CommandName()}}
	}
	var list []sourceChoice
	add := func(id, label string) {
		if strings.Contains(strings.ToLower(label), strings.ToLower(o.filter.Value())) {
			list = append(list, sourceChoice{id, label})
		}
	}
	for _, n := range cfg.AccountNames() {
		if strings.HasPrefix(d.choice, choiceAccount) && d.choice != choiceAccount+n {
			continue
		}
		if _, ok := cfg.OnAccount(n, config.Kind(d.Kind)); ok {
			add(choiceAccount+n, n+" · existing connection")
		}
	}
	if d.choice == "" {
		if config.Kind(d.Kind) == config.KindAntigravity {
			add(choiceNative, "Sign in with agy")
		} else {
			add("", "Custom endpoint and key")
			add(choiceNative, "Sign in with "+config.Kind(d.Kind).CommandName())
			for _, v := range vendor.All() {
				if _, ok := v.Endpoint(d.Kind); ok {
					add(choiceVendor+v.ID, v.Name+" · new connection")
				}
			}
		}
	}
	return list
}
func (o *formOverlay) pick(a *app, msg tea.Msg) (bool, tea.Cmd) {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return false, nil
	}
	if o.filtering {
		switch k.String() {
		case "esc":
			o.filter.SetValue("")
			fallthrough
		case "enter":
			o.filtering = false
			o.filter.Blur()
			return false, nil
		}
		var cmd tea.Cmd
		o.filter, cmd = o.filter.Update(msg)
		o.source = 0
		return false, cmd
	}
	d := o.draft
	choices := o.choices(a.cfg)
	switch k.String() {
	case "esc", "ctrl+c", "q":
		return true, nil
	case "/":
		o.filtering = true
		return false, o.filter.Focus()
	case "left", "right":
		dir := 1
		if k.String() == "left" {
			dir = -1
		}
		for range config.Kinds {
			d.Kind = string(config.Kinds[(kindIndex(config.Kind(d.Kind))+dir+len(config.Kinds))%len(config.Kinds)])
			if d.choice == "" || len(o.choices(a.cfg)) > 0 {
				break
			}
		}
		o.source = 0
	case "down", "j":
		o.source = min(o.source+1, max(0, len(choices)-1))
	case "up", "k":
		o.source = max(0, o.source-1)
	case "enter":
		if len(choices) == 0 {
			return false, nil
		}
		d.choice = choices[o.source].id
		o.picking = false
		if v, ok := d.SignInFirst(); ok {
			return true, a.open(newLoginOverlay(v, v.ID, func(a *app, n string) tea.Cmd { d.UseAccount(a.cfg, n); return a.open(o) }))
		}
		d.ApplyPick(a.cfg)
		return false, o.init(a)
	}
	return false, nil
}
func (o *formOverlay) pickView(a *app, w int) string {
	title := "Engine  ← " + config.Kind(o.draft.Kind).CommandName() + " →"
	if o.filtering || o.filter.Value() != "" {
		title = o.filter.View()
	}
	lines := []string{titleStyle.Render(title)}
	choices := o.choices(a.cfg)
	first, end := windowRows(len(choices), o.source, a.bodyHeight())
	for i := first; i < end; i++ {
		r := selectedRow(i == o.source)
		r.add(rowStyle, choices[i].label)
		lines = append(lines, r.render(w))
	}
	if len(choices) == 0 {
		lines = append(lines, "No matches")
	}
	return strings.Join(append(lines, hints(w, "enter select", "←→ engine", "/ find", "esc back")), "\n")
}

// editorSession returns to the shell after one save or cancellation.
// The CLI syncs synchronously once it has control of the terminal again.
type editorSession struct {
	a    *app
	form overlay
	err  error
}

// RunEditor edits a command, pool or shared connection in the shell.
func RunEditor(cfg *config.Config, d *Draft) (string, error) {
	a := newApp(cfg)
	var form overlay = newFormOverlay(d)
	if !d.IsNew() {
		name := d.Orig()
		if p, ok := cfg.Providers[name]; !ok {
			if _, exists := cfg.Accounts[name]; !exists {
				return "", errors.New("unknown connection")
			}
			form = newConnectionForm(name)
		} else if p.IsPool() {
			form = newPoolEditorOverlay(cfg, name, p.Kind)
		}
	}
	s := &editorSession{a: a, form: form}
	if _, err := tea.NewProgram(s).Run(); err != nil {
		return "", err
	}
	if s.err != nil {
		return "", s.err
	}
	if a.savedName == "" {
		return "", errors.New("cancelled")
	}
	return a.savedName, nil
}
func (s *editorSession) Init() tea.Cmd { return s.a.open(s.form) }
func (s *editorSession) View() string  { return s.a.View() }
func (s *editorSession) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := s.a.Update(msg)
	if s.a.overlay != nil {
		return s, cmd
	}
	s.a.quitting = true
	if s.a.savedName == "" && cmd != nil {
		// End-of-form notifications can include a sign-in or directory error.
		if f, ok := cmd().(flashMsg); ok && f.err {
			s.err = errors.New(f.text)
		}
	}
	return s, tea.Quit
}
