package ui

import (
	"sort"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/vendor"
)

// Draft is the editable state of a provider, shared by `ak add`, `ak edit`
// and the TUI.
type Draft struct {
	Name      string
	Kind      string
	Display   string
	BaseURL   string
	Key       string // blank keeps the current key when editing
	Model     string
	Haiku     string
	Sonnet    string
	Opus      string
	KeyField  string
	WireAPI   string
	Reasoning string
	// DefaultVariant is a thinking/reasoning level or a model tier applied
	// when the provider launches without one; blank uses the engine default.
	DefaultVariant string
	PiProvider     string
	PiAPI          string
	PiAuth         bool
	// HomeDir is the engine's isolated directory (config_dir, codex_home,
	// pi_dir or gemini_dir).
	HomeDir  string
	Native   bool
	Quota    string
	QuotaCmd string
	// Members is the comma-separated member list of a pool; empty makes the
	// provider a normal upstream.
	Members  string
	Strategy string
	// Maps is a pool's per-member model as member=model pairs, comma
	// separated, so the members a pool was made of can each be asked for the
	// model that pool means by its own name.
	Maps string
	// Account is the account the provider runs on; blank for an endpoint of
	// its own.
	Account string

	// choice is what the pick step chose: an account, a vendor to sign in
	// to first, or neither for an endpoint of its own.
	choice string
	// defaults is what the account gives the provider, shown where the
	// provider leaves a field to it.
	defaults vendor.Endpoint
	existing bool
	// orig is the name being edited; Name may differ after a rename.
	orig string
	base config.Provider
}

// The pick step's choices are prefixed by what they name.
const (
	choiceAccount = "account:"
	choiceVendor  = "vendor:"
	choiceNative  = "native"
)

// NewDraft starts a draft for a new provider.
func NewDraft(name string) *Draft {
	return &Draft{Name: name, Kind: string(config.KindClaude), KeyField: "auth_token", WireAPI: "responses"}
}

// EditDraft starts a draft from an existing provider, as providers.toml
// keeps it: a field its account gives stays blank and keeps following the
// account.
func EditDraft(cfg *config.Config, name string) *Draft {
	full := cfg.Providers[name]
	p := cfg.Stored(full)
	d := &Draft{
		Name: name, Kind: string(p.Kind), Display: p.Display, BaseURL: p.BaseURL,
		Model: p.Model, Haiku: p.Haiku, Sonnet: p.Sonnet, Opus: p.Opus,
		KeyField: p.KeyField, WireAPI: p.WireAPI, Reasoning: p.Reasoning,
		DefaultVariant: p.DefaultVariant,
		PiProvider:     p.PiProvider, PiAPI: p.PiAPI, PiAuth: p.PiAuthHeader,
		HomeDir: p.HomeDir(),
		Native:  full.UsesEngineLogin() && !(full.Kind == config.KindPi && full.PiProvider != "" && full.PiDir == ""),
		Quota:   p.Quota, QuotaCmd: p.QuotaCmd,
		Members: strings.Join(p.Members, ", "), Strategy: p.Strategy,
		Maps:     joinMaps(p.MemberModels),
		Account:  p.Account,
		existing: true, orig: name, base: p,
	}
	d.defaults = endpointOf(cfg, p.Account, p.Kind)
	if d.KeyField == "" {
		d.KeyField = "auth_token"
	}
	if d.WireAPI == "" {
		d.WireAPI = "responses"
	}
	if p.APIKeyRef != "" {
		d.Key = p.APIKeyRef
	}
	return d
}

// endpointOf is what account gives an engine of kind, if anything.
func endpointOf(cfg *config.Config, account string, kind config.Kind) vendor.Endpoint {
	v, ok := cfg.Vendor(config.Provider{Account: account})
	if !ok {
		return vendor.Endpoint{}
	}
	e, _ := v.Endpoint(string(kind))
	return e
}

// Provider merges the draft over the provider it started from, so fields the
// form does not show (env, variants, pricing) survive an edit. It is in the
// stored form: a provider on an account leaves its endpoint to the account.
func (d *Draft) Provider() config.Provider {
	p := d.base
	p.Kind = config.Kind(d.Kind)
	p.Account = d.Account
	p.Display = strings.TrimSpace(d.Display)
	p.Model = strings.TrimSpace(d.Model)
	p.Haiku = strings.TrimSpace(d.Haiku)
	p.Sonnet = strings.TrimSpace(d.Sonnet)
	p.Opus = strings.TrimSpace(d.Opus)
	p.DefaultVariant = strings.TrimSpace(d.DefaultVariant)
	p.Reasoning = ""
	if p.Kind == config.KindCodex {
		p.Reasoning = d.Reasoning
	}
	if p.Account != "" {
		p.BaseURL = strings.TrimSpace(d.BaseURL)
		if h := strings.TrimSpace(d.HomeDir); h != "" {
			p.SetHomeDir(h)
		}
		return p
	}

	if d.Native || p.Kind == config.KindAntigravity {
		p.BaseURL, p.APIKey, p.APIKeyRef, p.AuthKey = "", "", "", ""
		p.Members, p.Strategy, p.MemberModels = nil, "", nil
		p.KeyField, p.WireAPI, p.PiAPI, p.PiAuthHeader = "", "", "", false
		p.Quota, p.QuotaCmd = "", ""
		if p.Kind == config.KindPi {
			p.PiProvider = strings.TrimSpace(d.PiProvider)
		} else {
			p.PiProvider = ""
		}
		p.SetHomeDir(strings.TrimSpace(d.HomeDir))
		return p
	}

	p.BaseURL = strings.TrimSpace(d.BaseURL)
	p.Quota = strings.TrimSpace(d.Quota)
	p.QuotaCmd = strings.TrimSpace(d.QuotaCmd)
	p.PiProvider = strings.TrimSpace(d.PiProvider)
	p.PiAPI = strings.TrimSpace(d.PiAPI)
	p.PiAuthHeader = d.PiAuth
	// Fields of the other engine are cleared, not carried along; a default
	// value is left unset.
	p.KeyField, p.WireAPI = "", ""
	p.SetHomeDir(strings.TrimSpace(d.HomeDir))
	switch p.Kind {
	case config.KindClaude:
		if d.KeyField != "auth_token" {
			p.KeyField = d.KeyField
		}
	case config.KindCodex:
		if d.WireAPI != "responses" {
			p.WireAPI = d.WireAPI
		}
	}
	// A blank key keeps whatever the provider had.
	if key := strings.TrimSpace(d.Key); key != "" {
		p.SetKey(key)
	}

	// A member list turns the provider into a pool. A pool has no upstream of
	// its own, so any endpoint typed in the form is dropped.
	members := splitMembers(d.Members)
	if len(members) > 0 {
		p.Members = members
		p.Strategy = strings.TrimSpace(d.Strategy)
		p.BaseURL = ""
		p.MemberModels = pruneToMembers(parseMaps(d.Maps), members)
		if len(p.MemberModels) > 0 {
			keep := map[string]bool{}
			for _, m := range members {
				keep[m] = true
			}
			kept := map[string]string{}
			for k, v := range p.MemberModels {
				if keep[k] {
					kept[k] = v
				}
			}
			p.MemberModels = kept
		}
	} else {
		p.Members = nil
		p.Strategy = ""
		p.MemberModels = nil
	}
	return p
}

// Finalize builds the provider for name, filling in the default isolated
// directory when a native-login or antigravity provider left it blank.
func (d *Draft) Finalize(name string) config.Provider {
	p := d.Provider()
	if (d.Native || p.Kind == config.KindAntigravity) && p.HomeDir() == "" {
		p.SetHomeDir(config.DefaultHomeDir(p.Kind, name))
	}
	return p
}

// splitMembers parses a comma-separated member list, dropping blanks.
func splitMembers(s string) []string {
	var out []string
	for _, m := range strings.Split(s, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}

// parseMaps reads member=model pairs, comma or space separated. A pair
// without a model removes that member's mapping.
func parseMaps(s string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		member, model, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		member, model = strings.TrimSpace(member), strings.TrimSpace(model)
		if member == "" {
			continue
		}
		if model == "" {
			delete(out, member)
			continue
		}
		out[member] = model
	}
	return out
}

// pruneToMembers keeps only the mappings of members the pool still has.
func pruneToMembers(m map[string]string, members []string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(members))
	for _, name := range members {
		keep[name] = true
	}
	out := map[string]string{}
	for member, model := range m {
		if keep[member] {
			out[member] = model
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// joinMaps renders a pool's mappings for the form, sorted by member.
func joinMaps(m map[string]string) string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+m[name])
	}
	return strings.Join(parts, ", ")
}

// Orig is the name the draft started from, empty for a new provider.
func (d *Draft) Orig() string { return d.orig }

// IsNew reports whether the draft adds a provider rather than editing one.
func (d *Draft) IsNew() bool { return !d.existing }

// SignInFirst is the vendor the pick step chose to sign in to before the
// form, if any.
func (d *Draft) SignInFirst() (vendor.Vendor, bool) {
	id, ok := strings.CutPrefix(d.choice, choiceVendor)
	if !ok {
		return vendor.Vendor{}, false
	}
	return vendor.Lookup(id)
}

// UseAccount puts the draft on an account, as the pick step or a sign-in
// chose. A blank name is the provider's own endpoint.
func (d *Draft) UseAccount(cfg *config.Config, name string) {
	d.choice, d.Account = "", name
	d.defaults = endpointOf(cfg, name, config.Kind(d.Kind))
}

// ApplyPick takes the pick step's choice of account or native sign-in; a
// vendor to sign in to is left for the caller (SignInFirst), who then calls
// UseAccount.
func (d *Draft) ApplyPick(cfg *config.Config) {
	if name, ok := strings.CutPrefix(d.choice, choiceAccount); ok {
		d.UseAccount(cfg, name)
		return
	}
	d.Native = d.choice == choiceNative || d.Kind == string(config.KindAntigravity)
}
