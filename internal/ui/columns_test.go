package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/usage"
	"github.com/charmbracelet/x/ansi"
)

func TestLaunchQuotaAlignment(t *testing.T) {
	for _, w := range []int{38, 52, 80, 92, 119} {
		cols := launchLayout(w, 20)
		if got := ansi.StringWidth(cols.labels()); got != w {
			t.Fatalf("header %d at %d", got, w)
		}
		for _, used := range []float64{0, 10, 91, 100} {
			r := selectedRow(false)
			r.add(rowStyle, left("命令", cols.name))
			r.add(muted, left("codex", cols.engine))
			r.add(secondary, left("model", cols.model))
			cols.reading(r, &card{read: true, q: quota.Quota{Windows: []quota.Window{{Name: "week", Used: used}}}}, "")
			s := ansi.Strip(r.render(w))
			if i := strings.Index(s, "%"); i < 0 || ansi.StringWidth(s[:i])+1 != w-cols.reset {
				t.Fatalf("misaligned at %d: %q", w, s)
			}
		}
	}
}
func TestFixedWindowsAndFallback(t *testing.T) {
	reset := time.Now().Add(90 * time.Minute)
	q := []quota.Quota{
		{Provider: "alpha", Windows: []quota.Window{{Name: "weekly", Used: 97, Resets: &reset}, {Name: "5h", Used: 67}}},
		{Provider: "b", Windows: []quota.Window{{Name: "5h", Used: 5}, {Name: "week", Used: 0}}},
	}
	lines := strings.Split(ansi.Strip(InlineQuota(q, 90)), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "Reset") || !strings.Contains(lines[1], "1h30m") {
		t.Fatalf("missing reset: %q", lines)
	}
	for i := 1; i <= 2; i++ {
		if strings.Index(lines[i], "%") != strings.Index(lines[0], "5h")+1 || strings.LastIndex(lines[i], "%") != strings.Index(lines[0], "week")+3 {
			t.Fatalf("unaligned %q", lines)
		}
	}
	q[1].Windows[0].Name = "weekly"
	got := ansi.Strip(InlineQuota(q, 90))
	if !strings.Contains(got, "95%") || !strings.Contains(got, "100%") {
		t.Fatalf("colliding periods lost: %q", got)
	}
}
func TestEditorShowsFullSections(t *testing.T) {
	a := inlineFixture(t, "https://origin.example")
	press(a, "o")
	s := ansi.Strip(a.View())
	for _, label := range []string{"Defaults", "Launch", "Quota", "Base URL", "API key", "1234"} {
		if !strings.Contains(s, label) {
			t.Errorf("%q missing in %q", label, s)
		}
	}
}
func TestUsageRowsAligned(t *testing.T) {
	a := newApp(testConfig())
	a.Update(usageLoadedMsg{rows: []usage.Row{
		{Provider: "alpha", Date: "2026-01-01", Model: "one", Requests: 4, Tokens: usage.Tokens{Input: 900}},
		{Provider: "beta", Date: "2026-01-01", Model: "two", Requests: 1, Tokens: usage.Tokens{Input: 100}},
	}})
	press(a, "3")
	s := ansi.Strip(a.View())
	for _, word := range []string{"Share", "90.0%", "10.0%", "5 requests"} {
		if !strings.Contains(s, word) {
			t.Fatalf("missing %q in %q", word, s)
		}
	}
}
