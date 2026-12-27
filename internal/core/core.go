// Package core holds the operations shared by the CLI and the TUI: loading
// and changing providers, syncing their commands, and checking their health.
package core

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/abcdlsj/ak/internal/bind"
	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/modelmeta"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/abcdlsj/ak/internal/provider"
	"github.com/abcdlsj/ak/internal/shim"
	"github.com/abcdlsj/ak/internal/usage"
)

// Load reads and validates the config.
func Load() (*config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if err := config.Validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Add validates and saves a new provider.
func Add(cfg *config.Config, name string, p config.Provider) error {
	if err := config.ValidateName(name); err != nil {
		return err
	}
	if _, exists := cfg.Providers[name]; exists {
		return fmt.Errorf("provider %q already exists, use `ak edit %s`", name, name)
	}
	return mutate(cfg, func(c *config.Config) { c.Providers[name] = p })
}

// Update validates and saves a change to an existing provider.
func Update(cfg *config.Config, name string, p config.Provider) error {
	if _, ok := cfg.Providers[name]; !ok {
		return fmt.Errorf("provider %q does not exist", name)
	}
	return mutate(cfg, func(c *config.Config) { c.Providers[name] = p })
}

// Remove deletes a provider, clearing the default if it pointed there. A
// provider that is a pool's only member cannot be removed until the pool is.
func Remove(cfg *config.Config, name string) error {
	if _, ok := cfg.Providers[name]; !ok {
		return fmt.Errorf("provider %q does not exist", name)
	}
	if pool, ok := onlyMemberOf(cfg, name); ok {
		return fmt.Errorf("provider %q is the only member of pool %q; remove the pool first", name, pool)
	}
	err := mutate(cfg, func(c *config.Config) {
		delete(c.Providers, name)
		if c.Settings.Default == name {
			c.Settings.Default = ""
		}
		for _, k := range config.Kinds {
			if f := c.Settings.EngineDefaultPtr(k); targetName(*f) == name {
				*f = ""
			}
		}
		dropMember(c, name)
	})
	if err != nil {
		return err
	}
	if s, err := bind.Default(); err == nil {
		if err := s.Drop(name); err != nil {
			return fmt.Errorf("drop the bindings of %s: %w", name, err)
		}
	}
	return nil
}

// targetName is the provider a provider[:variant] target names.
func targetName(target string) string {
	name, _, _ := strings.Cut(target, ":")
	return name
}

// SetEngineDefault sets what engine k's own command runs on where no binding
// applies: a provider[:variant] of that kind, or "" (or native) for the
// engine's own command.
func SetEngineDefault(cfg *config.Config, k config.Kind, target string) error {
	if target == bind.Native {
		target = ""
	}
	if target != "" {
		if err := config.ValidateTarget(cfg, k, target); err != nil {
			return err
		}
	}
	return mutate(cfg, func(c *config.Config) { *c.Settings.EngineDefaultPtr(k) = target })
}

// onlyMemberOf reports the pool that names provider as its only member.
func onlyMemberOf(cfg *config.Config, name string) (string, bool) {
	for _, poolName := range cfg.Names() {
		p := cfg.Providers[poolName]
		members := p.AllMembers()
		if p.IsPool() && len(members) == 1 && members[0] == name {
			return poolName, true
		}
	}
	return "", false
}

// dropMember removes a provider from every pool that lists it. The member
// slice and mapping are cloned before use: mutate shares them with the original
// config, so in-place edits would corrupt it if validation later rejects.
func dropMember(c *config.Config, name string) {
	for poolName, p := range c.Providers {
		if !p.IsPool() {
			continue
		}
		changed := false
		if containsMember(p.Members, name) {
			kept := make([]string, 0, len(p.Members))
			for _, m := range p.Members {
				if m != name {
					kept = append(kept, m)
				}
			}
			p.Members = kept
			changed = true
		}
		if len(p.Tiers) > 0 {
			tiers := make([]config.Tier, 0, len(p.Tiers))
			for _, t := range p.Tiers {
				if containsMember(t.Members, name) {
					kept := make([]string, 0, len(t.Members))
					for _, m := range t.Members {
						if m != name {
							kept = append(kept, m)
						}
					}
					t.Members = kept
					changed = true
				}
				if len(t.Members) > 0 {
					tiers = append(tiers, t)
				}
			}
			if changed {
				p.Tiers = tiers
			}
		}
		if len(p.Routes) > 0 {
			for k, v := range p.Routes {
				if v == name {
					p.Routes = cloneModels(p.Routes)
					delete(p.Routes, k)
					changed = true
				}
			}
		}
		if changed {
			p.MemberModels = cloneModels(p.MemberModels)
			delete(p.MemberModels, name)
			c.Providers[poolName] = p
		}
	}
}

// renameMember rewrites pool references when a member is renamed, cloning the
// slices and maps it touches for the same reason as dropMember.
func renameMember(c *config.Config, from, to string) {
	for poolName, p := range c.Providers {
		if !p.IsPool() {
			continue
		}
		changed := false
		if containsMember(p.Members, from) {
			ms := make([]string, len(p.Members))
			copy(ms, p.Members)
			for i := range ms {
				if ms[i] == from {
					ms[i] = to
				}
			}
			p.Members = ms
			changed = true
		}
		if len(p.Tiers) > 0 {
			tiers := make([]config.Tier, len(p.Tiers))
			copy(tiers, p.Tiers)
			tierChanged := false
			for ti, t := range tiers {
				if containsMember(t.Members, from) {
					ms := make([]string, len(t.Members))
					copy(ms, t.Members)
					for i := range ms {
						if ms[i] == from {
							ms[i] = to
						}
					}
					tiers[ti].Members = ms
					tierChanged = true
				}
			}
			if tierChanged {
				p.Tiers = tiers
				changed = true
			}
		}
		if len(p.Routes) > 0 {
			for k, v := range p.Routes {
				if v == from {
					p.Routes = cloneModels(p.Routes)
					p.Routes[k] = to
					changed = true
				}
			}
		}
		if v, ok := p.MemberModels[from]; ok {
			p.MemberModels = cloneModels(p.MemberModels)
			delete(p.MemberModels, from)
			p.MemberModels[to] = v
			changed = true
		}
		if changed {
			c.Providers[poolName] = p
		}
	}
}

func containsMember(members []string, name string) bool {
	for _, m := range members {
		if m == name {
			return true
		}
	}
	return false
}

func cloneModels(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Edit saves a change to a provider, renaming it when name differs from orig.
func Edit(cfg *config.Config, orig, name string, p config.Provider) error {
	return EditWithKey(cfg, orig, name, p, "")
}

// Rename moves a provider to a new name, and so its command to
// <prefix><to>; the next sync reclaims the old command. Usage history follows:
// a codex provider keeps its provider_id, and claude session records are
// rewritten to the new name.
func Rename(cfg *config.Config, from, to string) error {
	return EditWithKey(cfg, from, to, cfg.Providers[from], "")
}

// EditWithKey validates the command and any shared key replacement in one save.
func EditWithKey(cfg *config.Config, from, to string, p config.Provider, key string) error {
	if _, ok := cfg.Providers[from]; !ok {
		return fmt.Errorf("provider %q does not exist", from)
	}
	applyKey := func(c *config.Config) {
		if key != "" && p.Account != "" {
			a := c.Accounts[p.Account]
			if key != a.APIKey && key != a.APIKeyRef {
				a.SetKey(key)
				a.Secrets = nil
				c.Accounts[p.Account] = a
			}
		}
	}
	if from == to {
		return mutate(cfg, func(c *config.Config) { applyKey(c); c.Providers[from] = p })
	}
	if err := config.ValidateName(to); err != nil {
		return err
	}
	if _, exists := cfg.Providers[to]; exists {
		return fmt.Errorf("provider %q already exists", to)
	}
	if p.Kind == config.KindCodex {
		p.ProviderID = provider.CodexProviderID(from, p)
	}
	// Its own auth.json entry follows the name; Save rewrites it.
	if p.AuthKey == from && p.APIKey != "" {
		p.AuthKey = ""
	}
	err := mutate(cfg, func(c *config.Config) {
		applyKey(c)
		delete(c.Providers, from)
		c.Providers[to] = p
		if c.Settings.Default == from {
			c.Settings.Default = to
		}
		for _, k := range config.Kinds {
			if f := c.Settings.EngineDefaultPtr(k); targetName(*f) == from {
				*f = to + strings.TrimPrefix(*f, from)
			}
		}
		renameMember(c, from, to)
	})
	if err != nil {
		return err
	}
	if s, err := bind.Default(); err == nil {
		if err := s.Rename(from, to); err != nil {
			return fmt.Errorf("rename the bindings of %s: %w", from, err)
		}
	}
	return usage.RenameProvider(from, to)
}

// SetDefault marks a provider as the default; an empty name clears it.
func SetDefault(cfg *config.Config, name string) error {
	if _, ok := cfg.Providers[name]; name != "" && !ok {
		return fmt.Errorf("provider %q does not exist", name)
	}
	return mutate(cfg, func(c *config.Config) { c.Settings.Default = name })
}

// mutate applies a change to a copy, resolves, validates and saves it, and
// only then replaces cfg, so a rejected change leaves cfg untouched.
func mutate(cfg *config.Config, change func(*config.Config)) error {
	next := *cfg
	next.Providers = cloneMap(cfg.Providers)
	next.Accounts = cloneMap(cfg.Accounts)
	next.Service.Routes = cloneMap(cfg.Service.Routes)
	next.Service.Tokens = cloneMap(cfg.Service.Tokens)
	change(&next)
	next.Resolve()
	if err := config.Validate(&next); err != nil {
		return err
	}
	if err := config.Save(&next); err != nil {
		return err
	}
	*cfg = next
	return nil
}

// ChangeService applies a change to the [service] section, validated and
// saved like any other.
func ChangeService(cfg *config.Config, change func(*config.Service)) error {
	return mutate(cfg, func(c *config.Config) { change(&c.Service) })
}

// cloneMap copies m into a map that is never nil, so a change can add to it.
func cloneMap[M ~map[K]V, K comparable, V any](m M) M {
	out := make(M, len(m)+1)
	maps.Copy(out, m)
	return out
}

// NewSyncer builds the syncer every caller that generates artifacts uses.
func NewSyncer(cfg *config.Config) *shim.Syncer {
	return &shim.Syncer{Cfg: cfg}
}

// Sync regenerates every provider's commands.
func Sync(cfg *config.Config, dryRun bool) (shim.Report, error) {
	// The engines are told their model's window and reply limit out of the
	// cached models.dev catalog, and a launch never waits on the network for it,
	// so fill the cache here, where a fetch is expected. Failing to reach
	// models.dev is not this command's failure: an old catalog still answers,
	// and the hint says why the numbers may be missing.
	if !dryRun {
		if err := modelmeta.Refresh(); err != nil {
			out.Hint(os.Stdout, "models.dev unreachable, so the engines keep the model numbers ak already has")
		}
	}
	s := NewSyncer(cfg)
	s.DryRun = dryRun
	return s.Sync()
}

// CommandPath is where a provider's command lives.
func CommandPath(cfg *config.Config, name string) string {
	return filepath.Join(config.ExpandHome(cfg.Settings.BinDir), cfg.Settings.Prefix+name)
}

// Status is a provider's health, as far as can be told without a request.
type Status struct {
	// Drift means the command on disk does not match the config.
	Drift bool
	// NoKey means neither api_key nor api_key_ref is set.
	NoKey bool
	// NoEngine means the engine binary cannot be found.
	NoEngine bool
	// NeedsLogin means the engine signs in itself and its credential is
	// missing. Only antigravity providers get it: an agy provider holds no key,
	// so NoKey would be the wrong word for the same problem.
	NeedsLogin bool
}

// OK reports whether nothing is wrong.
func (s Status) OK() bool { return !s.Drift && !s.NoKey && !s.NoEngine && !s.NeedsLogin }

// Problems describes what is wrong, most urgent first.
func (s Status) Problems() []string {
	var out []string
	if s.NoEngine {
		out = append(out, "engine not found")
	}
	if s.NoKey {
		out = append(out, "no API key")
	}
	if s.NeedsLogin {
		out = append(out, "not signed in")
	}
	if s.Drift {
		out = append(out, "out of sync, run ak sync")
	}
	return out
}

// Statuses checks every provider. It only reads: drift comes from a dry-run
// sync, which defers api_key_ref lookups and so never prompts a keychain.
func Statuses(cfg *config.Config) map[string]Status {
	out := map[string]Status{}
	drift := map[string]bool{}
	if rep, err := Sync(cfg, true); err == nil {
		for _, r := range rep.Results {
			if r.Action == shim.ActionCreated || r.Action == shim.ActionUpdated {
				drift[r.Path] = true
			}
		}
	}
	engineFound := map[config.Kind]bool{}
	for _, eng := range provider.Engines() {
		engineFound[eng.Kind()] = findEngine(cfg, eng) != ""
	}
	for _, name := range cfg.Names() {
		p := cfg.Providers[name]
		out[name] = Status{
			Drift:      drift[CommandPath(cfg, name)],
			NoKey:      noKey(cfg, p),
			NoEngine:   !engineFound[p.Kind],
			NeedsLogin: needsLogin(cfg, p),
		}
	}
	return out
}

// QuickStatus is Statuses for one provider without the dry-run sync, so it
// never reports drift; cheap enough for shell completion.
func QuickStatus(cfg *config.Config, name string) Status {
	p := cfg.Providers[name]
	st := Status{NoKey: noKey(cfg, p), NeedsLogin: needsLogin(cfg, p)}
	if eng := provider.EngineFor(p.Kind); eng == nil || findEngine(cfg, eng) == "" {
		st.NoEngine = true
	}
	return st
}

// noKey reports whether a provider cannot authenticate. A pool holds no key of
// its own; it is missing one only when a member is.
func noKey(cfg *config.Config, p config.Provider) bool {
	if p.IsPool() {
		for _, m := range p.AllMembers() {
			if noKey(cfg, cfg.Providers[m]) {
				return true
			}
		}
		return false
	}
	// Native-login and existing-pi providers sign in through the engine itself.
	if p.UsesEngineLogin() || p.PiProvider != "" {
		return false
	}
	return p.APIKey == "" && p.APIKeyRef == ""
}

// needsLogin reports whether an engine that signs in itself has nothing to
// sign in with yet. An antigravity provider keeps its credential in its own
// gemini_dir, so its presence is the whole test; an antigravity pool needs
// login only when none of its members are signed in.
func needsLogin(cfg *config.Config, p config.Provider) bool {
	if p.Kind != config.KindAntigravity {
		return false
	}
	if p.IsPool() {
		return needsLoginPool(cfg, p, 0)
	}
	if p.GeminiDir == "" {
		return false
	}
	_, err := provider.ReadAntigravityToken(config.ExpandHome(p.GeminiDir))
	return err != nil
}

func needsLoginPool(cfg *config.Config, p config.Provider, depth int) bool {
	members := p.AllMembers()
	if depth > config.MaxPoolDepth || len(members) == 0 {
		return true
	}
	for _, m := range members {
		mp, ok := cfg.Providers[m]
		if !ok {
			continue
		}
		if mp.IsPool() {
			if !needsLoginPool(cfg, mp, depth+1) {
				return false
			}
			continue
		}
		if !needsLogin(cfg, mp) {
			return false
		}
	}
	return true
}

// findEngine returns the engine binary the commands would run, or "".
func findEngine(cfg *config.Config, eng provider.Engine) string {
	if c := eng.ConfiguredBin(cfg.Settings); c != "" {
		p := config.ExpandHome(c)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath(eng.BinName()); err == nil {
		return p
	}
	return ""
}
