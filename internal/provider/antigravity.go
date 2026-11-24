package provider

import (
	"github.com/abcdlsj/ak/internal/config"
)

// EnvAntigravityForceFileTokenStorage is agy's explicit switch (since 1.5.16)
// that makes it keep its OAuth credential in
// <gemini_dir>/<app_data_dir>/antigravity-oauth-token instead of the OS
// keyring. From 1.5.16 onward, agy over SSH on macOS reuses an unlocked login
// Keychain, so SSH_CONNECTION alone no longer isolates accounts.
const EnvAntigravityForceFileTokenStorage = "AGY_CLI_FORCE_FILE_TOKEN_STORAGE"

// EnvSSHConnection is the fallback switch kept for older agy releases
// (< 1.5.16). Those releases treated any of SSH_CONNECTION, SSH_TTY and
// SSH_CLIENT as a remote session and fell back to
// <gemini_dir>/<app_data_dir>/antigravity-oauth-token instead of the OS
// keyring.
const EnvSSHConnection = "SSH_CONNECTION"

// AntigravitySSHConnection is the value exported in EnvSSHConnection. agy only
// checks that the variable is set, but a loopback value keeps anything that
// parses it (a nested ssh, a status line) sane.
const AntigravitySSHConnection = "127.0.0.1 50000 127.0.0.1 22"

type agyEngine struct{}

func (agyEngine) Kind() config.Kind                      { return config.KindAntigravity }
func (agyEngine) BinName() string                        { return "agy" }
func (agyEngine) BinEnvVar() string                      { return "AK_AGY_BIN" }
func (agyEngine) ConfiguredBin(s config.Settings) string { return s.AntigravityBin }

// ArtifactDirs is nil: a gemini_dir holds the user's conversations, history and
// credential. It is the engine's own data, not something ak generated, so it
// must never be reclaimed as an orphan the way codex profiles are.
func (agyEngine) ArtifactDirs(Context) []string { return nil }

// Launch selects the provider's gemini_dir and forces agy onto the credential
// file inside it. No key travels: agy signs in itself, and the token it writes
// into that directory is the only credential it reads back.
func (agyEngine) Launch(name string, p config.Provider, _ Secret, ctx Context) (Launch, error) {
	env := newEnv()
	env.set(EnvAntigravityForceFileTokenStorage, "1")
	env.set(EnvSSHConnection, AntigravitySSHConnection)
	env.set("AK_PROVIDER", name)
	// gemini_dir is required, so this is always the provider's own home: agy
	// states it as a flag, which no watcher can read off the environment.
	setAgentHome(env, p.GeminiDir)
	// Extra env vars merge last, as for the other engines. One that names
	// AGY_CLI_FORCE_FILE_TOKEN_STORAGE or SSH_CONNECTION is the user taking
	// those switches over.
	for k, v := range p.Env {
		env.set(k, v)
	}

	args := AntigravityArgs(p)
	var variants []Variant
	for _, v := range mergeNames(config.EffortLevels(), p.Variants) {
		variants = append(variants, antigravityVariant(v, p))
	}
	return Launch{
		Env:            EnvPlan{Set: env.sorted()},
		Args:           args,
		Variants:       variants,
		DefaultVariant: p.DefaultVariant,
	}, nil
}

// AntigravityArgs renders the flags that select the provider's directory and
// model. --gemini_dir comes first, so it is the launch's own value that later
// ones — a settings argument, the user's own — replace; ak doctor reports those,
// since a directory stated there would give every provider one account.
func AntigravityArgs(p config.Provider) []string {
	args := []string{"--gemini_dir", config.ExpandHome(p.GeminiDir)}
	if p.Model != "" {
		args = append(args, "--model", p.Model)
	}
	return args
}

// antigravityVariant turns a variant into agy flags: a built-in name is an
// effort level, a custom one may set the model, the effort, or both.
func antigravityVariant(name string, p config.Provider) Variant {
	custom, ok := p.Variants[name]
	if !ok {
		return Variant{Name: name, Args: []string{"--effort", name}}
	}
	v := Variant{Name: name, Env: sortedMap(custom.Env), Shim: custom.Shim}
	if custom.Model != "" {
		v.Args = append(v.Args, "--model", custom.Model)
	}
	if custom.Reasoning != "" {
		v.Args = append(v.Args, "--effort", custom.Reasoning)
	}
	return v
}
