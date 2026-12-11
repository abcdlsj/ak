// Package launch turns a provider into the exact process ak execs: the engine
// binary, its arguments and its environment. It is the only implementation of
// a launch; the generated ak-<name> commands just call back into ak.
package launch

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/provider"
)

// EnvKeys names the variable listing what a launch exported, so a nested
// launch can drop its parent's provider environment before setting its own.
const EnvKeys = "AK_ENV_KEYS"

// envVariant is informational (e.g. for a status line) and never read back,
// so a parent's variant cannot leak into a nested launch.
const envVariant = "AK_VARIANT"

// ParseTarget splits name[:variant].
func ParseTarget(s string) (name, variant string, err error) {
	name, variant, explicit := strings.Cut(s, ":")
	if name == "" || explicit && variant == "" {
		return "", "", fmt.Errorf("invalid target %q; use <provider> or <provider>:<variant>", s)
	}
	return name, variant, nil
}

// Options carries what a launch takes from its surroundings.
type Options struct {
	// Environ is the environment the launch starts from, as os.Environ.
	Environ []string
	// Key is the provider's resolved key.
	Key string
	// SessionID is passed to claude as --session-id when the arguments start a
	// new session, so ak knows which provider the session used without a hook.
	SessionID string
}

// FileLink requests that Target be symlinked to Source before exec, used when
// a caller overrides agy's --gemini-dir so the provider's credential still
// travels into the caller's isolated directory.
type FileLink struct {
	Source string
	Target string
}

// Plan is the process to exec.
type Plan struct {
	Bin  string
	Argv []string
	Env  []string
	// Pool means the command talks to ak's gateway, which must be up.
	Pool bool
	// SessionID is the claude session id that was passed, or "" when none was.
	SessionID string
	// PrepareLinks are symlinks to materialize before exec.
	PrepareLinks []FileLink
}

// Prepare materializes any filesystem links required by the plan before exec.
// Missing source files are skipped (for example during initial sign-in).
func (p Plan) Prepare() error {
	for _, link := range p.PrepareLinks {
		if err := syncFileSymlink(link.Source, link.Target); err != nil {
			return err
		}
	}
	return nil
}

// Build computes the launch of provider name with variant; an empty variant
// means the provider's default variant, if any.
func Build(cfg *config.Config, name, variant string, args []string, o Options) (Plan, error) {
	p, ok := cfg.Providers[name]
	if !ok {
		return Plan{}, fmt.Errorf("provider %q does not exist; see `ak list`", name)
	}
	eng := provider.EngineFor(p.Kind)
	if eng == nil {
		return Plan{}, fmt.Errorf("provider %q has unsupported kind %q", name, p.Kind)
	}
	l, err := eng.Launch(name, p, provider.Literal(o.Key), provider.Context{Gateway: cfg.Settings.GatewayURL()})
	if err != nil {
		return Plan{}, err
	}
	if variant == "" {
		variant = l.DefaultVariant
	}
	var v *provider.Variant
	if variant != "" {
		if v = findVariant(l.Variants, variant); v == nil {
			return Plan{}, fmt.Errorf("provider %q has no variant %q; available: %s", name, variant, variantList(l.Variants))
		}
	}

	env := envMap(o.Environ)
	bin, err := findBin(eng, cfg.Settings, env)
	if err != nil {
		return Plan{}, err
	}

	// A nested launch inherits what the parent ak command exported; drop it
	// first, so a parent's config dir, proxy or key cannot leak into this one.
	for _, k := range strings.Fields(env[EnvKeys]) {
		delete(env, k)
	}
	// Provider keys that are not set are dropped too: inherited from a parent
	// process they would silently route to the wrong provider.
	for _, k := range l.Env.Unset {
		delete(env, k)
	}
	set := l.Env.Set
	piSub := p.Kind == config.KindPi && isPiSubcommand(args)
	lArgs := l.Args
	var prepareLinks []FileLink
	if p.Kind == config.KindAntigravity {
		if _, explicit := p.Env[provider.EnvSSHConnection]; !explicit && agySupportsFileTokenStorage(bin) {
			set = dropEnvKV(set, provider.EnvSSHConnection)
		}
		if callerDir := antigravityCallerGeminiDir(args); callerDir != "" {
			providerDir := config.ExpandHome(p.GeminiDir)
			lArgs = stripGeminiDirFlag(lArgs)
			if !samePath(providerDir, callerDir) {
				prepareLinks = append(prepareLinks, FileLink{
					Source: provider.AntigravityTokenPath(providerDir),
					Target: provider.AntigravityTokenPath(callerDir),
				})
			}
		}
	}
	argv := []string{bin}
	if !piSub {
		argv = append(argv, lArgs...)
	}
	if v != nil {
		set = append(append([]provider.KV(nil), set...), v.Env...)
		if !piSub {
			argv = append(argv, v.Args...)
		}
		env[envVariant] = v.Name
	} else {
		delete(env, envVariant)
	}
	if !piSub {
		argv = append(argv, cfg.Settings.EngineArgs(p.Kind)...)
	}
	if p.Kind == config.KindCodex {
		argv = append(argv, codexDaemonArgs(args)...)
	}
	keys := make([]string, 0, len(set))
	for _, kv := range set {
		env[kv.Key] = kv.Value
		keys = append(keys, kv.Key)
	}
	env[EnvKeys] = strings.Join(keys, " ")

	plan := Plan{Bin: bin, Pool: p.IsPool(), PrepareLinks: prepareLinks}
	if p.Kind == config.KindClaude && o.SessionID != "" && startsClaudeSession(args) {
		argv = append(argv, "--session-id", o.SessionID)
		plan.SessionID = o.SessionID
	}
	plan.Argv = append(argv, args...)
	plan.Env = envList(env)
	return plan, nil
}

// Native computes a launch of engine k's own command, untouched but for the
// engine arguments in settings.
// codexSharedServerSubcommands are the codex subcommands that need the shared
// background server and reject --no-daemon.
var codexSharedServerSubcommands = map[string]bool{
	"agents": true, "queue": true, "remote-control": true,
}

// codexDaemonArgs returns --no-daemon unless args ask for a subcommand that
// needs the shared server. Every ak codex launch passes -c overrides, which
// force embedded mode anyway; the flag states that intent so codex does not
// print a notice about leaving the shared server.
func codexDaemonArgs(args []string) []string {
	if len(args) > 0 && codexSharedServerSubcommands[args[0]] {
		return nil
	}
	return []string{"--no-daemon"}
}

func Native(cfg *config.Config, k config.Kind, args []string, environ []string) (Plan, error) {
	eng := provider.EngineFor(k)
	if eng == nil {
		return Plan{}, fmt.Errorf("unsupported engine %q", k)
	}
	bin, err := findBin(eng, cfg.Settings, envMap(environ))
	if err != nil {
		return Plan{}, err
	}
	argv := append([]string{bin}, cfg.Settings.EngineArgs(k)...)
	return Plan{Bin: bin, Argv: append(argv, args...), Env: environ}, nil
}

func findVariant(vs []provider.Variant, name string) *provider.Variant {
	for i := range vs {
		if vs[i].Name == name {
			return &vs[i]
		}
	}
	return nil
}

// variantList names every variant the provider accepts, for an error message.
func variantList(vs []provider.Variant) string {
	var names []string
	for _, v := range vs {
		names = append(names, v.Name)
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// findBin returns the engine binary: the override variable, then the binary
// pinned in settings, then PATH.
func findBin(eng provider.Engine, s config.Settings, env map[string]string) (string, error) {
	cand := env[eng.BinEnvVar()]
	if cand == "" {
		cand = config.ExpandHome(eng.ConfiguredBin(s))
	}
	if cand != "" && executable(cand) {
		return cand, nil
	}
	if p, err := exec.LookPath(eng.BinName()); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("%s not found; install it, add it to PATH, or set %s", eng.BinName(), eng.BinEnvVar())
}

func executable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
}

func envMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func envList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// piSubcommands are pi's own subcommands, which must appear right after `pi`
// rather than behind `--provider` / `--model` / `--thinking`.
var piSubcommands = map[string]bool{
	"install": true, "remove": true, "uninstall": true, "update": true,
	"list": true, "config": true, "auth": true, "mcp": true,
}

func isPiSubcommand(args []string) bool {
	return len(args) > 0 && piSubcommands[args[0]]
}

// claudeSubcommands are claude's own commands. They start no session, so a
// --session-id in front of them would at best be ignored.
var claudeSubcommands = map[string]bool{
	"agents": true, "attach": true, "auth": true, "auto-mode": true, "config": true,
	"doctor": true, "gateway": true, "import": true, "install": true, "logs": true,
	"mcp": true, "migrate-installer": true, "plugin": true, "plugins": true,
	"purge": true, "respawn": true, "rm": true, "setup-token": true, "stop": true,
	"kill": true, "ultrareview": true, "update": true, "upgrade": true,
}

// sessionFlags pick or name a session themselves.
var sessionFlags = []string{"-c", "--continue", "-r", "--resume", "--session-id",
	"--fork-session", "--from-pr", "--teleport", "-h", "--help", "-v", "--version"}

// startsClaudeSession reports whether claude, given args, starts a new session
// whose id ak may choose.
func startsClaudeSession(args []string) bool {
	if len(args) > 0 && claudeSubcommands[args[0]] {
		return false
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		for _, f := range sessionFlags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return false
			}
		}
	}
	return true
}

// NewSessionID returns a random version 4 UUID, the form claude requires for
// --session-id.
func NewSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// antigravityCallerGeminiDir extracts the last --gemini-dir / --gemini_dir
// value passed by the caller in args (stopping at "--"), expanded for "~".
func antigravityCallerGeminiDir(args []string) string {
	var dir string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--gemini-dir" || a == "--gemini_dir" {
			if i+1 < len(args) {
				dir = strings.TrimSpace(args[i+1])
				i++
			}
			continue
		}
		if v, ok := strings.CutPrefix(a, "--gemini-dir="); ok {
			dir = strings.TrimSpace(v)
			continue
		}
		if v, ok := strings.CutPrefix(a, "--gemini_dir="); ok {
			dir = strings.TrimSpace(v)
			continue
		}
	}
	if dir == "" {
		return ""
	}
	return config.ExpandHome(dir)
}

// stripGeminiDirFlag removes ak's own --gemini_dir / --gemini-dir flag from
// launch args so the caller's explicit directory flag stands alone.
func stripGeminiDirFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--gemini_dir" || a == "--gemini-dir" {
			i++
			continue
		}
		if strings.HasPrefix(a, "--gemini_dir=") || strings.HasPrefix(a, "--gemini-dir=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return aa == bb
}

func syncFileSymlink(src, dst string) error {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		absSrc = filepath.Clean(src)
	}
	info, err := os.Stat(absSrc)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return nil
	}
	if target, err := os.Readlink(dst); err == nil && samePath(target, absSrc) {
		return nil
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".ak-link-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	_ = os.Remove(tmpPath)

	if err := os.Symlink(absSrc, tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

type agyVersionKey struct {
	bin     string
	modUnix int64
	size    int64
}

var agyVersionCache sync.Map // agyVersionKey -> bool (supports AGY_CLI_FORCE_FILE_TOKEN_STORAGE)

// AgySupportsFileTokenStorage reports whether the resolved agy binary is >= 1.5.16,
// which honors AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 without needing SSH_CONNECTION.
func AgySupportsFileTokenStorage(s config.Settings, environ []string) bool {
	eng := provider.EngineFor(config.KindAntigravity)
	if eng == nil {
		return false
	}
	bin, err := findBin(eng, s, envMap(environ))
	if err != nil {
		return false
	}
	return agySupportsFileTokenStorage(bin)
}

// agySupportsFileTokenStorage reports whether bin is agy >= 1.5.16, which
// honors AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 without needing the SSH_CONNECTION
// fallback (keeping local clipboard image paste and localhost OAuth intact).
func agySupportsFileTokenStorage(bin string) bool {
	var key agyVersionKey
	if fi, err := os.Stat(bin); err == nil {
		key = agyVersionKey{bin: bin, modUnix: fi.ModTime().UnixNano(), size: fi.Size()}
		if v, ok := agyVersionCache.Load(key); ok {
			return v.(bool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	supported := false
	if err == nil {
		if maj, min, pat, ok := parseSemver(string(out)); ok {
			supported = maj > 1 || (maj == 1 && (min > 5 || (min == 5 && pat >= 16)))
		}
	}
	if key.bin != "" {
		agyVersionCache.Store(key, supported)
	}
	return supported
}

func parseSemver(s string) (major, minor, patch int, ok bool) {
	for _, field := range strings.Fields(s) {
		token := strings.TrimPrefix(strings.TrimSpace(field), "v")
		if i := strings.IndexAny(token, "-+"); i >= 0 {
			token = token[:i]
		}
		parts := strings.Split(token, ".")
		if len(parts) < 3 {
			continue
		}
		maj, err1 := strconv.Atoi(parts[0])
		min, err2 := strconv.Atoi(parts[1])
		pat, err3 := strconv.Atoi(parts[2])
		if err1 == nil && err2 == nil && err3 == nil {
			return maj, min, pat, true
		}
	}
	return 0, 0, 0, false
}

func dropEnvKV(in []provider.KV, key string) []provider.KV {
	out := make([]provider.KV, 0, len(in))
	for _, kv := range in {
		if kv.Key == key {
			continue
		}
		out = append(out, kv)
	}
	return out
}
