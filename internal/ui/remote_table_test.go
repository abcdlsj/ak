package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/usage"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// A remote's accounts may use different units, and can introduce windows
// absent from the local providers. Match columns in cells, not byte offsets.
func remoteFixture(t *testing.T) (*app, []quota.Quota) {
	t.Helper()
	a := inlineFixture(t, "https://fixture.example")
	delete(a.cfg.Accounts, "team")
	a.cfg.Providers = map[string]config.Provider{
		"dpsk-pi": {Kind: config.KindCodex, Account: "hk"},
		"own":     {Kind: config.KindClaude, BaseURL: "https://example.org"},
	}
	zero := 0.0
	reset := time.Now().Add(90 * time.Minute)
	cmd := quota.Quota{Provider: "command-code", Windows: []quota.Window{{Name: "5h"}, {Name: "weekly", Used: 2, Resets: &reset}}}
	od := quota.Quota{Provider: "opendesign", Currency: "USD", Balance: &zero}
	results := []quota.Quota{
		{Provider: "bili", Windows: []quota.Window{{Name: "day"}, {Name: "pool"}, {Name: "overflow"}}},
		cmd,
		{Provider: "hk", Accounts: []quota.Quota{cmd, od}},
		od,
	}
	for _, q := range results {
		a.cfg.Accounts[q.Provider] = config.Account{Vendor: "fixture", APIKey: "local-fixture-1234"}
	}
	a.cfg.Resolve()
	a.quotas.reset(a.cfg)
	for _, q := range results {
		a.Update(quotaReadMsg{key: holderKey(true, q.Provider), q: q})
	}
	return a, results
}

func checkCells(t *testing.T, s string, w int) {
	t.Helper()
	rows := strings.Split(ansi.Strip(s), "\n")
	var head string
	for _, line := range rows {
		if ansi.StringWidth(line) >= w {
			t.Fatalf("wrapped at %d: %q", w, line)
		}
		if strings.Contains(line, "Balance") {
			head = line
		}
	}
	end := func(line, value string) int {
		i := strings.Index(line, value)
		if i < 0 {
			t.Fatalf("missing %q in %q", value, line)
		}
		return ansi.StringWidth(line[:i+len(value)])
	}
	for _, check := range []struct{ name, label, value string }{
		{"bili", "day", "100%"}, {"command-code", "week", "98%"}, {"hk/command-code", "5h", "100%"},
		{"hk/command-code", "week", "98%"}, {"opendesign", "Balance", "USD 0.00"}, {"hk/opendesign", "Balance", "USD 0.00"},
	} {
		found := false
		for _, row := range rows {
			line := strings.TrimSpace(strings.TrimPrefix(row, "›"))
			if !strings.HasPrefix(line, check.name+" ") {
				continue
			}
			found = true
			if end(row, check.value) != end(head, check.label) {
				t.Fatalf("%d misaligned %s:\n%s\n%s", w, check.label, head, row)
			}
		}
		if !found {
			t.Fatalf("missing %s in %s", check.name, s)
		}
	}
}

func TestRemoteAccountColumns(t *testing.T) {
	a, results := remoteFixture(t)
	press(a, "2", "down", "down")
	for _, w := range []int{80, 92, 121, 150} {
		a.Update(tea.WindowSizeMsg{Width: w, Height: 26})
		checkCells(t, a.View(), w)
		checkCells(t, InlineQuota(results, w), w)
		if s := ansi.Strip(a.View()); !strings.Contains(s, "2 Providers") || strings.Contains(s, "Connection") {
			t.Fatalf("old terminology in %s", s)
		}
	}
	press(a, "enter")
	if o, ok := a.overlay.(*formOverlay); !ok || o.connection != "hk" {
		t.Fatal("remote rows must edit the local provider")
	}
	press(a, "esc", "down", "enter")
	if o, ok := a.overlay.(*formOverlay); !ok || o.connection != "opendesign" {
		t.Fatal("sibling edit drifted after remote rows")
	}
	press(a, "esc", "1")
	a.home().focus(a.cfg, "dpsk-pi")
	if s := ansi.Strip(a.View()); !strings.Contains(s, "2 accounts") || strings.Contains(s, "command-code") {
		t.Fatalf("launcher concatenated accounts: %q", s)
	}
	press(a, "i")
	s := ansi.Strip(a.View())
	if !strings.Contains(s, "hk/command-code") || !strings.Contains(s, "hk/opendesign") {
		t.Fatalf("missing remote detail: %q", s)
	}
}

func TestRemoteAccountSelectionDuringRefresh(t *testing.T) {
	a, results := remoteFixture(t)
	press(a, "2", "/", "opendesign", "enter", "down")
	p := a.pages[pageAccounts].(*accountsPage)
	for _, q := range []quota.Quota{{Error: "unavailable"}, results[2]} {
		a.Update(quotaReadMsg{key: "account:hk", q: q})
		if c, ok := p.selected(a); !ok || c.title != "opendesign" {
			t.Fatal("a remote response changed the filtered edit target")
		}
	}
	press(a, "esc", "/", "hk/command", "enter", "enter")
	if o, ok := a.overlay.(*formOverlay); !ok || o.connection != "hk" {
		t.Fatal("child search opened the wrong provider")
	}
}

func TestRemoteOverflowOnShortTerminal(t *testing.T) {
	a, _ := remoteFixture(t)
	q := quota.Quota{Provider: "hk"}
	for i := range 12 {
		q.Accounts = append(q.Accounts, quota.Quota{Provider: fmt.Sprintf("hk/row-%02d", i), Windows: []quota.Window{{Name: "5h"}}})
	}
	a.Update(quotaReadMsg{key: "account:hk", q: q})
	a.Update(tea.WindowSizeMsg{Width: 48, Height: 12})
	press(a, "2", "down", "down")
	var seen strings.Builder
	for range 14 {
		s := ansi.Strip(a.View())
		if strings.Count(s, "\n") >= a.lineBudget() {
			t.Fatal("viewport overflow")
		}
		seen.WriteString(s)
		press(a, "down")
	}
	for i := range 12 {
		if !strings.Contains(seen.String(), fmt.Sprintf("hk/row-%02d", i)) {
			t.Fatalf("unreachable child row %d", i)
		}
	}
}

func TestMixedActivityUsesSeparateHeaders(t *testing.T) {
	a := newApp(testConfig())
	a.Update(usageLoadedMsg{rows: []usage.Row{{Provider: "alpha", Model: "one", Date: "2026-01-01", Tokens: usage.Tokens{Input: 100}, Requests: 1}}, agy: map[int][]usage.AgyActivity{0: {{Provider: "work", Conversations: 4, Steps: 33}, {Provider: "long-name", Conversations: 10, Steps: 141}}}})
	press(a, "3")
	s := ansi.Strip(a.View())
	if !strings.Contains(s, "Antigravity") || !strings.Contains(s, "Conversations") || !strings.Contains(s, "Steps") {
		t.Fatalf("mixed usage lacks activity header: %s", s)
	}
	var pos int
	for _, line := range strings.Split(s, "\n") {
		if i := strings.Index(line, " conv"); i >= 0 {
			if pos != 0 && pos != i {
				t.Errorf("conversation counts do not line up: %q", s)
			}
			pos = i
		}
	}
}

func TestQuotaBoardLongRemoteLabels(t *testing.T) {
	cfg := config.Default()
	cfg.Accounts["hk"] = config.Account{Vendor: "command-code", APIKey: "test"}
	b := newBoard(cfg)
	b.Update(tea.WindowSizeMsg{Width: 93, Height: 40})
	b.Update(quotaReadMsg{key: "account:hk", q: quota.Quota{Accounts: []quota.Quota{
		{Provider: "hk/" + strings.Repeat("测试", 20), Windows: []quota.Window{{Name: strings.Repeat("窗口", 20)}}},
		{Provider: "hk/short", Windows: []quota.Window{{Name: "5h"}}},
	}}})
	for _, line := range strings.Split(b.View(), "\n") {
		if ansi.StringWidth(line) > 93 {
			t.Fatal("board exceeded its column budget")
		}
	}
	b.Update(tea.WindowSizeMsg{Width: 40, Height: 20})
	for _, line := range strings.Split(b.View(), "\n") {
		if ansi.StringWidth(line) > 40 {
			t.Fatal("small board wrapped")
		}
	}
	cards := b.quotas.shown()
	if len(cards) != 2 {
		t.Fatal("missing remote accounts on board")
	}
	for _, c := range cards {
		if len(strings.Split(c.view(""), "\n")) != len(strings.Split(cards[1].view(""), "\n")) {
			t.Fatal("long name pushed value down")
		}
	}
}
