package ui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/core"
	"github.com/abcdlsj/ak/internal/probe"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/vendor"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func inlineFixture(t *testing.T, base string) *app {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.DirEnv, dir)
	vendors := filepath.Join(dir, "vendors.d")
	if err := os.MkdirAll(vendors, 0700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`id="fixture"
name="Test relay"
quota="deepseek"
[engines.claude]
base_url="%s/claude"
[engines.codex]
base_url="%s/v1"
`, base, base)
	if err := os.WriteFile(filepath.Join(vendors, "test.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	vendor.LoadDir(vendors)
	t.Cleanup(func() { vendor.LoadDir("") })
	cfg := config.Default()
	cfg.Accounts["team"] = config.Account{Vendor: "fixture", APIKey: "launch-fixture-1234"}
	cfg.Providers["cc"] = config.Provider{Account: "team", Kind: config.KindClaude}
	cfg.Providers["cx"] = config.Provider{Account: "team", Kind: config.KindCodex}
	cfg.Resolve()
	a := newApp(cfg)
	a.quotas.reset(cfg)
	a.Update(tea.WindowSizeMsg{Width: 88, Height: 24})
	return a
}

func setInlineField(t *testing.T, a *app, label, value string) {
	t.Helper()
	o := a.overlay.(*formOverlay)
	for i, f := range o.fields {
		if f.label == label {
			o.focus(i)
			a.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
			if value != "" {
				a.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(value), Paste: true})
			}
			return
		}
	}
	t.Fatalf("missing field %q", label)
}

func saveInline(t *testing.T, a *app) {
	t.Helper()
	_, cmd := a.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if a.overlay != nil {
		if cmd != nil {
			a.Update(cmd())
		}
		t.Fatalf("save failed: %s", a.flash.text)
	}
}

func TestInlineScopeKeyAndCancel(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	press(a, "down", "e")
	if v := ansi.Strip(a.View()); !strings.Contains(v, "https://origin.example/v1") || !strings.Contains(v, "1234") || strings.Contains(v, "launch-fixture") {
		t.Fatal("missing effective endpoint or unmasked key")
	}
	press(a, "down")
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	if !strings.Contains(ansi.Strip(a.View()), "launch-fixture-1234") {
		t.Error("explicit reveal failed")
	}
	a.Update(tea.WindowSizeMsg{Width: 83, Height: 23})
	if strings.Contains(ansi.Strip(a.View()), "launch-fixture") {
		t.Fatal("resize did not hide key")
	}
	setInlineField(t, a, "Shared key", "replacement-fixture")
	if strings.Contains(ansi.Strip(a.View()), "replacement-fixture") {
		t.Fatal("new key echoed")
	}
	press(a, "esc")
	if a.cfg.Accounts["team"].APIKey != "launch-fixture-1234" {
		t.Fatal("cancel changed key")
	}
	path, _ := config.AuthPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("cancel wrote credentials")
	}
	press(a, "e")
	setInlineField(t, a, "Endpoint", "https://relay.example/v1")
	setInlineField(t, a, "Shared key", "replacement-fixture")
	saveInline(t, a)
	loaded, err := core.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Providers["cc"].BaseURL != "https://origin.example/claude" || loaded.Providers["cx"].BaseURL != "https://relay.example/v1" {
		t.Fatal("wrong override scope")
	}
	for _, name := range []string{"cc", "cx"} {
		if loaded.Providers[name].APIKey != "replacement-fixture" {
			t.Fatal("key did not follow connection")
		}
	}
	press(a, "e")
	setInlineField(t, a, "Endpoint", "")
	saveInline(t, a)
	if a.cfg.Providers["cx"].BaseURL != "https://origin.example/v1" {
		t.Fatal("clear did not restore inheritance")
	}
}

func TestConnectionDefaultsAndExistingOverride(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	p := a.cfg.Providers["cx"]
	p.BaseURL = "https://custom.example/v1"
	a.cfg.Providers["cx"] = p
	press(a, "o")
	setInlineField(t, a, "claude default", "https://new.example")
	setInlineField(t, a, "codex default", "https://new.example/v1")
	setInlineField(t, a, "Plan model", "shared-model")
	saveInline(t, a)
	check := func(cfg *config.Config) {
		t.Helper()
		if cfg.Providers["cc"].BaseURL != "https://new.example" || cfg.Providers["cc"].Model != "shared-model" || cfg.Providers["cx"].BaseURL != "https://custom.example/v1" {
			t.Fatal("inherited fields and local override did not survive")
		}
		if pr, ok := cfg.OnAccountProtocol("team", "responses"); !ok || pr.BaseURL != "https://new.example/v1" {
			t.Fatal("service ignored shared endpoint")
		}
		if v, _ := vendor.Lookup("fixture"); v.Engines["codex"].BaseURL != "https://origin.example/v1" {
			t.Fatal("edited a global preset")
		}
	}
	check(a.cfg)
	cfg, err := core.Load()
	if err != nil {
		t.Fatal(err)
	}
	check(cfg)
	press(a, "2", "enter")
	setInlineField(t, a, "cx", "")
	saveInline(t, a)
	if a.cfg.Providers["cx"].BaseURL != "https://new.example/v1" {
		t.Fatal("override did not clear")
	}
}

func TestBillingUsesOwnKeyAndIgnoresStaleReading(t *testing.T) {
	var requests atomic.Int32
	bill := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/user/balance" || r.Header.Get("Authorization") != "Bearer plan-fixture-7890" {
			t.Error("unexpected credential or billing path")
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"balance_infos":[{"currency":"USD","total_balance":"42.5"}]}`)
	}))
	defer bill.Close()
	launch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer launch-fixture-1234" {
			t.Error("wrong model request")
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"demo"}]}`)
	}))
	defer launch.Close()
	a := inlineFixture(t, bill.URL)
	for _, name := range a.cfg.Names() {
		p := a.cfg.Providers[name]
		p.BaseURL = launch.URL + "/v1"
		a.cfg.Providers[name] = p
	}
	a.quotas.reset(a.cfg)
	old := a.quotas.byKey["account:team"]
	issue := readCard(old)().(quotaReadMsg)
	if requests.Load() != 0 || !strings.Contains(issue.q.Error, "quota host") {
		t.Fatal("an unused preset must not receive a relay key")
	}
	press(a, "2", "enter")
	setInlineField(t, a, "Quota key", "plan-fixture-7890")
	saveInline(t, a)
	c := a.quotas.byKey[old.key]
	if c == old || !c.reading {
		t.Fatal("new billing credential failed to trigger a refresh")
	}
	a.Update(readCard(c)())
	a.Update(issue)
	if c.q.Balance == nil || *c.q.Balance != 42.5 || requests.Load() != 1 {
		t.Fatal("new reading lost or ignored")
	}
	cfg, err := core.Load()
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["cx"]
	if _, err := probe.Models(t.Context(), p, p.APIKey); err != nil {
		t.Fatal(err)
	}
	if q := cfg.ForQuota(p); q.APIKey != "plan-fixture-7890" || q.BaseURL != bill.URL+"/claude" {
		t.Fatal("pool query used launch configuration")
	}
	path, _ := config.Path()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "fixture-") || strings.Contains(a.View(), "plan-fixture-7890") {
		t.Fatal("credential in plain config or list")
	}
	press(a, "enter")
	setInlineField(t, a, "Quota key", "-")
	saveInline(t, a)
	if q, _ := a.cfg.QuotaProvider("team"); q.QuotaIssue == "" || a.cfg.Accounts["team"].QuotaKey != "" {
		t.Fatal("removing a billing key sent the relay key to the billing server")
	}
}

func TestInlineViewsStayCompact(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	for i := range 30 {
		a.cfg.Providers[fmt.Sprintf("long-command-name-%02d", i)] = config.Provider{Kind: config.KindClaude, BaseURL: "https://x.example", Model: "测试 model"}
	}
	a.quotas.byKey["account:team"].q = quota.Quota{Windows: []quota.Window{{Name: "weekly", Used: 81}, {Name: "5h", Used: 23}}}
	a.quotas.byKey["account:team"].read = true
	for _, sz := range [][2]int{{38, 10}, {80, 24}, {150, 60}} {
		a.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		for _, key := range []string{"1", "G", "g", "e", "down", "esc", "2", "G", "g", "enter", "esc", "a", "esc", "3", "1", "?", "esc", "n", "2", "enter", "esc", "x", "esc", "p", "esc"} {
			press(a, key)
			lines := strings.Split(a.View(), "\n")
			if len(lines) > 14 || len(lines) >= sz[1] {
				t.Fatalf("%s at %v rendered %d lines", key, sz, len(lines))
			}
			for _, l := range lines {
				if ansi.StringWidth(l) >= sz[0] {
					t.Fatalf("line wraps after %q: %q", key, l)
				}
			}
		}
	}
}

func TestInlineInvalidEditLeavesSharedKeyUntouched(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	press(a, "e")
	setInlineField(t, a, "Name", "cx")
	setInlineField(t, a, "Shared key", "different-key")
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if a.overlay == nil || a.cfg.Accounts["team"].APIKey != "launch-fixture-1234" {
		t.Fatal("failed rename changed the shared key")
	}
}

func TestConnectListDoesNotEditRemoteChild(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	a.cfg.Providers["own"] = config.Provider{Kind: config.KindCodex, BaseURL: "https://own.example"}
	c := a.quotas.byKey["account:team"]
	c.q.Accounts = []quota.Quota{{Provider: "team/one"}, {Provider: "team/two"}}
	c.read = true
	press(a, "2", "down", "enter")
	if got := a.overlay.(*formOverlay).draft.Orig(); got != "own" {
		t.Fatalf("edited %s instead of own", got)
	}
}

func TestInlineQuotaSingleRowPerReading(t *testing.T) {
	q := quota.Quota{Provider: "relay", Accounts: []quota.Quota{
		{Provider: "relay/a", Windows: []quota.Window{{Name: "week", Used: 25}, {Name: "5h", Used: 93}}},
		{Provider: "relay/b", Error: "401 Unauthorized:\nunauthorized"},
	}}
	for _, width := range []int{30, 48, 90} {
		rows := strings.Split(ansi.Strip(InlineQuota([]quota.Quota{q}, width)), "\n")
		if len(rows) != 3 || !strings.Contains(rows[1], "5h 7%") || !strings.Contains(rows[2], "401") {
			t.Errorf("rows = %q", rows)
		}
		for _, l := range rows {
			if ansi.StringWidth(l) >= width {
				t.Fatalf("line wraps: %q", l)
			}
		}
	}
}

func TestInlineRefAndShortKeyAreNeverRevealedByDefault(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	acc := a.cfg.Accounts["team"]
	acc.SetKey("cmd:echo sample-secret")
	a.cfg.Accounts["team"] = acc
	a.cfg.Resolve()
	press(a, "e", "down")
	a.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	v := ansi.Strip(a.View())
	if !strings.Contains(v, "cmd reference") || strings.Contains(v, "sample-secret") {
		t.Fatal("reference exposed or lost")
	}
	if strings.Contains(maskKey("short"), "short") {
		t.Fatal("short key exposed")
	}
}

func TestLaunchSeparatesSelectionFromCommandsAndKeys(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	a.cfg.Providers["commandcode-pi"] = config.Provider{Kind: config.KindPi, PiProvider: "commandcode", Model: "deepseek/deepseek-v4.1-flash"}
	a.cfg.Providers["direct"] = config.Provider{Kind: config.KindClaude, BaseURL: "https://example.org"}
	a.cfg.Providers["pool"] = config.Provider{Kind: config.KindClaude, Members: []string{"cc", "direct"}}
	a.quotas.reset(a.cfg)
	for _, width := range []int{121, 80, 52, 38} {
		a.Update(tea.WindowSizeMsg{Width: width, Height: 26})
		findCol := -1
		for _, tt := range []struct{ name, action string }{
			{"commandcode-pi", "l sign in"}, {"cc", "o provider"}, {"pool", "i routing"}, {"direct", "i details"},
		} {
			a.home().focus(a.cfg, tt.name)
			s := ansi.Strip(a.View())
			lines := strings.Split(s, "\n")
			footer := lines[len(lines)-1]
			if !strings.Contains(footer, tt.action) || !strings.Contains(footer, "enter run") || strings.Count(s, tt.action) != 1 {
				t.Fatalf("missing or misplaced action for %s at %d: %s", tt.name, width, s)
			}
			if col := strings.Index(footer, "/ find"); col >= 0 {
				if findCol >= 0 && findCol != col {
					t.Fatalf("moving cursor shifted shortcut positions at width %d", width)
				}
				findCol = col
			}
			sections := strings.Split(s, "\n\n")
			if len(sections) != 3 || !strings.Contains(sections[1], "› "+tt.name) || !strings.Contains(sections[1], "direct") {
				t.Fatalf("missing gap after last command at %d: %s", width, s)
			}
			below := sections[2]
			if tt.name == "commandcode-pi" {
				if !strings.Contains(below, "pi's own sign-in") || width >= 52 && !strings.Contains(below, "commandcode-pi") {
					t.Fatalf("detached login summary at %d: %s", width, s)
				}
				if width == 52 && !strings.Contains(below, "deepseek/deepseek-v4.1-flash") {
					t.Fatalf("narrow selection lost the model: %s", s)
				}
			}
		}
	}
}

func TestInlineDetailsLeaveRoomForSelection(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	a.bound[config.KindClaude] = "cc"
	a.checks["cc"] = checkState{has: true, res: probe.Result{Status: probe.StatusOK, LatencyMS: 120}}
	for _, tab := range []string{"1", "2"} {
		press(a, tab)
		for h := 6; h <= 26; h++ {
			a.Update(tea.WindowSizeMsg{Width: 44, Height: h})
			s := ansi.Strip(a.View())
			if strings.Count(s, "\n") >= a.lineBudget() || !strings.Contains(s, "› ") {
				t.Fatalf("selection or line budget at %s/%d: %s", tab, h, s)
			}
			if h == 26 {
				parts := strings.Split(s, "\n\n")
				if len(parts) != 3 || !strings.Contains(parts[1], "› ") || !strings.Contains(parts[2], "1234") {
					t.Fatalf("selection metadata runs into table: %s", s)
				}
				if tab == "1" && !strings.Contains(parts[2], "ok (120ms)") {
					t.Fatalf("missing health result: %s", s)
				}
			}
		}
		press(a, "/")
		s := ansi.Strip(a.View())
		footer := s[strings.LastIndex(s, "\n")+1:]
		if !strings.Contains(footer, "esc clear") || strings.Contains(footer, "provider") || strings.Contains(footer, "q quit") {
			t.Fatalf("inactive key shown while filtering: %s", footer)
		}
		press(a, "esc")
	}
}
