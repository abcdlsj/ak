package config

import (
	"cmp"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/abcdlsj/ak/internal/vendor"
)

// Account is one subscription or key at a vendor: the credentials, kept once
// and shared by every provider that names it. A provider on an account takes
// its endpoint from the vendor for its engine, so one sign-in serves claude,
// codex and pi alike, and its balance is one balance.
type Account struct {
	Vendor  string `toml:"vendor"`
	Display string `toml:"display,omitempty"`
	// User is who signed in, as the vendor names them, for display.
	User string `toml:"user,omitempty"`
	// Model is the model this account's plan serves, when the vendor's own
	// default is not what the plan has: a plan that lists one model and
	// refuses the rest is stated once here rather than in every provider on
	// the account. A provider naming a model of its own keeps it.
	Model string `toml:"model,omitempty"`
	// Endpoints overrides the vendor by protocol for this connection only.
	Endpoints    map[string]string `toml:"endpoints,omitempty"`
	Quota        string            `toml:"quota,omitempty"`
	QuotaBaseURL string            `toml:"quota_base_url,omitempty"`
	// QuotaKey lives only in auth.json. It is never inherited by a launch.
	QuotaKey string `toml:"-" json:"-"`
	// APIKey is the plaintext key, kept in auth.json like a provider's.
	APIKey    string `toml:"-"`
	APIKeyRef string `toml:"api_key_ref,omitempty"`
	// Secrets are further credentials a sign-in handed out, such as a
	// control-plane key, read only by the balance query as {{var.NAME}}.
	// They live in auth.json and never reach an engine.
	Secrets map[string]string `toml:"-"`
}

// SetKey stores a key or a key reference, clearing the other.
func (a *Account) SetKey(v string) {
	if IsKeyRef(v) {
		a.APIKey, a.APIKeyRef = "", v
	} else {
		a.APIKey, a.APIKeyRef = v, ""
	}
}

// HasKey reports whether the account can authenticate.
func (a Account) HasKey() bool { return a.APIKey != "" || a.APIKeyRef != "" }

// AccountNames returns the sorted account names.
func (c *Config) AccountNames() []string { return slices.Sorted(maps.Keys(c.Accounts)) }

// UsersOf lists, sorted, the providers on an account.
func (c *Config) UsersOf(account string) []string {
	var out []string
	for _, n := range c.Names() {
		if c.Providers[n].Account == account {
			out = append(out, n)
		}
	}
	return out
}

// Vendor returns the vendor of a provider's account, if it has one.
func (c *Config) Vendor(p Provider) (vendor.Vendor, bool) {
	if p.Account == "" {
		return vendor.Vendor{}, false
	}
	a := c.Accounts[p.Account]
	v, ok := vendor.Lookup(a.Vendor)
	if !ok || len(a.Endpoints) == 0 {
		return v, ok
	}
	// The registry shares maps and slices between accounts.
	v.Endpoints = slices.Clone(v.Endpoints)
	v.Engines = maps.Clone(v.Engines)
	for i, e := range v.Endpoints {
		if u := a.Endpoints[e.Protocol]; u != "" {
			v.Endpoints[i].BaseURL = u
		}
	}
	for k, e := range v.Engines {
		if u := a.Endpoints[e.Protocol]; u != "" {
			e.BaseURL = u
			v.Engines[k] = e
		}
	}
	return v, true
}

// inherited pairs each provider field an endpoint can set with the
// endpoint's value. Resolve and Stored walk it in opposite directions, so
// the two always agree on what an account provides. A model the account
// names is what its plan serves, and it wins over the endpoint's default.
func inherited(p *Provider, e vendor.Endpoint, accountModel string) []struct {
	field *string
	value string
} {
	return []struct {
		field *string
		value string
	}{
		{&p.BaseURL, e.BaseURL}, {&p.Model, cmp.Or(accountModel, e.Model)},
		{&p.Haiku, e.Haiku}, {&p.Sonnet, e.Sonnet}, {&p.Opus, e.Opus}, {&p.KeyField, e.KeyField},
		{&p.WireAPI, e.WireAPI}, {&p.PiAPI, e.PiAPI},
	}
}

// Resolve fills every provider on an account with what the account gives
// it: the key and secrets always, and each endpoint field the provider
// leaves unset. It is idempotent; Load runs it, and so must anything that
// changes providers or accounts before validating them.
func (c *Config) Resolve() {
	for name, p := range c.Providers {
		c.Providers[name] = c.resolve(p)
	}
	// A member that names an account becomes a provider of that account, and
	// a route naming a provider follows that provider: both after the
	// providers are what their accounts make them.
	c.expandMembers()
	c.expandRoutes()
}

func (c *Config) resolve(p Provider) Provider { return c.resolveOn(p, "") }

// resolveOn fills p from its account, taking the endpoint of protocol when one
// is named and otherwise the one its kind asks the vendor for.
func (c *Config) resolveOn(p Provider, protocol string) Provider {
	if p.Account == "" {
		return p
	}
	a := c.Accounts[p.Account]
	p.APIKey, p.APIKeyRef, p.AuthKey, p.Secrets = a.APIKey, a.APIKeyRef, "", a.Secrets
	v, _ := c.Vendor(p)
	p.Quota = cmp.Or(p.Quota, a.Quota, v.Quota)
	var (
		e  vendor.Endpoint
		ok bool
	)
	if protocol != "" {
		e, ok = v.EndpointFor(protocol)
	} else {
		e, ok = v.Endpoint(string(p.Kind))
	}
	if !ok {
		return p
	}
	for _, f := range inherited(&p, e, a.Model) {
		if *f.field == "" {
			*f.field = f.value
		}
	}
	// The engines name the protocols their own way; an endpoint says the
	// protocol once and every engine reads it, rather than each vendor
	// repeating wire_api and pi_api alongside it.
	p.WireAPI = cmp.Or(p.WireAPI, wireOfProtocol(e.Protocol))
	p.PiAPI = cmp.Or(p.PiAPI, piAPIOfProtocol(e.Protocol))
	p.PiAuthHeader = p.PiAuthHeader || e.PiAuthHeader
	if len(e.Env) > 0 {
		env := maps.Clone(e.Env)
		maps.Copy(env, p.Env)
		p.Env = env
	}
	return p
}

// wireOfProtocol is codex's name for a protocol, and the empty string for one
// codex cannot speak through its wire_api setting.
func wireOfProtocol(protocol string) string {
	switch protocol {
	case vendor.ProtocolResponses:
		return "responses"
	case vendor.ProtocolChat:
		return "chat"
	}
	return ""
}

// piAPIOfProtocol is pi's name for a protocol.
func piAPIOfProtocol(protocol string) string {
	switch protocol {
	case vendor.ProtocolChat:
		return "openai-completions"
	case vendor.ProtocolResponses:
		return "openai-responses"
	case vendor.ProtocolAnthropic:
		return "anthropic-messages"
	}
	return ""
}

// AccountProvider is a provider on the account for its vendor's first
// engine, as the account alone gives it: enough to ask the balance of an
// account no provider runs on yet.
func (c *Config) AccountProvider(name string) (Provider, bool) {
	v, ok := vendor.Lookup(c.Accounts[name].Vendor)
	if !ok || len(v.Kinds()) == 0 {
		return Provider{}, false
	}
	return c.resolve(Provider{Kind: Kind(v.Kinds()[0]), Account: name}), true
}

// QuotaProvider is the billing identity. A relay may issue its own launch
// key while the original account still owns the plan. Never infer permission
// to send a relay key to an unused vendor host from a stale preset.
func (c *Config) QuotaProvider(name string) (Provider, bool) {
	p, ok := c.AccountProvider(name)
	if !ok {
		return Provider{}, false
	}
	a := c.Accounts[name]
	if a.QuotaBaseURL != "" {
		p.BaseURL = a.QuotaBaseURL
	}
	if a.QuotaKey != "" {
		p.APIKey, p.APIKeyRef = a.QuotaKey, ""
	} else if a.QuotaBaseURL == "" && p.Quota != "off" {
		users := c.UsersOf(name)
		if len(users) > 0 && !slices.ContainsFunc(users, func(n string) bool {
			other := c.Providers[n]
			// A vendor can legitimately use separate origins for different engines.
			return c.Stored(other).BaseURL == "" || sameOrigin(other.BaseURL, p.BaseURL)
		}) {
			p.QuotaIssue = "quota host differs from launch · set Quota key or Quota base"
		}
	}
	return p, true
}

func sameOrigin(x, y string) bool {
	a, e := url.Parse(x)
	b, f := url.Parse(y)
	return e == nil && f == nil && a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host)
}

// ForQuota keeps pool reads consistent with the account's balance in the CLI.
func (c *Config) ForQuota(p Provider) Provider {
	if p.Account != "" && p.QuotaCmd == "" {
		if q, ok := c.QuotaProvider(p.Account); ok {
			return q
		}
	}
	return p
}

// Stored is p as providers.toml keeps it: for a provider on an account,
// without the credentials and without each field equal to what the
// account gives, so only the provider's own overrides are written. Any
// other provider is returned unchanged.
func (c *Config) Stored(p Provider) Provider {
	if p.Account == "" {
		return p
	}
	p.APIKey, p.APIKeyRef, p.AuthKey, p.Secrets = "", "", "", nil
	v, _ := c.Vendor(p)
	if p.Quota == cmp.Or(c.Accounts[p.Account].Quota, v.Quota) {
		p.Quota = ""
	}
	e, ok := v.Endpoint(string(p.Kind))
	if !ok {
		return p
	}
	for _, f := range inherited(&p, e, c.Accounts[p.Account].Model) {
		if *f.field == f.value {
			*f.field = ""
		}
	}
	// The engine settings resolveOn derives from the protocol are not the
	// provider's either.
	if p.WireAPI == wireOfProtocol(e.Protocol) {
		p.WireAPI = ""
	}
	if p.PiAPI == piAPIOfProtocol(e.Protocol) {
		p.PiAPI = ""
	}
	if e.PiAuthHeader {
		p.PiAuthHeader = false
	}
	if len(p.Env) > 0 && len(e.Env) > 0 {
		env := maps.Clone(p.Env)
		maps.DeleteFunc(env, func(k, v string) bool { return e.Env[k] == v })
		p.Env = env
	}
	if len(p.Env) == 0 {
		p.Env = nil
	}
	return p
}

// An account's key is kept in auth.json under accountEntry, each secret
// under accountEntry + ":" + its name. The colon cannot appear in a
// provider's name, so neither can collide with a provider's own entry.
const accountPrefix = "account:"

func accountEntry(name string) string { return accountPrefix + name }

// readAccountAuth takes each account's key and secrets out of auth.json.
func (c *Config) readAccountAuth(auth map[string]string) {
	for name, a := range c.Accounts {
		entry := accountEntry(name)
		a.APIKey = auth[entry]
		a.QuotaKey = auth["quota:"+name]
		a.Secrets = nil
		for k, v := range auth {
			if s, ok := strings.CutPrefix(k, entry+":"); ok && s != "" {
				if a.Secrets == nil {
					a.Secrets = map[string]string{}
				}
				a.Secrets[s] = v
			}
		}
		c.Accounts[name] = a
	}
}

// writeAccountAuth adds every account's key and secrets to auth.
func (c *Config) writeAccountAuth(auth map[string]string) {
	for name, a := range c.Accounts {
		entry := accountEntry(name)
		if a.QuotaKey != "" {
			auth["quota:"+name] = a.QuotaKey
		}
		if a.APIKey != "" {
			auth[entry] = a.APIKey
		}
		for k, v := range a.Secrets {
			auth[entry+":"+k] = v
		}
	}
}
