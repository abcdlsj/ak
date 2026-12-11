package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	all := flattenAntigravityMembers(cfg, pool, pool.Model, 0, map[string]bool{})
	if len(all) == 0 {
		return "", config.Provider{}, fmt.Errorf("antigravity pool %q has no members", poolName)
	}

	var signedIn []agyCandidate
	for _, c := range all {
		if c.provider.GeminiDir == "" {
			continue
		}
		if _, err := provider.ReadAntigravityToken(config.ExpandHome(c.provider.GeminiDir)); err == nil {
			signedIn = append(signedIn, c)
		}
	}
	if len(signedIn) == 0 {
		return "", config.Provider{}, fmt.Errorf("antigravity pool %q has no signed-in members; sign in with `ak agy login <member>`", poolName)
	}

	var chosen agyCandidate
	if len(signedIn) == 1 {
		chosen = signedIn[0]
	} else {
		strategy := pool.Strategy
		if strategy == "" {
			strategy = config.StrategySmart
		}
		switch strategy {
		case config.StrategyOrder:
			chosen = signedIn[0]
		case config.StrategyRotate:
			idx := nextAgyRotateIndex(rotatePath, poolName)
			chosen = signedIn[idx%len(signedIn)]
		default: // smart / least-used
			chosen = pickBestAntigravityByQuota(ctx, signedIn, fetchQuota)
		}
	}

	// Inherit pool-level default variant / custom variants when the member
	// does not define them itself.
	p := chosen.provider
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
	return chosen.name, p, nil
}

func flattenAntigravityMembers(
	cfg *config.Config,
	pool config.Provider,
	inheritedModel string,
	depth int,
	seen map[string]bool,
) []agyCandidate {
	if depth > config.MaxPoolDepth {
		return nil
	}
	var out []agyCandidate
	for _, m := range pool.Members {
		mp, ok := cfg.Providers[m]
		if !ok || mp.Kind != config.KindAntigravity {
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
			out = append(out, flattenAntigravityMembers(cfg, mp, model, depth+1, seen)...)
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

func defaultAgyQuotaFetch(ctx context.Context, name string, p config.Provider) quota.Quota {
	qp := p
	if qp.Quota == "" && qp.QuotaCmd == "" {
		qp.Quota = "antigravity"
	}
	return quota.Query(ctx, name, qp, "")
}

func pickBestAntigravityByQuota(ctx context.Context, candidates []agyCandidate, fetch agyQuotaFn) agyCandidate {
	if fetch == nil {
		fetch = defaultAgyQuotaFetch
	}
	qctx, cancel := context.WithTimeout(ctx, agyPoolQuotaTimeout)
	defer cancel()

	scores := make([]float64, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func(idx int, cand agyCandidate) {
			defer wg.Done()
			q := fetch(qctx, cand.name, cand.provider)
			scores[idx] = scoreAntigravityQuota(q)
		}(i, c)
	}
	wg.Wait()

	best := 0
	for i := 1; i < len(candidates); i++ {
		if agyQuotaBetter(scores[i], scores[best]) {
			best = i
		}
	}
	return candidates[best]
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
