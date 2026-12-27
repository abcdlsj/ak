package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/abcdlsj/ak/internal/vendor"
)

// nameRe constrains provider names so they are safe as a command name suffix.
var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// Reserved holds ak's own subcommand names. A provider must not claim one,
// otherwise `ak <name>` becomes ambiguous. The cli registers its command tree
// with Reserve; listed here are the names cobra adds on its own, and run and
// pick, kept free for ak's use.
var Reserved = map[string]bool{
	"help": true, "completion": true, "run": true, "pick": true,
	// native is the bind target that keeps the engine's own command.
	"native": true,
}

// Reserve adds command names to Reserved.
func Reserve(names ...string) {
	for _, n := range names {
		Reserved[n] = true
	}
}

// ValidateName validates a provider name.
func ValidateName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid provider name %q: only lowercase letters, digits, dots, underscores and hyphens are allowed, and it must start with a letter or digit", name)
	}
	if Reserved[name] {
		return fmt.Errorf("provider name %q collides with an ak subcommand", name)
	}
	return nil
}

// Validate validates the whole config.
func Validate(cfg *Config) error {
	if cfg.Settings.Prefix == "" {
		return fmt.Errorf("settings.prefix must not be empty")
	}
	if cfg.Settings.MaxInflight < 0 {
		return fmt.Errorf("settings.max_inflight must not be negative")
	}
	for _, name := range cfg.AccountNames() {
		if err := validateAccount(name, cfg.Accounts[name]); err != nil {
			return err
		}
	}
	for _, name := range cfg.Names() {
		if err := ValidateName(name); err != nil {
			return err
		}
		p := cfg.Providers[name]
		if err := validateProvider(cfg, name, p); err != nil {
			return err
		}
	}
	if err := validateCommandNames(cfg); err != nil {
		return err
	}
	return validateService(cfg)
}

// ValidateDefaults checks the defaults in settings. It is kept out of
// Validate so a default left pointing at nothing does not stop every
// command, including the ones that fix it; the command that would use it
// reports it, and so does doctor.
func ValidateDefaults(cfg *Config) []error {
	var errs []error
	if d := cfg.Settings.Default; d != "" {
		if _, ok := cfg.Providers[d]; !ok {
			errs = append(errs, fmt.Errorf("settings.default points at unknown provider %q", d))
		}
	}
	for _, k := range Kinds {
		if t := cfg.Settings.EngineDefault(k); t != "" {
			if err := ValidateTarget(cfg, k, t); err != nil {
				errs = append(errs, fmt.Errorf("settings.default_%s: %w", k, err))
			}
		}
	}
	return errs
}

// ValidateTarget checks that target, a provider[:variant], names a provider
// of kind k and, when given, one of its variants.
func ValidateTarget(cfg *Config, k Kind, target string) error {
	name, variant, explicit := strings.Cut(target, ":")
	if name == "" || explicit && variant == "" {
		return fmt.Errorf("invalid target %q; use <provider> or <provider>:<variant>", target)
	}
	p, ok := cfg.Providers[name]
	if !ok {
		return fmt.Errorf("provider %q does not exist", name)
	}
	if p.Kind != k {
		return fmt.Errorf("provider %q runs %s, not %s", name, p.Kind, k)
	}
	if variant != "" && !validVariant(p, variant) {
		return fmt.Errorf("provider %q has no variant %q", name, variant)
	}
	return nil
}

// validateCommandNames rejects a standalone variant command that would share
// its name with another provider's command: ak-foo-bar is both provider
// foo's variant bar and provider foo-bar.
func validateCommandNames(cfg *Config) error {
	owner := map[string]string{}
	for _, name := range cfg.Names() {
		owner[name] = "provider " + name
	}
	for _, name := range cfg.Names() {
		for v, variant := range cfg.Providers[name].Variants {
			if !variant.Shim {
				continue
			}
			cmd := name + "-" + v
			if o, taken := owner[cmd]; taken {
				return fmt.Errorf("provider %q variant %q would generate %s%s, already used by %s",
					name, v, cfg.Settings.Prefix, cmd, o)
			}
			owner[cmd] = fmt.Sprintf("provider %s variant %s", name, v)
		}
	}
	return nil
}

func validateProvider(cfg *Config, name string, p Provider) error {
	if p.MaxConcurrency < 0 {
		return fmt.Errorf("provider %q has negative max_concurrency", name)
	}
	if p.ContextWindow < 0 {
		return fmt.Errorf("provider %q has negative context_window", name)
	}
	if p.MaxTokens < 0 {
		return fmt.Errorf("provider %q has negative max_tokens", name)
	}
	if p.ContextWindow > 0 && p.MaxTokens > p.ContextWindow {
		return fmt.Errorf("provider %q has max_tokens %d above its context_window %d, so no reply could fit",
			name, p.MaxTokens, p.ContextWindow)
	}
	switch p.Kind {
	case KindClaude, KindCodex, KindPi, KindAntigravity:
	case "":
		return fmt.Errorf("provider %q is missing kind (claude, codex, pi or antigravity)", name)
	default:
		return fmt.Errorf("provider %q has invalid kind %q; must be claude, codex, pi or antigravity", name, p.Kind)
	}
	if err := validateEnv(name, p); err != nil {
		return err
	}
	if err := validateOnAccount(cfg, name, p); err != nil {
		return err
	}
	if err := validateIsolation(name, p); err != nil {
		return err
	}
	if p.Kind == KindCodex {
		if err := validateCodex(name, p); err != nil {
			return err
		}
	}
	if p.Kind == KindAntigravity {
		if err := validateAntigravity(name, p); err != nil {
			return err
		}
	}
	if p.IsPool() {
		if err := validateQuota(name, p.Quota); err != nil {
			return err
		}
		// A pi pool is registered in models.json like any other pi provider,
		// so its pi_api must be valid too.
		if p.Kind == KindPi {
			if err := validatePi(name, p); err != nil {
				return err
			}
		}
		return validatePool(cfg, name, p)
	}
	if p.BaseURL == "" && !p.UsesEngineLogin() {
		return fmt.Errorf("provider %q is missing base_url", name)
	}
	if p.UsesEngineLogin() && p.Kind != KindAntigravity && (p.APIKey != "" || p.APIKeyRef != "") {
		return fmt.Errorf("provider %q sets a key with no base_url; set base_url for an API key, or omit the key so %s signs in itself", name, p.Kind)
	}
	if p.APIKey != "" && p.APIKeyRef != "" {
		return fmt.Errorf("provider %q sets both api_key and api_key_ref; only one is allowed", name)
	}
	if p.Kind == KindClaude {
		switch p.KeyField {
		case "", "auth_token", "api_key":
		default:
			return fmt.Errorf("provider %q has invalid key_field %q; must be auth_token or api_key", name, p.KeyField)
		}
	}
	if p.Kind == KindPi {
		if err := validatePi(name, p); err != nil {
			return err
		}
	}
	if err := validateQuota(name, p.Quota); err != nil {
		return err
	}
	return validateVariants(name, p)
}

// ValidateAccountName validates an account name; it follows a provider
// name's rules but claims no command.
func ValidateAccountName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid account name %q: only lowercase letters, digits, dots, underscores and hyphens are allowed, and it must start with a letter or digit", name)
	}
	return nil
}

// ValidEndpoint accepts an HTTP API base without embedded credentials.
func ValidEndpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func validateAccount(name string, a Account) error {
	if err := ValidateAccountName(name); err != nil {
		return err
	}
	v, ok := vendor.Lookup(a.Vendor)
	if !ok {
		return fmt.Errorf("account %q has unknown vendor %q; `ak preset list` lists them", name, a.Vendor)
	}
	for proto, base := range a.Endpoints {
		if _, ok := v.EndpointFor(proto); !ok || !ValidEndpoint(base) {
			return fmt.Errorf("account %q has an invalid %s endpoint", name, proto)
		}
	}
	if a.QuotaBaseURL != "" && !ValidEndpoint(a.QuotaBaseURL) {
		return fmt.Errorf("account %q has an invalid quota base URL", name)
	}
	if err := validateQuota(name, a.Quota); err != nil {
		return err
	}
	if a.APIKey != "" && a.APIKeyRef != "" {
		return fmt.Errorf("account %q sets both a key and api_key_ref; only one is allowed", name)
	}
	return nil
}

// validateOnAccount checks a provider's account exists and its vendor serves
// the provider's engine. A pool routes over its members' accounts and has
// none of its own.
func validateOnAccount(cfg *Config, name string, p Provider) error {
	if p.Account == "" {
		return nil
	}
	if p.IsPool() {
		return fmt.Errorf("pool %q names account %q; a pool runs on its members' accounts", name, p.Account)
	}
	a, ok := cfg.Accounts[p.Account]
	if !ok {
		return fmt.Errorf("provider %q names unknown account %q", name, p.Account)
	}
	v, _ := vendor.Lookup(a.Vendor)
	if _, ok := v.Endpoint(string(p.Kind)); !ok {
		return fmt.Errorf("provider %q runs %s, which account %q's vendor %s does not serve (it serves %s)",
			name, p.Kind, p.Account, v.Name, strings.Join(v.Kinds(), ", "))
	}
	if p.PiProvider != "" {
		return fmt.Errorf("provider %q sets both account and pi_provider; pick one", name)
	}
	return nil
}

// validateAntigravity rejects what agy cannot honour. It takes no API key and
// cannot be pointed at another endpoint, so the fields that would express
// either are a mistake worth reporting instead of ignoring: the launch would
// look configured while still signing in through the directory's own account.
func validateAntigravity(name string, p Provider) error {
	switch {
	case p.IsPool() && p.GeminiDir != "":
		return fmt.Errorf("antigravity pool %q sets gemini_dir; a pool picks one of its members' directories", name)
	case p.BaseURL != "":
		return fmt.Errorf("provider %q sets base_url, which agy ignores; put the account in gemini_dir and sign in with agy", name)
	case p.APIKey != "" || p.APIKeyRef != "":
		return fmt.Errorf("provider %q sets a key, which agy does not use; agy keeps its own credential in gemini_dir", name)
	case p.Account != "":
		return fmt.Errorf("provider %q sets account, which antigravity does not use; each provider is its own agy account", name)
	case p.KeyField != "", p.WireAPI != "", p.Reasoning != "", p.ModelCatalog != "", p.ProviderID != "":
		return fmt.Errorf("provider %q sets a claude or codex field that antigravity does not use", name)
	case p.PiProvider != "", p.PiAPI != "", p.PiAuthHeader:
		return fmt.Errorf("provider %q sets a pi field that antigravity does not use", name)
	case p.Haiku != "", p.Sonnet != "", p.Opus != "":
		return fmt.Errorf("provider %q sets a claude model tier that antigravity does not use; set model instead", name)
	}
	return nil
}

func validateCodex(name string, p Provider) error {
	switch p.WireAPI {
	case "", "responses", "chat":
	default:
		return fmt.Errorf("provider %q has invalid wire_api %q; must be responses or chat", name, p.WireAPI)
	}
	if r := p.Reasoning; r != "" && !validReasoning[r] {
		return fmt.Errorf("provider %q has invalid reasoning %q", name, r)
	}
	return nil
}

// envKeyRe is a shell variable name: anything else would break, or inject
// into, the generated command.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validateEnv(name string, p Provider) error {
	for k := range p.Env {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("provider %q has invalid env name %q; use letters, digits and _", name, k)
		}
	}
	for k := range p.QuotaVars {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("provider %q has invalid quota_vars name %q; use letters, digits and _", name, k)
		}
	}
	for v, variant := range p.Variants {
		for k := range variant.Env {
			if !envKeyRe.MatchString(k) {
				return fmt.Errorf("provider %q variant %q has invalid env name %q; use letters, digits and _", name, v, k)
			}
		}
	}
	return nil
}

// ClaudeRoutingKeys are the environment variables that pick claude's
// endpoint, key and models. Claude applies a settings file's env over the
// process environment, so any of these in a settings env silently overrides
// what an ak command sets.
var ClaudeRoutingKeys = []string{
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_AUTH_TOKEN",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_FABLE_MODEL",
	"ANTHROPIC_SMALL_FAST_MODEL",
	// The two numbers ak hands over for a model claude has no metadata for
	// (the provider's context_window and max_tokens).
	"CLAUDE_CODE_MAX_CONTEXT_TOKENS",
	"CLAUDE_CODE_MAX_OUTPUT_TOKENS",
}

// validateIsolation checks each engine's isolation fields are its own, and
// that the settings layer can be passed to claude as JSON.
func validateIsolation(name string, p Provider) error {
	if p.ConfigDir != "" && p.Kind != KindClaude {
		return fmt.Errorf("provider %q sets config_dir, which only applies to claude (codex uses codex_home, pi uses pi_dir, antigravity uses gemini_dir)", name)
	}
	if p.CodexHome != "" && p.Kind != KindCodex {
		return fmt.Errorf("provider %q sets codex_home, which only applies to codex (claude uses config_dir, pi uses pi_dir, antigravity uses gemini_dir)", name)
	}
	if p.PiDir != "" && p.Kind != KindPi {
		return fmt.Errorf("provider %q sets pi_dir, which only applies to pi (claude uses config_dir, codex uses codex_home, antigravity uses gemini_dir)", name)
	}
	if p.GeminiDir != "" && p.Kind != KindAntigravity {
		return fmt.Errorf("provider %q sets gemini_dir, which only applies to antigravity (claude uses config_dir, codex uses codex_home, pi uses pi_dir)", name)
	}
	if p.Kind == KindAntigravity && !p.IsPool() && p.GeminiDir == "" {
		// Without it agy falls back to ~/.gemini, which is the machine's real
		// installation: the launch would share its account and rewrite it.
		return fmt.Errorf("provider %q is missing gemini_dir", name)
	}
	if len(p.Settings) > 0 {
		if p.Kind != KindClaude {
			return fmt.Errorf("provider %q sets settings, which only applies to claude", name)
		}
		if _, err := json.Marshal(p.Settings); err != nil {
			return fmt.Errorf("provider %q settings cannot be passed to claude as JSON: %v", name, err)
		}
		// claude applies a settings env over the process environment, so a
		// routing key here would override the one the command sets.
		if env, ok := p.Settings["env"].(map[string]any); ok {
			for _, k := range ClaudeRoutingKeys {
				if _, set := env[k]; set {
					return fmt.Errorf("provider %q sets %s in settings.env, which would override its own endpoint; set it through the provider's fields or env instead", name, k)
				}
			}
		}
	}
	return nil
}

// quotaRe constrains a quota source id; unknown ids are caught with a
// clear message when the source is resolved, not here.
var quotaRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func validateQuota(name, q string) error {
	if q == "" || q == "off" {
		return nil
	}
	if !quotaRe.MatchString(q) {
		return fmt.Errorf("provider %q has invalid quota %q; use a source id or \"off\"", name, q)
	}
	return nil
}

// validatePool checks a routing pool: its members exist, share its kind,
// do not lead back to it and nest no deeper than MaxPoolDepth, and its
// strategy, tiers, reserve, prefer, routes and model mapping are valid.
func validatePool(cfg *Config, name string, p Provider) error {
	if len(p.Members) > 0 && len(p.Tiers) > 0 {
		return fmt.Errorf("pool %q sets both members and tiers; use one or the other", name)
	}
	if err := validateStrategy(name, p.Strategy); err != nil {
		return err
	}
	if err := validatePrefer(name, p.Prefer); err != nil {
		return err
	}
	if _, err := ParseReserve(p.Reserve); err != nil {
		return fmt.Errorf("pool %q: %w", name, err)
	}
	if err := poolDepth(cfg, name, nil); err != nil {
		return err
	}
	tiers := p.EffectiveTiers()
	seen := map[string]bool{}
	var hasNative, hasEndpoint bool
	validateMember := func(m string, allowDup bool) error {
		if m == name {
			return fmt.Errorf("pool %q lists itself as a member", name)
		}
		if !allowDup && seen[m] {
			return fmt.Errorf("pool %q lists member %q twice", name, m)
		}
		seen[m] = true
		mp, ok := cfg.Providers[m]
		if !ok {
			return fmt.Errorf("pool %q names unknown member %q: no provider, account, or account/model of that name", name, m)
		}
		if !mp.implicit && mp.Kind != p.Kind {
			return fmt.Errorf("pool %q is %s but member %q is %s; a pool's members must share its kind", name, p.Kind, m, mp.Kind)
		}
		if mp.implicit && mp.Account == "" {
			return fmt.Errorf("pool %q names %q, which resolves to no account", name, m)
		}
		if mp.Kind == KindPi && mp.PiProvider != "" && mp.PiDir == "" {
			return fmt.Errorf("pool %q names %q, which uses an existing pi provider without an isolated pi_dir", name, m)
		}
		if mp.IsPool() {
			if cfg.IsLaunchTimePool(m) {
				hasNative = true
			} else {
				hasEndpoint = true
			}
		} else if mp.UsesEngineLogin() {
			hasNative = true
		} else {
			hasEndpoint = true
		}
		return nil
	}
	for i, t := range tiers {
		if len(t.Members) == 0 {
			return fmt.Errorf("pool %q tier %d has no members", name, i+1)
		}
		if err := validateStrategy(name, t.Strategy); err != nil {
			return err
		}
		if err := validatePrefer(name, t.Prefer); err != nil {
			return err
		}
		if _, err := ParseReserve(t.Reserve); err != nil {
			return fmt.Errorf("pool %q tier %d: %w", name, i+1, err)
		}
		for _, m := range t.Members {
			if err := validateMember(m, false); err != nil {
				return err
			}
		}
	}
	for k, target := range p.Routes {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("pool %q has an empty route key", name)
		}
		if err := validateMember(target, true); err != nil {
			return err
		}
	}
	if hasNative && hasEndpoint {
		return fmt.Errorf("pool %q mixes native-login providers with API-endpoint providers; split them into separate pools", name)
	}
	for m := range p.MemberModels {
		if !seen[m] {
			return fmt.Errorf("pool %q maps a model for %q, which is not one of its members", name, m)
		}
	}
	// A pi pool is registered in models.json and needs a model for pi to pick.
	if p.Kind == KindPi && p.Model == "" && !hasNative {
		return fmt.Errorf("pi pool %q needs a model; set model to the name to request", name)
	}
	return validateVariants(name, p)
}

func validateStrategy(name, s string) error {
	switch s {
	case "", StrategyOrder, StrategyRotate, StrategyLeastUsed, StrategySmart:
		return nil
	default:
		return fmt.Errorf("provider %q has invalid strategy %q; must be order, rotate, least-used or smart", name, s)
	}
}

func validatePrefer(name, prefer string) error {
	switch prefer {
	case "", PreferSoonestReset, PreferMostLeft:
		return nil
	default:
		return fmt.Errorf("pool %q has invalid prefer %q; must be soonest-reset or most-left", name, prefer)
	}
}

// poolDepth rejects a pool whose members lead back to it, or that nests
// deeper than MaxPoolDepth.
func poolDepth(cfg *Config, name string, path []string) error {
	for _, n := range path {
		if n == name {
			return fmt.Errorf("pool %q leads back to itself: %s", path[0], strings.Join(append(path, name), " → "))
		}
	}
	p := cfg.Providers[name]
	if !p.IsPool() {
		return nil
	}
	path = append(path, name)
	if len(path) > MaxPoolDepth {
		return fmt.Errorf("pool %q nests deeper than %d: %s", path[0], MaxPoolDepth, strings.Join(path, " → "))
	}
	for _, m := range p.AllMembers() {
		if err := poolDepth(cfg, m, path); err != nil {
			return err
		}
	}
	for _, target := range p.Routes {
		if err := poolDepth(cfg, target, path); err != nil {
			return err
		}
	}
	return nil
}

func validateVariants(name string, p Provider) error {
	if p.DefaultVariant != "" && !validVariant(p, p.DefaultVariant) {
		return fmt.Errorf("provider %q has default_variant %q, which is not a %s variant", name, p.DefaultVariant, p.Kind)
	}
	for v := range p.Variants {
		if !nameRe.MatchString(v) {
			return fmt.Errorf("provider %q has invalid variant name %q", name, v)
		}
		switch {
		case p.Kind == KindClaude && implicitClaudeVariants[v]:
			return fmt.Errorf("provider %q variant %q collides with a built-in model tier variant", name, v)
		case p.Kind == KindCodex && validReasoning[v]:
			return fmt.Errorf("provider %q variant %q collides with a reasoning effort level", name, v)
		case p.Kind == KindPi && validThinking[v]:
			return fmt.Errorf("provider %q variant %q collides with a built-in thinking level", name, v)
		case p.Kind == KindAntigravity && validEffort[v]:
			return fmt.Errorf("provider %q variant %q collides with a built-in effort level", name, v)
		}
	}
	return nil
}

// validVariant reports whether v names a variant the provider's command
// recognises: a custom variant, or a built-in level or tier of its kind.
func validVariant(p Provider, v string) bool {
	if _, ok := p.Variants[v]; ok {
		return true
	}
	switch p.Kind {
	case KindClaude:
		return implicitClaudeVariants[v]
	case KindCodex:
		return validReasoning[v]
	case KindPi:
		return validThinking[v]
	case KindAntigravity:
		return validEffort[v]
	}
	return false
}

// validatePi checks a pi provider: its wire API, and that ak-managed ones name
// at least one model to register.
func validatePi(name string, p Provider) error {
	switch p.PiAPI {
	case "", "anthropic-messages", "openai-completions", "openai-responses":
	default:
		return fmt.Errorf("provider %q has invalid pi_api %q; must be anthropic-messages, openai-completions or openai-responses", name, p.PiAPI)
	}
	if p.UsesEngineLogin() {
		return nil
	}
	if p.Model == "" {
		for _, v := range p.Variants {
			if v.Model != "" {
				return nil
			}
		}
		return fmt.Errorf("provider %q is a pi provider with no model; set model (or pi_provider) so ak can register it", name)
	}
	return nil
}

// validReasoning lists codex's reasoning effort levels. They double as the
// implicit variants of a codex shim.
var validReasoning = map[string]bool{
	"minimal": true, "low": true, "medium": true, "high": true,
	"xhigh": true, "max": true,
}

// validThinking lists pi's thinking levels. They double as the implicit
// variants of a pi shim, each adding --thinking <level>.
var validThinking = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true,
}

// validEffort lists agy's --effort values. They double as the implicit
// variants of an antigravity shim, each adding --effort <level>. agy's scale
// starts at low; it has no minimal.
var validEffort = map[string]bool{
	"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
}

// implicitClaudeVariants lists the built-in model tier variants of a claude
// shim.
var implicitClaudeVariants = map[string]bool{
	"opus": true, "sonnet": true, "haiku": true,
}

// reasoningLevels and claudeTiers are the same sets in their natural order,
// weakest first, for anything shown to a person.
var (
	reasoningLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	claudeTiers     = []string{"opus", "sonnet", "haiku"}
	effortLevels    = []string{"low", "medium", "high", "xhigh", "max"}
)

// ReasoningLevels lists codex reasoning efforts, weakest first.
func ReasoningLevels() []string { return reasoningLevels }

// EffortLevels lists agy reasoning efforts, weakest first.
func EffortLevels() []string { return effortLevels }

// ThinkingLevels lists pi thinking levels, weakest first.
func ThinkingLevels() []string {
	return []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
}

// ValidThinking is exposed for shim rendering.
func ValidThinking() map[string]bool { return validThinking }

// ClaudeTiers lists the built-in claude model tiers.
func ClaudeTiers() []string { return claudeTiers }

// ValidReasoning is exposed for shim rendering.
func ValidReasoning() map[string]bool { return validReasoning }

// ImplicitClaudeVariants is exposed for shim rendering.
func ImplicitClaudeVariants() map[string]bool { return implicitClaudeVariants }
