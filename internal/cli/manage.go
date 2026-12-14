package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/launch"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/abcdlsj/ak/internal/provider"
	"github.com/abcdlsj/ak/internal/secrets"
	"github.com/abcdlsj/ak/internal/ui"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// providerFlag maps a command-line flag onto a provider field.
type providerFlag struct {
	name, def, usage string
	set              func(p *config.Provider, v string)
}

var providerFlags = []providerFlag{
	{"kind", "claude", "Engine: claude, codex, pi or antigravity (agy)", func(p *config.Provider, v string) {
		if k, ok := config.ParseKind(v); ok {
			p.Kind = k
		} else {
			p.Kind = config.Kind(v)
		}
	}},
	{"account", "", "Account to run on (`ak accounts`); its vendor gives the endpoint and its key is used", func(p *config.Provider, v string) { p.Account = v }},
	{"base-url", "", "API endpoint", func(p *config.Provider, v string) { p.BaseURL = v }},
	{"key", "", "API key, a reference (env:NAME, cmd:..., keychain:...), or - to read it from stdin, kept out of shell history", func(p *config.Provider, v string) { p.SetKey(v) }},
	{"model", "", "Primary model", func(p *config.Provider, v string) { p.Model = v }},
	{"haiku", "", "haiku-tier model (claude)", func(p *config.Provider, v string) { p.Haiku = v }},
	{"sonnet", "", "sonnet-tier model (claude)", func(p *config.Provider, v string) { p.Sonnet = v }},
	{"opus", "", "opus-tier model (claude)", func(p *config.Provider, v string) { p.Opus = v }},
	{"key-field", "", "claude auth variable: auth_token or api_key", func(p *config.Provider, v string) { p.KeyField = v }},
	{"wire-api", "", "codex wire API: responses or chat", func(p *config.Provider, v string) { p.WireAPI = v }},
	{"reasoning", "", "codex default reasoning effort", func(p *config.Provider, v string) { p.Reasoning = v }},
	{"default-variant", "", "Variant applied when launching without one: a thinking/reasoning level or a model tier", func(p *config.Provider, v string) { p.DefaultVariant = v }},
	{"pi-provider", "", "Existing pi provider id to use (skips models.json)", func(p *config.Provider, v string) { p.PiProvider = v }},
	{"pi-api", "", "pi wire API: anthropic-messages, openai-completions, openai-responses", func(p *config.Provider, v string) { p.PiAPI = v }},
	{"pi-auth-header", "", "Send the pi key as Authorization: Bearer (true)", func(p *config.Provider, v string) { p.PiAuthHeader = isTrueFlag(v) }},
	{"pi-dir", "", "Isolate pi's whole agent directory here (PI_CODING_AGENT_DIR)", func(p *config.Provider, v string) { p.PiDir = v }},
	{"config-dir", "", "Isolate claude's whole config here (CLAUDE_CONFIG_DIR)", func(p *config.Provider, v string) { p.ConfigDir = v }},
	{"codex-home", "", "Isolate codex's whole home here (CODEX_HOME)", func(p *config.Provider, v string) { p.CodexHome = v }},
	{"gemini-dir", "", "Isolate agy's whole environment here (--gemini_dir); one directory is one Antigravity account", func(p *config.Provider, v string) { p.GeminiDir = v }},
	{"display", "", "Name shown in listings", func(p *config.Provider, v string) { p.Display = v }},
	{"quota", "", "Balance source id (deepseek, kimi, zhipu, newapi, …), or off", func(p *config.Provider, v string) { p.Quota = v }},
	{"quota-cmd", "", "Shell command printing the balance as JSON or a number", func(p *config.Provider, v string) { p.QuotaCmd = v }},
}

func addProviderFlags(cmd *cobra.Command, withDefaults bool) {
	for _, f := range providerFlags {
		def := ""
		if withDefaults {
			def = f.def
		}
		cmd.Flags().String(f.name, def, f.usage)
	}
	cmd.Flags().Int("context-window", 0, "Context window in tokens (0 uses models.dev or the engine default)")
	cmd.Flags().Int("max-tokens", 0, "Maximum reply tokens (0 uses models.dev or the engine default)")
	registerProviderFlagCompletions(cmd)
}

func registerProviderFlagCompletions(cmd *cobra.Command) {
	_ = cmd.RegisterFlagCompletionFunc("kind", cobra.FixedCompletions([]string{"claude", "codex", "pi", "agy"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("wire-api", cobra.FixedCompletions([]string{"responses", "chat"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("pi-api", cobra.FixedCompletions([]string{"anthropic-messages", "openai-completions", "openai-responses"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("key-field", cobra.FixedCompletions([]string{"auth_token", "api_key"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("reasoning", cobra.FixedCompletions(config.ReasoningLevels(), cobra.ShellCompDirectiveNoFileComp))
}

func applyModelLimitFlags(cmd *cobra.Command, p *config.Provider, onlyChanged bool) (changed int) {
	if cmd.Flags().Changed("context-window") || !onlyChanged {
		if v, err := cmd.Flags().GetInt("context-window"); err == nil && (v > 0 || cmd.Flags().Changed("context-window")) {
			p.ContextWindow = v
			if cmd.Flags().Changed("context-window") {
				changed++
			}
		}
	}
	if cmd.Flags().Changed("max-tokens") || !onlyChanged {
		if v, err := cmd.Flags().GetInt("max-tokens"); err == nil && (v > 0 || cmd.Flags().Changed("max-tokens")) {
			p.MaxTokens = v
			if cmd.Flags().Changed("max-tokens") {
				changed++
			}
		}
	}
	return changed
}

// readKeyFlag replaces --key - with a key read from stdin: typed without echo
// on a terminal, or the first line of a pipe.
func readKeyFlag(cmd *cobra.Command) error {
	if v, _ := cmd.Flags().GetString("key"); v != "-" {
		return nil
	}
	key, err := readKey()
	if err != nil {
		return err
	}
	return cmd.Flags().Set("key", key)
}

// readKey reads a key from stdin: typed without echo on a terminal, or the
// first line of a pipe.
func readKey() (string, error) {
	var b []byte
	var err error
	if term.IsTerminal(os.Stdin.Fd()) {
		fmt.Fprint(os.Stderr, "API key: ")
		b, err = term.ReadPassword(os.Stdin.Fd())
		fmt.Fprintln(os.Stderr)
	} else {
		var line string
		line, err = bufio.NewReader(os.Stdin).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		b = []byte(line)
	}
	if err != nil {
		return "", fmt.Errorf("read key: %w", err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("no key read from stdin")
	}
	return key, nil
}

// applyProviderFlags sets fields from flags, except those named in skip;
// onlyChanged skips flags the user did not pass, so an edit leaves every
// other field alone.
func applyProviderFlags(cmd *cobra.Command, p *config.Provider, onlyChanged bool, skip ...string) (changed int) {
	for _, f := range providerFlags {
		if onlyChanged && !cmd.Flags().Changed(f.name) || slices.Contains(skip, f.name) {
			continue
		}
		v, _ := cmd.Flags().GetString(f.name)
		f.set(p, strings.TrimSpace(v))
		if cmd.Flags().Changed(f.name) {
			changed++
		}
	}
	return changed
}

// addPoolFlags adds the flags that turn a provider into a routing pool.
func addPoolFlags(cmd *cobra.Command) {
	cmd.Flags().StringArray("member", nil, "pool member provider name, or another pool (repeatable)")
	cmd.Flags().StringArray("tier", nil, "priority tier: m1,m2[:strategy[:reserve[:prefer]]] (repeatable)")
	cmd.Flags().String("strategy", "", "pool strategy: order, rotate, least-used or smart")
	cmd.Flags().String("reserve", "", "minimum remaining quota threshold to stay eligible (e.g. 10%)")
	cmd.Flags().String("prefer", "", "smart strategy preference: soonest-reset (default) or most-left")
	cmd.Flags().StringArray("route", nil, "per-model/tier route inside a pool: keyword=target (repeatable)")
	cmd.Flags().StringArray("map", nil, "pool model mapping member=model (repeatable)")
	_ = cmd.RegisterFlagCompletionFunc("member", func(cmd *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		used, _ := cmd.Flags().GetStringArray("member")
		return providerNames(used, toComplete), cobra.ShellCompDirectiveNoFileComp
	})
	_ = cmd.RegisterFlagCompletionFunc("strategy", cobra.FixedCompletions([]string{"order", "rotate", "least-used", "smart"}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("prefer", cobra.FixedCompletions([]string{"soonest-reset", "most-left"}, cobra.ShellCompDirectiveNoFileComp))
}

// addWriteFlags adds the flags `ak add` and `ak edit` share but that are not
// plain provider fields: the claude settings layer and a balance query's
// variables. Both commands write a provider, so both take them.
func addWriteFlags(cmd *cobra.Command) {
	cmd.Flags().String("settings", "", `claude settings layer as a JSON object, e.g. '{"effortLevel":"low"}'; '' clears it`)
	cmd.Flags().StringArray("quota-var", nil, "value only the balance query reads, name=value (repeatable; name= removes it)")
}

// applyWriteFlags applies every field `ak add` and `ak edit` can set beyond the
// plain provider flags, and counts what changed. onlyChanged leaves untouched
// fields alone, which is what an edit needs.
func applyWriteFlags(cmd *cobra.Command, p *config.Provider, onlyChanged bool) (changed int, err error) {
	changed = applyModelLimitFlags(cmd, p, onlyChanged)
	n, err := applyPoolFlags(cmd, p, onlyChanged)
	if err != nil {
		return changed, err
	}
	changed += n
	n, err = applySettingsFlag(cmd, p)
	if err != nil {
		return changed, err
	}
	changed += n
	n, err = applyQuotaVarFlag(cmd, p)
	if err != nil {
		return changed, err
	}
	return changed + n, nil
}

// applyPoolFlags sets the pool fields; onlyChanged skips flags the user did not
// pass, so an edit leaves every other field alone. Passing --member replaces
// the whole member list.
func applyPoolFlags(cmd *cobra.Command, p *config.Provider, onlyChanged bool) (changed int, err error) {
	if cmd.Flags().Changed("member") || !onlyChanged {
		v, _ := cmd.Flags().GetStringArray("member")
		p.Members = parseMemberList(v)
		if cmd.Flags().Changed("member") {
			p.Tiers = nil
			changed++
		}
	}
	if cmd.Flags().Changed("tier") || !onlyChanged {
		v, _ := cmd.Flags().GetStringArray("tier")
		if len(v) > 0 {
			var tiers []config.Tier
			for _, spec := range v {
				t, perr := parseTierSpec(spec, "", "", "")
				if perr != nil {
					return changed, perr
				}
				tiers = append(tiers, t)
			}
			p.Tiers = tiers
			p.Members = nil
		} else if cmd.Flags().Changed("tier") {
			p.Tiers = nil
		}
		if cmd.Flags().Changed("tier") {
			changed++
		}
	}
	if cmd.Flags().Changed("strategy") || !onlyChanged {
		p.Strategy, _ = cmd.Flags().GetString("strategy")
		if cmd.Flags().Changed("strategy") {
			changed++
		}
	}
	if cmd.Flags().Changed("reserve") || !onlyChanged {
		p.Reserve, _ = cmd.Flags().GetString("reserve")
		if cmd.Flags().Changed("reserve") {
			changed++
		}
	}
	if cmd.Flags().Changed("prefer") || !onlyChanged {
		p.Prefer, _ = cmd.Flags().GetString("prefer")
		if cmd.Flags().Changed("prefer") {
			changed++
		}
	}
	if cmd.Flags().Changed("route") || !onlyChanged {
		v, _ := cmd.Flags().GetStringArray("route")
		if len(v) > 0 || cmd.Flags().Changed("route") {
			rm, perr := parseMemberModels(v)
			if perr != nil {
				return changed, perr
			}
			p.Routes = rm
		}
		if cmd.Flags().Changed("route") {
			changed++
		}
	}
	if cmd.Flags().Changed("map") || !onlyChanged {
		v, _ := cmd.Flags().GetStringArray("map")
		m, perr := parseMemberModels(v)
		if perr != nil {
			return changed, perr
		}
		p.MemberModels = m
		if cmd.Flags().Changed("map") {
			changed++
		}
	}
	return changed, nil
}

// applyQuotaVarFlag merges --quota-var name=value pairs into quota_vars; an
// empty value removes that name.
func applyQuotaVarFlag(cmd *cobra.Command, p *config.Provider) (int, error) {
	if !cmd.Flags().Changed("quota-var") {
		return 0, nil
	}
	vals, _ := cmd.Flags().GetStringArray("quota-var")
	for _, kv := range vals {
		k, v, ok := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return 0, fmt.Errorf("--quota-var wants name=value, got %q", kv)
		}
		if v == "" {
			delete(p.QuotaVars, k)
			continue
		}
		if p.QuotaVars == nil {
			p.QuotaVars = map[string]string{}
		}
		p.QuotaVars[k] = v
	}
	if len(p.QuotaVars) == 0 {
		p.QuotaVars = nil
	}
	return 1, nil
}

// applySettingsFlag sets the claude settings layer from --settings, a JSON
// object; an empty value clears it.
func applySettingsFlag(cmd *cobra.Command, p *config.Provider) (int, error) {
	if !cmd.Flags().Changed("settings") {
		return 0, nil
	}
	v, _ := cmd.Flags().GetString("settings")
	if strings.TrimSpace(v) == "" {
		p.Settings = nil
		return 1, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(v), &m); err != nil {
		return 0, fmt.Errorf("--settings must be a JSON object: %w", err)
	}
	p.Settings = m
	return 1, nil
}

// parseMemberList trims and drops empty member names.
func parseMemberList(in []string) []string {
	var out []string
	for _, m := range in {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}

// parseMemberModels parses repeated member=model flags.
func parseMemberModels(in []string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, s := range in {
		m, model, ok := strings.Cut(s, "=")
		if !ok || strings.TrimSpace(m) == "" || strings.TrimSpace(model) == "" {
			return nil, fmt.Errorf("invalid --map %q, expected member=model", s)
		}
		out[strings.TrimSpace(m)] = strings.TrimSpace(model)
	}
	return out, nil
}

// isTrueFlag reports whether a string flag value means true.
func isTrueFlag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func newAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add [name]",
		Short: "Add a provider",
		Long: `Add a provider and generate its command immediately.

  ak add --account goat --kind claude            # on an account from ak login: commandcode-claude
  ak add kimi --vendor kimi-coding --key -       # makes account kimi-coding, types the key

A provider given no name is named <source>-<engine> after what it runs on:
its vendor (kimi, commandcode, dpsk), the provider pi knows, or its host.
  ak add kimi --kind claude --base-url https://api.moonshot.cn/anthropic --key sk-... --model kimi-k2.7-code
  ak add pool --kind claude --member kimi --member cpa --strategy rotate
  ak add        # with no --vendor, --account, --base-url or --member, opens a form`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := readKeyFlag(cmd); err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			var p config.Provider
			id, _ := cmd.Flags().GetString("vendor")
			account, _ := cmd.Flags().GetString("account")
			switch {
			case id != "":
				p, err = vendorProvider(cmd, cfg, id)
			case account != "":
				p, err = accountProvider(cmd, cfg, account)
			default:
				applyProviderFlags(cmd, &p, false)
			}
			if err != nil {
				return err
			}
			if _, err := applyWriteFlags(cmd, &p, false); err != nil {
				return err
			}
			native, _ := cmd.Flags().GetBool("native")
			// Open the interactive form when nothing tells ak what upstream or
			// engine sign-in the provider uses.
			if !native && !p.UsesEngineLogin() && p.BaseURL == "" && !p.IsPool() && p.Account == "" {
				d := ui.NewDraft(name)
				if cmd.Flags().Changed("kind") {
					d.Kind = string(p.Kind)
				}
				if err := runForm(cmd, d, cfg); err != nil {
					return err
				}
				name, p = d.Name, d.Provider()
				if d.Native {
					native = true
				}
			}
			if name, err = core.NameFor(cfg, name, p); err != nil {
				return err
			}
			if !p.IsPool() && (native || p.Kind == config.KindAntigravity) && p.HomeDir() == "" {
				p.SetHomeDir(config.DefaultHomeDir(p.Kind, name))
			}
			if err := core.Add(cfg, name, p); err != nil {
				return err
			}
			if dir := p.HomeDir(); dir != "" {
				if err := os.MkdirAll(config.ExpandHome(dir), 0o700); err != nil {
					return err
				}
			}
			out.Done(os.Stdout, "added %s (%s)", name, commandOf(cfg, name))
			if p.UsesEngineLogin() && p.PiProvider == "" {
				printNativeLoginHint(name, p)
			}
			return runSync(cfg, false)
		},
	}
	addProviderFlags(cmd, true)
	addPoolFlags(cmd)
	addWriteFlags(cmd)
	cmd.Flags().Bool("native", false, "Use the engine's own OAuth sign-in in an isolated directory (~/.local/share/ak/<engine>/<name>)")
	cmd.Flags().String("vendor", "", "Run on an account of this vendor (`ak vendor list`): --account, else one named after the vendor")
	cmd.Flags().SetNormalizeFunc(presetIsVendor)
	_ = cmd.RegisterFlagCompletionFunc("vendor", completeVendors)
	_ = cmd.RegisterFlagCompletionFunc("account", completeAccounts)
	return cmd
}

func newEditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "edit <name>",
		ValidArgsFunction: completeFirstProvider,
		Short:             "Change a provider",
		Long: `Change a provider and regenerate its command.

  ak edit kimi --model kimi-k3    # change only the given fields
  ak edit kimi                    # with no flags, opens a form`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := readKeyFlag(cmd); err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name := args[0]
			p, ok := cfg.Providers[name]
			if !ok {
				return fmt.Errorf("provider %q does not exist", name)
			}
			// Edit what providers.toml holds, so a field the account gives
			// keeps following the account.
			p = cfg.Stored(p)
			newName := name
			changed := applyProviderFlags(cmd, &p, true)
			if p.Account != "" && cmd.Flags().Changed("key") {
				return fmt.Errorf("%s runs on account %s, whose key it uses; change it with `ak login %s %s`",
					name, p.Account, cfg.Accounts[p.Account].Vendor, p.Account)
			}
			n, err := applyWriteFlags(cmd, &p, true)
			if err != nil {
				return err
			}
			changed += n
			if changed == 0 {
				d := ui.EditDraft(cfg, name)
				if err := runForm(cmd, d, cfg); err != nil {
					return err
				}
				newName = d.Name
				if strings.TrimSpace(newName) != "" {
					p = d.Finalize(newName)
				} else {
					p = d.Provider()
				}
			}
			if err := core.Edit(cfg, name, newName, p); err != nil {
				return err
			}
			if newName != name {
				out.Done(os.Stdout, "renamed %s to %s (%s)", name, newName, commandOf(cfg, newName))
			} else {
				out.Done(os.Stdout, "changed %s", name)
			}
			return runSync(cfg, false)
		},
	}
	addProviderFlags(cmd, false)
	addPoolFlags(cmd)
	addWriteFlags(cmd)
	_ = cmd.RegisterFlagCompletionFunc("account", completeAccounts)
	return cmd
}

// presetIsVendor keeps --preset, the flag's old name, working as --vendor.
func presetIsVendor(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	if name == "preset" {
		name = "vendor"
	}
	return pflag.NormalizedName(name)
}

// runForm runs the provider form; a new provider is first asked its engine
// and what it runs on, signing in first when that is a vendor.
func runForm(cmd *cobra.Command, d *ui.Draft, cfg *config.Config) error {
	if d.IsNew() {
		if err := runHuh(d.PickForm(cfg)); err != nil {
			return err
		}
		d.ApplyPick(cfg)
		if v, ok := d.SignInFirst(); ok {
			if err := signIn(cmd, cfg, v, v.ID, "", ""); err != nil {
				return err
			}
			d.UseAccount(cfg, v.ID)
		}
	}
	return runHuh(d.Form(cfg))
}

func runHuh(f *huh.Form) error {
	err := f.Run()
	if errors.Is(err, huh.ErrUserAborted) {
		return fmt.Errorf("cancelled")
	}
	return err
}

func newRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "rm <name>",
		ValidArgsFunction: completeFirstProvider,
		Aliases:           []string{"remove"},
		Short:             "Remove a provider and its generated commands",
		Args:              cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if err := core.Remove(cfg, args[0]); err != nil {
				return err
			}
			out.Done(os.Stdout, "removed %s", args[0])
			return runSync(cfg, false)
		},
	}
}

func newRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "rename <name> <new-name>",
		ValidArgsFunction: completeFirstProvider,
		Aliases:           []string{"mv"},
		Short:             "Rename a provider, and so its command",
		Long: `Rename a provider. Its command becomes ak-<new-name> and the old one is
removed; the default and usage history follow the new name.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if err := core.Rename(cfg, args[0], args[1]); err != nil {
				return err
			}
			out.Done(os.Stdout, "renamed %s to %s (%s)", args[0], args[1], commandOf(cfg, args[1]))
			return runSync(cfg, false)
		},
	}
}

func newDefaultCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "default [name] | default <engine> [provider[:variant]|native]",
		ValidArgsFunction: completeDefault,
		Short:             "Show or set the default provider, or what an engine's own command runs on",
		Long: `default with a provider sets the one the launcher opens on.

default <engine> <provider[:variant]> sets what claude, codex, pi or agy, typed
where no binding applies, runs on through the shell functions of ak init;
native puts the engine's own command back.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				if cfg.Settings.Default == "" {
					fmt.Println("No default provider set.")
				} else {
					fmt.Printf("default provider: %s\n", cfg.Settings.Default)
				}
				for _, k := range config.Kinds {
					if t := cfg.Settings.EngineDefault(k); t != "" {
						fmt.Printf("%s runs on: %s\n", k, t)
					}
				}
				return nil
			}
			// An engine name is an engine unless it is also a provider's name
			// and no target follows, which keeps `ak default <name>` as it was.
			if k, ok := parseKind(args[0]); ok {
				if _, isProvider := cfg.Providers[args[0]]; len(args) == 2 || !isProvider {
					if len(args) == 1 {
						t := cfg.Settings.EngineDefault(k)
						if t == "" {
							t = "native"
						}
						fmt.Printf("%s runs on: %s\n", k, t)
						return nil
					}
					if err := core.SetEngineDefault(cfg, k, args[1]); err != nil {
						return err
					}
					out.Done(os.Stdout, "%s now runs %s where nothing is bound", k, describeTarget(args[1]))
					return nil
				}
			}
			if len(args) == 2 {
				return fmt.Errorf("unknown engine %q; one of %s", args[0], kindList())
			}
			if err := core.SetDefault(cfg, args[0]); err != nil {
				return err
			}
			out.Done(os.Stdout, "default provider set to %s", args[0])
			return nil
		},
	}
}

// commandOf is the command a provider's name generates.
func commandOf(cfg *config.Config, name string) string {
	return cfg.Settings.Prefix + name
}

// newEnvCmd prints the environment a provider would inject, for debugging.
// This is the cheapest way to verify shim behaviour: the exact environment is
// visible without issuing a real request.
func newEnvCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "env <name>[:variant]",
		ValidArgsFunction: completeFirstTarget,
		Short:             "Print the environment a provider would inject",
		Args:              cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name, variant, err := launch.ParseTarget(args[0])
			if err != nil {
				return err
			}
			p, ok := cfg.Providers[name]
			if !ok {
				return fmt.Errorf("provider %q does not exist", name)
			}
			// Show what a launch would actually use: the provider's default,
			// unless the target names another.
			if variant == "" {
				variant = p.DefaultVariant
			}

			key, err := secrets.Default().Resolve(p)
			if err != nil {
				return err
			}
			eng := provider.EngineFor(p.Kind)
			if eng == nil {
				return fmt.Errorf("provider %q has unsupported kind %q", name, p.Kind)
			}
			l, err := eng.Launch(name, p, provider.Literal(key), provider.Context{})
			if err != nil {
				return err
			}
			if p.Kind == config.KindAntigravity {
				if _, explicit := p.Env[provider.EnvSSHConnection]; !explicit && launch.AgySupportsFileTokenStorage(cfg.Settings, os.Environ()) {
					filtered := make([]provider.KV, 0, len(l.Env.Set))
					for _, kv := range l.Env.Set {
						if kv.Key != provider.EnvSSHConnection {
							filtered = append(filtered, kv)
						}
					}
					l.Env.Set = filtered
				}
			}
			view, err := launchView(l, variant)
			if err != nil {
				return err
			}
			printEnvPlan(view, "ak "+args[0])
			return nil
		},
	}
}

func printEnvPlan(plan envPlanView, cmd string) {
	out.Hint(os.Stdout, "%s would inject:", cmd)
	for _, line := range plan {
		fmt.Printf("  %s\n", line)
	}
}

// envPlanView is the masked environment display.
type envPlanView []string

func printNativeLoginHint(name string, p config.Provider) {
	switch p.Kind {
	case config.KindAntigravity:
		out.Hint(os.Stdout, "Sign in with `ak agy login %s` (or `ak login %s`), or copy this Mac's account in with `ak agy import %s --keychain`", name, name, name)
	case config.KindCodex:
		out.Hint(os.Stdout, "Sign in with `ak login %s` (or `ak %s login`), kept in %s", name, name, shortPath(config.ExpandHome(p.CodexHome)))
	case config.KindClaude:
		out.Hint(os.Stdout, "Sign in by launching `ak %s` (or `ak login %s`), kept in %s", name, name, shortPath(config.ExpandHome(p.ConfigDir)))
	case config.KindPi:
		out.Hint(os.Stdout, "Sign in with `ak %s auth login <provider>` (or `/login` inside `ak %s`), kept in %s", name, name, shortPath(config.ExpandHome(p.PiDir)))
	}
}

func newUICmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ui",
		Short: "Open the TUI (same as running ak with no arguments)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runLauncher()
		},
	}
}
