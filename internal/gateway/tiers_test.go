package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/quota"
)

func TestTierReserveAndFallback(t *testing.T) {
	now := time.Now()
	soon := now.Add(time.Hour)
	later := now.Add(5 * time.Hour)

	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"sub-a":  {Kind: config.KindClaude, BaseURL: "https://a.example", APIKey: "k1"},
			"sub-b":  {Kind: config.KindClaude, BaseURL: "https://b.example", APIKey: "k2"},
			"relay":  {Kind: config.KindClaude, BaseURL: "https://r.example", APIKey: "k3"},
			"backup": {Kind: config.KindClaude, BaseURL: "https://bk.example", APIKey: "k4"},
			"work": {
				Kind: config.KindClaude,
				Tiers: []config.Tier{
					{Members: []string{"sub-a", "sub-b"}, Strategy: config.StrategySmart, Reserve: "10%", Prefer: config.PreferSoonestReset},
					{Members: []string{"relay", "backup"}, Strategy: config.StrategyOrder},
				},
			},
		},
	}

	st := newState()
	// sub-a resets soonest, but only has 8% left (< 10% reserve).
	// sub-b has 45% left and resets later.
	st.quota["sub-a"] = allowanceOf(quota.Quota{Windows: []quota.Window{{Name: "5h", Used: 92, Resets: &soon}}})
	st.quota["sub-b"] = allowanceOf(quota.Quota{Windows: []quota.Window{{Name: "5h", Used: 55, Resets: &later}}})

	got := st.candidates(cfg, "work", cfg.Providers["work"], "")
	if len(got) != 4 {
		t.Fatalf("got %d routes, want 4", len(got))
	}
	// Expected order: sub-b (Tier 1 ready) -> relay, backup (Tier 2 ready) -> sub-a (Tier 1 reserved)
	want := []string{"sub-b", "relay", "backup", "sub-a"}
	for i, w := range want {
		if got[i].member != w {
			t.Fatalf("route[%d] = %s, want %s (full: %+v)", i, got[i].member, w, got)
		}
	}

	// Now sub-b also drops below 10% reserve -> Tier 2 (relay) must take over!
	st.quota["sub-b"] = allowanceOf(quota.Quota{Windows: []quota.Window{{Name: "5h", Used: 95, Resets: &later}}})
	// Even if a conversation was previously stuck to sub-b, dropping below reserve must release affinity.
	st.sticks[key("work", "conv-1")] = stickEntry{member: "sub-b", at: now, cache: 4096}
	got2 := st.candidates(cfg, "work", cfg.Providers["work"], "conv-1")
	if got2[0].member != "relay" {
		t.Fatalf("after tier 1 below reserve, route[0] = %s, want relay", got2[0].member)
	}
}

func TestSmartPreferMostLeft(t *testing.T) {
	now := time.Now()
	soon := now.Add(30 * time.Minute)
	later := now.Add(4 * time.Hour)

	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"a": {Kind: config.KindClaude, BaseURL: "https://a.example", APIKey: "k1"},
			"b": {Kind: config.KindClaude, BaseURL: "https://b.example", APIKey: "k2"},
			"p": {
				Kind:     config.KindClaude,
				Members:  []string{"a", "b"},
				Strategy: config.StrategySmart,
				Prefer:   config.PreferMostLeft,
			},
		},
	}

	st := newState()
	st.quota["a"] = allowanceOf(quota.Quota{Windows: []quota.Window{{Name: "5h", Used: 70, Resets: &soon}}})  // 30% left
	st.quota["b"] = allowanceOf(quota.Quota{Windows: []quota.Window{{Name: "5h", Used: 15, Resets: &later}}}) // 85% left

	got := st.candidates(cfg, "p", cfg.Providers["p"], "")
	if got[0].member != "b" {
		t.Fatalf("prefer most-left picked %s, want b (85%% left)", got[0].member)
	}
}

func TestPoolModelRoutes(t *testing.T) {
	var hitCheap, hitMain int
	cheapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCheap++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"cheap"}]}`))
	}))
	defer cheapSrv.Close()

	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitMain++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"text","text":"main"}]}`))
	}))
	defer mainSrv.Close()

	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"cheap": {Kind: config.KindClaude, BaseURL: cheapSrv.URL, APIKey: "k1"},
			"main":  {Kind: config.KindClaude, BaseURL: mainSrv.URL, APIKey: "k2"},
			"work": {
				Kind:    config.KindClaude,
				Members: []string{"main"},
				Routes:  map[string]string{"haiku": "cheap"},
			},
		},
	}

	srv := New(cfg)
	h := srv.Handler()

	send := func(model string) {
		body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{}})
		req := httptest.NewRequest(http.MethodPost, "/p/work/v1/messages", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("model %s returned %d: %s", model, rec.Code, rec.Body.String())
		}
	}

	send("claude-haiku-4-5-20251001")
	send("claude-sonnet-4-6")

	if hitCheap != 1 || hitMain != 1 {
		t.Fatalf("hits: cheap=%d main=%d, want 1 and 1", hitCheap, hitMain)
	}
}
