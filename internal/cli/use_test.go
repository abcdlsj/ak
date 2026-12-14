package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/abcdlsj/ak/internal/bind"
	"github.com/abcdlsj/ak/internal/config"
)

func TestUseLocalAndGlobal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.DirEnv, dir)
	cfg := config.Default()
	cfg.Providers["work"] = config.Provider{Kind: config.KindClaude, BaseURL: "https://work.example", APIKey: "k1"}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	proj := filepath.Join(dir, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	if err := os.Chdir(proj); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Local bind via `ak use work`
	cmd := newUseCmd()
	cmd.SetArgs([]string{"work"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("ak use work: %v", err)
	}
	store, err := bind.Default()
	if err != nil {
		t.Fatal(err)
	}
	b, ok, err := store.Lookup(proj, string(config.KindClaude))
	if err != nil || !ok || b.Target != "work" {
		t.Fatalf("lookup after use = %+v, %v, %v", b, ok, err)
	}

	// Global default via `ak use -g work`
	cmdG := newUseCmd()
	cmdG.SetArgs([]string{"-g", "work"})
	if err := cmdG.Execute(); err != nil {
		t.Fatalf("ak use -g work: %v", err)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Settings.DefaultClaude != "work" {
		t.Fatalf("DefaultClaude = %q, want work", loaded.Settings.DefaultClaude)
	}

	// Clear local via `ak use --off`
	cmdOff := newUseCmd()
	cmdOff.SetArgs([]string{"--off"})
	if err := cmdOff.Execute(); err != nil {
		t.Fatalf("ak use --off: %v", err)
	}
	store, _ = bind.Default()
	if _, ok, _ := store.Lookup(proj, string(config.KindClaude)); ok {
		t.Fatal("binding still present after ak use --off")
	}
}
