package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/provider"
	"github.com/abcdlsj/ak/internal/quota"
)

func writeSignedInAgyDir(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	tok := provider.AntigravityTokenPath(dir)
	if err := os.MkdirAll(filepath.Dir(tok), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte(`{"token":{"refresh_token":"rt"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPickAntigravityMemberSmart(t *testing.T) {
	root := t.TempDir()
	dirA := writeSignedInAgyDir(t, root, "a")
	dirB := writeSignedInAgyDir(t, root, "b")
	dirUnsigned := filepath.Join(root, "c")

	cfg := config.Default()
	cfg.Providers["a"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirA}
	cfg.Providers["b"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirB}
	cfg.Providers["c"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirUnsigned}
	cfg.Providers["pool"] = config.Provider{
		Kind:     config.KindAntigravity,
		Members:  []string{"c", "a", "b"},
		Strategy: config.StrategySmart,
		Model:    "gemini-4-neon",
	}

	if err := config.Validate(cfg); err != nil {
		t.Fatalf("antigravity pool should validate: %v", err)
	}

	fetch := func(_ context.Context, name string, _ config.Provider) quota.Quota {
		switch name {
		case "a":
			// 5h window spent (100% used), weekly still has 80% left -> binding is 0%
			return quota.Quota{Provider: "a", Windows: []quota.Window{{Name: "5h", Used: 100}, {Name: "weekly", Used: 20}}}
		case "b":
			return quota.Quota{Provider: "b", Windows: []quota.Window{{Name: "5h", Used: 30}, {Name: "weekly", Used: 10}}}
		default:
			return quota.Quota{Provider: name, Error: "unexpected"}
		}
	}

	chosen, mp, err := pickAntigravityMember(context.Background(), cfg, "pool", cfg.Providers["pool"], "", fetch)
	if err != nil {
		t.Fatalf("pickAntigravityMember: %v", err)
	}
	if chosen != "b" {
		t.Errorf("chosen = %q, want b (highest binding remaining quota)", chosen)
	}
	if mp.Model != "gemini-4-neon" {
		t.Errorf("inherited pool model = %q, want gemini-4-neon", mp.Model)
	}
}

func TestPickAntigravityMemberOrderAndRotate(t *testing.T) {
	root := t.TempDir()
	dirA := writeSignedInAgyDir(t, root, "a")
	dirB := writeSignedInAgyDir(t, root, "b")

	cfg := config.Default()
	cfg.Providers["a"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirA}
	cfg.Providers["b"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirB}

	// order picks first signed-in member.
	orderPool := config.Provider{Kind: config.KindAntigravity, Members: []string{"a", "b"}, Strategy: config.StrategyOrder}
	chosen, _, err := pickAntigravityMember(context.Background(), cfg, "p-order", orderPool, "", nil)
	if err != nil || chosen != "a" {
		t.Fatalf("order picked (%q, %v), want a", chosen, err)
	}

	// rotate alternates across launches.
	rotPath := filepath.Join(root, "rotate.json")
	rotPool := config.Provider{Kind: config.KindAntigravity, Members: []string{"a", "b"}, Strategy: config.StrategyRotate}
	c1, _, err := pickAntigravityMember(context.Background(), cfg, "p-rot", rotPool, rotPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	c2, _, err := pickAntigravityMember(context.Background(), cfg, "p-rot", rotPool, rotPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	c3, _, err := pickAntigravityMember(context.Background(), cfg, "p-rot", rotPool, rotPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c1 != "a" || c2 != "b" || c3 != "a" {
		t.Errorf("rotate sequence = [%s, %s, %s], want [a, b, a]", c1, c2, c3)
	}
}

func TestPickAntigravityMemberUnknownBeatsSpent(t *testing.T) {
	root := t.TempDir()
	dirA := writeSignedInAgyDir(t, root, "a")
	dirB := writeSignedInAgyDir(t, root, "b")

	cfg := config.Default()
	cfg.Providers["a"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirA}
	cfg.Providers["b"] = config.Provider{Kind: config.KindAntigravity, GeminiDir: dirB}
	pool := config.Provider{Kind: config.KindAntigravity, Members: []string{"a", "b"}, Strategy: config.StrategySmart}

	fetch := func(_ context.Context, name string, _ config.Provider) quota.Quota {
		if name == "a" {
			return quota.Quota{Provider: "a", Windows: []quota.Window{{Name: "5h", Used: 100}}}
		}
		return quota.Quota{Provider: "b", Error: "timeout"}
	}
	chosen, _, err := pickAntigravityMember(context.Background(), cfg, "p", pool, "", fetch)
	if err != nil || chosen != "b" {
		t.Fatalf("expected unknown quota (b) to beat confirmed spent (a), got (%q, %v)", chosen, err)
	}
}
