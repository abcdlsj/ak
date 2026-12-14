package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/provider"
	"github.com/abcdlsj/ak/internal/quota"
)

const agyPoolQuotaTimeout = 8 * time.Second

type agyCandidate struct {
	name     string
	provider config.Provider
}

type agyQuotaFn func(ctx context.Context, name string, p config.Provider) quota.Quota

// pickAntigravityMember selects one concrete signed-in antigravity provider
// from an antigravity pool at launch time (no HTTP gateway needed).
func pickAntigravityMember(
	ctx context.Context,
	cfg *config.Config,
	poolName string,
	pool config.Provider,
	rotatePath string,
	fetchQuota agyQuotaFn,
) (string, config.Provider, error) {
	name, p, _, err := pickLaunchPoolMember(ctx, cfg, poolName, pool, rotatePath, fetchQuota)
	return name, p, err
}

// pickLaunchPoolMember selects one concrete signed-in provider from any
// launch-time pool (antigravity or native-OAuth claude/codex/pi) by evaluating
// its tiers in order with reserve, prefer, order, rotate and smart strategies.
func pickLaunchPoolMember(
	ctx context.Context,
	cfg *config.Config,
	poolName string,
	pool config.Provider,
	rotatePath string,
	fetchQuota agyQuotaFn,
) (string, config.Provider, string, error) {
	tiers := pool.EffectiveTiers()
	if len(tiers) == 0 {
		return "", config.Provider{}, "", fmt.Errorf("pool %q has no members", poolName)
	}

	var fallback *agyCandidate
	var fallbackReason string

	for ti, tier := range tiers {
		all := flattenLaunchTierMembers(cfg, pool, tier.Members, pool.Model, 0, map[string]bool{})
		var signedIn []agyCandidate
		for _, c := range all {
			if isLaunchMemberSignedIn(c.provider) {
				signedIn = append(signedIn, c)
			}
		}
		if len(signedIn) == 0 {
			continue
		}

		strategy := tier.Strategy
		if strategy == "" {
			if pool.Kind == config.KindAntigravity {
				strategy = config.StrategySmart
			} else {
				strategy = config.StrategyOrder
			}
		}
		reserve, _ := config.ParseReserve(tier.Reserve)
		needsQuota := strategy == config.StrategySmart || strategy == config.StrategyLeastUsed || reserve > 0

		var quotas map[string]quota.Quota
		if needsQuota {
			quotas = fetchLaunchQuotas(ctx, signedIn, fetchQuota)
		}

		var ready, below []agyCandidate
		for _, c := range signedIn {
			q, hasQ := quotas[c.name]
			if hasQ && isQuotaExhaustedOrReserved(q, reserve) {
				below = append(below, c)
			} else {
				ready = append(ready, c)
			}
		}

		if len(ready) == 0 {
			// Remember the best below-reserve/spent member in case later tiers are also empty.
			if fallback == nil && len(below) > 0 {
				chosen := selectFromLaunchBucket(below, strategy, tier.Prefer, quotas, rotatePath, poolName, ti)
				c := chosen
				fallback = &c
				fallbackReason = formatLaunchReason(c.name, quotas[c.name], ti+1, strategy, true)
			}
			continue
		}

		chosen := selectFromLaunchBucket(ready, strategy, tier.Prefer, quotas, rotatePath, poolName, ti)
		reason := formatLaunchReason(chosen.name, quotas[chosen.name], ti+1, strategy, false)
		return chosen.name, inheritPoolVariants(chosen.provider, pool), reason, nil
	}

	if fallback != nil {
		return fallback.name, inheritPoolVariants(fallback.provider, pool), fallbackReason, nil
	}
	if pool.Kind == config.KindAntigravity {
		return "", config.Provider{}, "", fmt.Errorf("antigravity pool %q has no signed-in members; sign in with `ak login <member>`", poolName)
	}
	return "", config.Provider{}, "", fmt.Errorf("pool %q has no signed-in members; sign in with `ak login <member>`", poolName)
}

func isLaunchMemberSignedIn(p config.Provider) bool {
	if p.Kind == config.KindAntigravity {
		if p.GeminiDir == "" {
			return false
		}
		_, err := provider.ReadAntigravityToken(config.ExpandHome(p.GeminiDir))
		return err == nil
	}
	auth := provider.ReadNativeAuth(p)
	return auth.State != "missing"
}

func inheritPoolVariants(p, pool config.Provider) config.Provider {
	if p.DefaultVariant == "" && pool.DefaultVariant != "" {
		p.DefaultVariant = pool.DefaultVariant
	}
	if len(pool.Variants) > 0 {
		merged := make(map[string]config.Variant, len(pool.Variants)+len(p.Variants))
		for k, v := range pool.Variants {
			merged[k] = v
		}
		for k, v := range p.Variants {
			merged[k] = v
		}
		p.Variants = merged
	}
	return p
}

func flattenLaunchTierMembers(
	cfg *config.Config,
	pool config.Provider,
	members []string,
	inheritedModel string,
	depth int,
	seen map[string]bool,
) []agyCandidate {
	if depth > config.MaxPoolDepth {
		return nil
	}
	var out []agyCandidate
	for _, m := range members {
		mp, ok := cfg.Providers[m]
		if !ok || mp.Kind != pool.Kind {
			continue
		}
		model := pool.MemberModels[m]
		if model == "" {
			model = mp.Model
		}
		if model == "" {
			model = inheritedModel
		}
		if mp.IsPool() {
			out = append(out, flattenLaunchTierMembers(cfg, mp, mp.AllMembers(), model, depth+1, seen)...)
			continue
		}
		if seen[m] {
			continue
		}
		seen[m] = true
		cp := mp
		if model != "" {
			cp.Model = model
		}
		out = append(out, agyCandidate{name: m, provider: cp})
	}
	return out
}

func fetchLaunchQuotas(ctx context.Context, candidates []agyCandidate, fetch agyQuotaFn) map[string]quota.Quota {
	if fetch == nil {
		fetch = defaultAgyQuotaFetch
	}
	qctx, cancel := context.WithTimeout(ctx, agyPoolQuotaTimeout)
	defer cancel()

	out := make(map[string]quota.Quota, len(candidates))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range candidates {
		wg.Add(1)
		go func(cand agyCandidate) {
			defer wg.Done()
			q := fetch(qctx, cand.name, cand.provider)
			mu.Lock()
			out[cand.name] = q
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	return out
}

func isQuotaExhaustedOrReserved(q quota.Quota, reserve float64) bool {
	if q.Error != "" || q.NoSource {
		return false
	}
	if spent, _ := q.Spent(); spent {
		return true
	}
	if reserve > 0 {
		s := scoreAntigravityQuota(q)
		if s >= 0 && s < reserve {
			return true
		}
	}
	return false
}

func selectFromLaunchBucket(
	candidates []agyCandidate,
	strategy, prefer string,
	quotas map[string]quota.Quota,
	rotatePath, poolName string,
	tierIdx int,
) agyCandidate {
	if len(candidates) == 1 {
		return candidates[0]
	}
	switch strategy {
	case config.StrategyOrder:
		return candidates[0]
	case config.StrategyRotate:
		key := poolName
		if tierIdx > 0 {
			key = fmt.Sprintf("%s:t%d", poolName, tierIdx)
		}
		idx := nextAgyRotateIndex(rotatePath, key)
		return candidates[idx%len(candidates)]
	default: // smart / least-used
		ranked := append([]agyCandidate(nil), candidates...)
		sort.SliceStable(ranked, func(i, j int) bool {
			qi, qj := quotas[ranked[i].name], quotas[ranked[j].name]
			if prefer == config.PreferSoonestReset {
				ri, rj := qi.NextReset(), qj.NextReset()
				if ri != nil && rj != nil && !ri.Equal(*rj) {
					return ri.Before(*rj)
				}
				if (ri != nil) != (rj != nil) {
					return ri != nil
				}
			}
			return agyQuotaBetter(scoreAntigravityQuota(qi), scoreAntigravityQuota(qj))
		})
		return ranked[0]
	}
}

func formatLaunchReason(member string, q quota.Quota, tier int, strategy string, fallback bool) string {
	var parts []string
	if score := scoreAntigravityQuota(q); score >= 0 {
		parts = append(parts, fmt.Sprintf("%.0f%% left", score))
	}
	if r := q.NextReset(); r != nil {
		if d := time.Until(*r); d > 0 {
			parts = append(parts, "resets "+shortDuration(d))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("tier %d · %s", tier, strategy))
	}
	if fallback {
		parts = append(parts, "fallback")
	}
	return strings.Join(parts, ", ")
}

func shortDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

func defaultAgyQuotaFetch(ctx context.Context, name string, p config.Provider) quota.Quota {
	qp := p
	if qp.Kind == config.KindAntigravity && qp.Quota == "" && qp.QuotaCmd == "" {
		qp.Quota = "antigravity"
	}
	return quota.Query(ctx, name, qp, "")
}

// scoreAntigravityQuota returns:
//   - (0, 100]: binding remaining share across reported windows
//   - 0: confirmed spent
//   - -1: unknown / fetch failed (preferred over confirmed spent, behind >0)
func scoreAntigravityQuota(q quota.Quota) float64 {
	if q.Error != "" || q.NoSource {
		return -1
	}
	if spent, _ := q.Spent(); spent {
		return 0
	}
	if len(q.Windows) > 0 {
		minLeft := 100.0
		for _, w := range q.Windows {
			if left := w.Left(); left < minLeft {
				minLeft = left
			}
		}
		return minLeft
	}
	if q.Limit != nil && *q.Limit > 0 && q.Used != nil {
		left := (*q.Limit - *q.Used) / *q.Limit * 100
		if left < 0 {
			return 0
		}
		return left
	}
	return -1
}

// agyQuotaBetter ranks positive remaining quota > unknown (-1) > spent (0).
func agyQuotaBetter(a, b float64) bool {
	rank := func(s float64) int {
		switch {
		case s > 0:
			return 2
		case s < 0:
			return 1
		default:
			return 0
		}
	}
	ra, rb := rank(a), rank(b)
	if ra != rb {
		return ra > rb
	}
	return a > b
}

func defaultAgyRotatePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "ak", "agy-pool-rotate.json")
}

func nextAgyRotateIndex(path, poolName string) int {
	if path == "" {
		return 0
	}
	state := map[string]int{}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &state)
	}
	idx := state[poolName]
	state[poolName] = idx + 1
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		if raw, err := json.Marshal(state); err == nil {
			tmp := path + ".tmp"
			if os.WriteFile(tmp, raw, 0o600) == nil {
				_ = os.Rename(tmp, path)
			}
		}
	}
	return idx
}
