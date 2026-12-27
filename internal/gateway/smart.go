package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/quota"
)

// quotaEvery is how often the gateway reads the quota of smart pools' members.
var quotaEvery = 5 * time.Minute

// allowance is what the last quota reading said of a provider.
type allowance struct {
	known   bool
	spent   bool
	hasLeft bool
	minLeft float64    // minimum remaining share across windows (0..100)
	back    *time.Time // when a spent provider has allowance again
	next    *time.Time // the soonest reset among windows with allowance left
}

func allowanceOf(q quota.Quota) allowance {
	if q.Error != "" {
		return allowance{}
	}
	spent, back := q.Spent()
	al := allowance{known: true, spent: spent, back: back, next: q.NextReset()}
	if len(q.Windows) > 0 {
		minLeft := 100.0
		for _, w := range q.Windows {
			if left := w.Left(); left < minLeft {
				minLeft = left
			}
		}
		al.hasLeft = true
		al.minLeft = minLeft
	} else if q.Limit != nil && *q.Limit > 0 && q.Used != nil {
		left := (*q.Limit - *q.Used) / *q.Limit * 100
		if left < 0 {
			left = 0
		}
		al.hasLeft = true
		al.minLeft = left
	}
	return al
}

// belowReserve reports whether the member has a known remaining share below reserve%.
func (a allowance) belowReserve(reserve float64) bool {
	if reserve <= 0 || !a.known || !a.hasLeft {
		return false
	}
	return a.minLeft < reserve
}

// Classes of smart ranking, best first.
const (
	rankResets  = iota // allowance left, and a window that resets (or most-left with known left)
	rankUnknown        // allowance left with no reset (a balance), or not read yet
	rankSpent          // nothing left until back
)

// smartRank orders members for the smart strategy.
// Under PreferSoonestReset (default): allowance that resets soonest first, so
// the least of it is lost at the reset (tie-broken by higher remaining share).
// Under PreferMostLeft: highest remaining percentage first.
type smartRank struct {
	class  int
	prefer string
	at     time.Time
	left   float64
}

func (a allowance) rank(prefer string) smartRank {
	switch {
	case !a.known:
		return smartRank{class: rankUnknown, prefer: prefer}
	case a.spent:
		r := smartRank{class: rankSpent, prefer: prefer}
		if a.back != nil {
			r.at = *a.back
		}
		return r
	case prefer == config.PreferMostLeft && a.hasLeft:
		return smartRank{class: rankResets, prefer: prefer, left: a.minLeft}
	case a.next != nil:
		return smartRank{class: rankResets, prefer: prefer, at: *a.next, left: a.minLeft}
	case a.hasLeft && prefer == config.PreferMostLeft:
		return smartRank{class: rankResets, prefer: prefer, left: a.minLeft}
	}
	return smartRank{class: rankUnknown, prefer: prefer, left: a.minLeft}
}

// before reports whether r ranks ahead of o.
func (r smartRank) before(o smartRank) bool {
	if r.class != o.class {
		return r.class < o.class
	}
	if r.class == rankResets && r.prefer == config.PreferMostLeft {
		if r.left != o.left {
			return r.left > o.left
		}
	}
	if r.at.IsZero() || o.at.IsZero() {
		if !r.at.IsZero() != !o.at.IsZero() {
			return !r.at.IsZero() && o.at.IsZero()
		}
		return r.left > o.left
	}
	if !r.at.Equal(o.at) {
		return r.at.Before(o.at)
	}
	return r.left > o.left
}

// poolNeedsQuota reports whether any tier in pool p uses StrategySmart or a Reserve threshold.
func poolNeedsQuota(p config.Provider) bool {
	for _, t := range p.EffectiveTiers() {
		if t.Strategy == config.StrategySmart {
			return true
		}
		if r, err := config.ParseReserve(t.Reserve); err == nil && r > 0 {
			return true
		}
	}
	return false
}

// smartLeaves is every concrete provider under a pool that reads quota (smart or reserve), at any depth.
func smartLeaves(cfg *config.Config) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range cfg.Names() {
		p := cfg.Providers[name]
		if !p.IsPool() || !poolNeedsQuota(p) {
			continue
		}
		for _, l := range cfg.Leaves(name) {
			if !seen[l] {
				seen[l] = true
				out = append(out, l)
			}
		}
	}
	return out
}

// refreshQuota reads the quota of every smart pool's members now, then every
// quotaEvery and whenever the config is reloaded, until ctx ends. Only smart
// pools cause a balance query; no other routing does.
func (s *Server) refreshQuota(ctx context.Context) {
	t := time.NewTicker(quotaEvery)
	defer t.Stop()
	for {
		s.readQuota(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.quotaKick:
		}
	}
}

// readQuota reads the smart members of the local pools and of the service's.
func (s *Server) readQuota(ctx context.Context) {
	s.readQuotaOf(ctx, s.config(), s.st)
	s.readQuotaOf(ctx, s.svc.Load(), s.sst)
}

// readQuotaOf asks each smart member's source once per account and records
// it in st.
func (s *Server) readQuotaOf(ctx context.Context, cfg *config.Config, st *state) {
	leaves := smartLeaves(cfg)
	if len(leaves) == 0 {
		return
	}
	type ask struct {
		name    string
		p       config.Provider
		key     string
		members []string
	}
	byAccount := map[string]*ask{}
	var asks []*ask
	for _, l := range leaves {
		p := cfg.ForQuota(cfg.Providers[l])
		key, err := s.res.Resolve(p)
		if err != nil {
			continue
		}
		k := quota.DedupKey(p, key)
		if a := byAccount[k]; a != nil {
			a.members = append(a.members, l)
			continue
		}
		a := &ask{name: l, p: p, key: key, members: []string{l}}
		byAccount[k] = a
		asks = append(asks, a)
	}
	var wg sync.WaitGroup
	for _, a := range asks {
		wg.Add(1)
		go func(a *ask) {
			defer wg.Done()
			al := allowanceOf(s.queryQuota(ctx, a.name, a.p, a.key))
			st.mu.Lock()
			for _, m := range a.members {
				st.quota[m] = al
			}
			st.mu.Unlock()
		}(a)
	}
	wg.Wait()
}
