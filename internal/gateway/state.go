package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/abcdlsj/ak/internal/config"
)

// state is the gateway's in-memory view of member health and use.
type state struct {
	mu     sync.Mutex
	cool   map[string]time.Time // pool\x00member -> cooling until
	fails  map[string]int       // pool\x00member -> consecutive failures
	turns  map[string]int       // pool -> rotate counter
	used   map[string]tokenUse  // pool\x00member -> decayed served count
	series map[string]*minuteSeries
	okN    map[string]int64      // pool\x00member -> requests served
	failN  map[string]int64      // pool\x00member -> failed attempts
	sticks map[string]stickEntry // pool\x00conversation -> member that answered it
	quota  map[string]allowance  // concrete provider -> its last quota reading, for smart
	dirty  bool                  // the conversation table changed since it was saved
}

// gate bounds how many requests run at once; over the limit a caller is
// refused rather than queued.
type gate struct {
	mu    sync.Mutex
	n     int
	limit int
}

func (g *gate) setLimit(n int) {
	g.mu.Lock()
	g.limit = n
	g.mu.Unlock()
}

func (g *gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.limit > 0 && g.n >= g.limit {
		return false
	}
	g.n++
	return true
}

func (g *gate) leave() {
	g.mu.Lock()
	if g.n > 0 {
		g.n--
	}
	g.mu.Unlock()
}

// lanes bounds how many requests go to each member at once. A caller over the
// limit waits its turn, first first; waiting is not a failure and never moves
// the request to another member.
type lanes struct {
	mu sync.Mutex
	m  map[string]*lane
}

type lane struct {
	limit int
	busy  int
	queue []chan struct{}
}

func newLanes() *lanes { return &lanes{m: map[string]*lane{}} }

// acquire waits for a slot on who's lane, in turn. It answers a release to
// call once the request is done, and false when ctx ended first.
func (l *lanes) acquire(ctx context.Context, who string, limit int) (func(), bool) {
	if limit <= 0 {
		return func() {}, true
	}
	l.mu.Lock()
	ln := l.m[who]
	if ln == nil {
		ln = &lane{}
		l.m[who] = ln
	}
	ln.limit = limit
	if ln.busy < limit && len(ln.queue) == 0 {
		ln.busy++
		l.mu.Unlock()
		return l.releaser(who, ln), true
	}
	ch := make(chan struct{})
	ln.queue = append(ln.queue, ch)
	l.mu.Unlock()
	select {
	case <-ch:
		return l.releaser(who, ln), true
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, c := range ln.queue {
		if c == ch {
			ln.queue = append(ln.queue[:i], ln.queue[i+1:]...)
			l.drop(who, ln)
			return nil, false
		}
	}
	// granted as ctx ended: the slot is given on to the next
	ln.busy--
	ln.grant()
	l.drop(who, ln)
	return nil, false
}

// releaser gives the slot back, once however often it is called.
func (l *lanes) releaser(who string, ln *lane) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			ln.busy--
			ln.grant()
			l.drop(who, ln)
			l.mu.Unlock()
		})
	}
}

// grant lets those first in the queue go while there is room.
func (ln *lane) grant() {
	for len(ln.queue) > 0 && ln.busy < ln.limit {
		ln.busy++
		close(ln.queue[0])
		ln.queue = ln.queue[1:]
	}
}

// drop forgets a lane nobody holds or waits on.
func (l *lanes) drop(who string, ln *lane) {
	if ln.busy <= 0 && len(ln.queue) == 0 && l.m[who] == ln {
		delete(l.m, who)
	}
}

type tokenUse struct {
	n  float64
	at time.Time
}

type stickEntry struct {
	member string
	at     time.Time
	// cache is how many tokens the last answer read from the vendor's cache
	// or wrote to it, or cacheUnknown when nobody read it.
	cache int64
}

func newState() *state {
	return &state{
		cool:   map[string]time.Time{},
		fails:  map[string]int{},
		turns:  map[string]int{},
		used:   map[string]tokenUse{},
		series: map[string]*minuteSeries{},
		okN:    map[string]int64{},
		failN:  map[string]int64{},
		sticks: map[string]stickEntry{},
		quota:  map[string]allowance{},
	}
}

func key(pool, member string) string { return pool + "\x00" + member }

func (u tokenUse) now(t time.Time) float64 {
	return u.n * math.Exp2(-t.Sub(u.at).Seconds()/halfLife.Seconds())
}

	// route is one way to answer a pool's request: a concrete provider, and the
	// model to ask it for (empty passes the request's model through). A member may
	// be an account, which is resolved into the provider the pool's engine gives
	// it, so a pool over accounts needs no provider of its own for each.
type route struct {
	member   string
	model    string
	p        config.Provider
	reserved bool // true when member is healthy but below reserve or spent
}

// candidates orders the concrete providers a pool's request may go to: ready
// ones (healthy and above reserve) by tier and strategy first — the
// conversation's own answerer ahead of them if still ready — then reserved/spent
// ones, then cooling ones by when they come back.
//
// Health, usage and affinity are kept per (pool, concrete provider), for the
// pool the request came to, however deep the provider sits in it.
func (s *state) candidates(cfg *config.Config, pool string, p config.Provider, conv string) []route {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	var ready, reserved, cooling []route
	seen := map[string]bool{}
	for _, rt := range s.order(cfg, pool, pool, p, "", now, 0) {
		if seen[rt.member] {
			continue // reached through two sub-pools: the first place counts
		}
		seen[rt.member] = true
		if !s.coolingUntil(pool, rt.member, now).IsZero() {
			cooling = append(cooling, rt)
		} else if rt.reserved {
			reserved = append(reserved, rt)
		} else {
			ready = append(ready, rt)
		}
	}
	sort.SliceStable(cooling, func(i, j int) bool {
		return s.coolingUntil(pool, cooling[i].member, now).Before(s.coolingUntil(pool, cooling[j].member, now))
	})

	// Affinity: a conversation stays with the member that answered it as long as
	// it is still ready (not cooling and not below reserve).
	if conv != "" {
		if m, ok := s.stickOf(pool, conv, now); ok {
			for i, h := range ready {
				if h.member == m {
					ordered := make([]route, 0, len(ready))
					ordered = append(ordered, h)
					ordered = append(ordered, ready[:i]...)
					ordered = append(ordered, ready[i+1:]...)
					ready = ordered
					break
				}
			}
		}
	}
	out := make([]route, 0, len(ready)+len(reserved)+len(cooling))
	out = append(out, ready...)
	out = append(out, reserved...)
	out = append(out, cooling...)
	return out
}

// coolingUntil is when a pool's member comes back, or zero when it is not
// cooling. The caller holds the lock.
func (s *state) coolingUntil(pool, member string, now time.Time) time.Time {
	if until, ok := s.cool[key(pool, member)]; ok && until.After(now) {
		return until
	}
	return time.Time{}
}

// order lists the concrete providers under p, reached as name inside the
// request's pool top, evaluating p's tiers in priority order. Each tier's ready
// members precede later tiers' ready members; below-reserve/spent members fall
// behind all tiers' ready members; cooling members come last. The caller holds
// the lock.
func (s *state) order(cfg *config.Config, top, name string, p config.Provider, model string, now time.Time, depth int) []route {
	type entry struct {
		routes   []route
		healthy  bool
		reserved bool
		back     time.Time // soonest a cooling entry comes back
		used     float64
		rank     smartRank
	}
	tiers := p.EffectiveTiers()
	var allReady, allReserved, allCooling []route
	for ti, tier := range tiers {
		reserve, _ := config.ParseReserve(tier.Reserve)
		var ready, reserved, cooling []entry
		for _, m := range tier.Members {
			mp, ok := cfg.Providers[m]
			if !ok {
				if mp, ok = cfg.OnAccount(m, p.Kind); !ok {
					continue
				}
			}
			mm := model
			if v := p.MemberModels[m]; v != "" {
				mm = v
			}
			var rs []route
			if mp.IsPool() {
				if depth >= config.MaxPoolDepth {
					continue
				}
				rs = s.order(cfg, top, m, mp, mm, now, depth+1)
			} else {
				rs = []route{{member: m, model: mm, p: mp}}
			}
			if len(rs) == 0 {
				continue
			}
			e := entry{routes: rs, rank: smartRank{class: rankUnknown, prefer: tier.Prefer}}
			anyReady := false
			for i, rt := range rs {
				until := s.coolingUntil(top, rt.member, now)
				if until.IsZero() {
					e.healthy = true
				} else if e.back.IsZero() || until.Before(e.back) {
					e.back = until
				}
				e.used += s.used[key(top, rt.member)].now(now)
				al := s.quota[rt.member]
				isRes := rt.reserved || al.spent || al.belowReserve(reserve)
				if until.IsZero() && !isRes {
					anyReady = true
				}
				if r := al.rank(tier.Prefer); i == 0 || r.before(e.rank) {
					e.rank = r
				}
			}
			if !e.healthy {
				cooling = append(cooling, e)
			} else if !anyReady {
				e.reserved = true
				for i := range e.routes {
					e.routes[i].reserved = true
				}
				reserved = append(reserved, e)
			} else {
				ready = append(ready, e)
			}
		}
		sort.SliceStable(cooling, func(i, j int) bool { return cooling[i].back.Before(cooling[j].back) })

		switch tier.Strategy {
		case config.StrategyRotate:
			if n := len(ready); n > 1 {
				tk := top
				if name != top {
					tk = key(top, name)
				}
				if len(tiers) > 1 {
					tk = fmt.Sprintf("%s\x00t%d", tk, ti)
				}
				k := s.turns[tk] % n
				s.turns[tk]++
				ready = append(append([]entry{}, ready[k:]...), ready[:k]...)
			}
		case config.StrategyLeastUsed:
			sort.SliceStable(ready, func(i, j int) bool { return ready[i].used < ready[j].used })
		case config.StrategySmart:
			sort.SliceStable(ready, func(i, j int) bool { return ready[i].rank.before(ready[j].rank) })
		}
		if tier.Strategy == config.StrategySmart {
			sort.SliceStable(reserved, func(i, j int) bool { return reserved[i].rank.before(reserved[j].rank) })
		}

		for _, e := range ready {
			allReady = append(allReady, e.routes...)
		}
		for _, e := range reserved {
			allReserved = append(allReserved, e.routes...)
		}
		for _, e := range cooling {
			allCooling = append(allCooling, e.routes...)
		}
	}
	out := make([]route, 0, len(allReady)+len(allReserved)+len(allCooling))
	out = append(out, allReady...)
	out = append(out, allReserved...)
	out = append(out, allCooling...)
	return out
}

// noteCache records how much of the answer on member came from the vendor's
// cache or went into it, which decides whether the conversation is worth
// keeping there.
func (s *state) noteCache(pool, member, conv string, cache int64) {
	if conv == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.sticks[key(pool, conv)]
	if !ok || e.member != member {
		return
	}
	e.cache = cache
	s.sticks[key(pool, conv)] = e
	s.dirty = true
}

// stickOf is the member that answered a conversation, if keeping it there is
// still worth what it costs to leave: the vendor has not let go of the prompt,
// and what it cached of it is more than a name. The caller holds the lock.
func (s *state) stickOf(pool, conv string, now time.Time) (string, bool) {
	e, ok := s.sticks[key(pool, conv)]
	if !ok || now.Sub(e.at) > affinityTTL {
		return "", false
	}
	if now.Sub(e.at) > affinityWarm {
		return "", false
	}
	if e.cache != cacheUnknown && e.cache < affinityWorth {
		return "", false
	}
	return e.member, true
}

// evictSticks drops the expired conversations, then the oldest until within
// the bound. The caller holds the lock.
func (s *state) evictSticks(now time.Time) {
	for k, e := range s.sticks {
		if now.Sub(e.at) > affinityTTL {
			delete(s.sticks, k)
		}
	}
	if len(s.sticks) <= affinityMax {
		return
	}
	type kv struct {
		k  string
		at time.Time
	}
	all := make([]kv, 0, len(s.sticks))
	for k, e := range s.sticks {
		all = append(all, kv{k, e.at})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, x := range all {
		if len(s.sticks) <= affinityMax {
			break
		}
		delete(s.sticks, x.k)
	}
}

func (s *state) succeeded(pool, member, conv string) {
	k := key(pool, member)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cool, k)
	delete(s.fails, k)
	u := s.used[k]
	s.used[k] = tokenUse{n: u.now(now) + 1, at: now}
	s.record(pool, member, true)
	if conv == "" {
		return
	}
	// The cache this answer used is not known yet; noteCache says it once the
	// reply has been read. A different member has none of it either way.
	s.sticks[key(pool, conv)] = stickEntry{member: member, at: now, cache: cacheUnknown}
	s.dirty = true
	if len(s.sticks) > affinityMax {
		s.evictSticks(now)
	}
}

func (s *state) failed(pool, member string, after time.Duration) {
	k := key(pool, member)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails[k]++
	s.record(pool, member, false)
	base := baseCooldown << min(s.fails[k]-1, 10)
	if base > maxCooldown {
		base = maxCooldown
	}
	// The vendor's own word of when it is back is kept as given, longer or
	// shorter than ours.
	d := base
	if after > d {
		d = after
	}
	if d > maxCooldown {
		d = maxCooldown
	}
	// Our own backoff gains a fifth of jitter, so members that failed
	// together do not come back together, in one burst at the vendor.
	if d == base {
		d += time.Duration(rand.Int64N(int64(d/5) + 1))
		if d > maxCooldown {
			d = maxCooldown
		}
	}
	s.cool[k] = time.Now().Add(d)
}

// savedStick is one conversation's answerer as the affinity file holds it.
type savedStick struct {
	Pool   string    `json:"pool"`
	Conv   string    `json:"conv"`
	Member string    `json:"member"`
	At     time.Time `json:"at"`
	// Cache is absent for a table written before it was kept, which says
	// nothing either way, and so keeps as an unread one does.
	Cache *int64 `json:"cache,omitempty"`
}

// loadSticks reads the conversation table left by an earlier run, so a gateway
// restart does not hand every session to whoever routing puts first while the
// vendor still has it cached at the one before.
func (s *state) loadSticks(path string) {
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var saved []savedStick
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range saved {
		if x.Pool == "" || x.Conv == "" || x.Member == "" || now.Sub(x.At) > affinityTTL {
			continue
		}
		cache := int64(cacheUnknown)
		if x.Cache != nil {
			cache = *x.Cache
		}
		s.sticks[key(x.Pool, x.Conv)] = stickEntry{member: x.Member, at: x.At, cache: cache}
	}
	s.evictSticks(now)
}

// saveSticks writes the conversation table when it changed. A problem only
// costs the next run its affinity.
func (s *state) saveSticks(path string) {
	if path == "" {
		return
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	s.evictSticks(now)
	saved := make([]savedStick, 0, len(s.sticks))
	for k, e := range s.sticks {
		pool, conv, ok := strings.Cut(k, "\x00")
		if !ok {
			continue
		}
		x := savedStick{Pool: pool, Conv: conv, Member: e.member, At: e.at}
		if e.cache != cacheUnknown {
			cache := e.cache
			x.Cache = &cache
		}
		saved = append(saved, x)
	}
	s.dirty = false
	s.mu.Unlock()

	data, err := json.Marshal(saved)
	if err == nil {
		if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
			err = config.AtomicWrite(path, data, 0o600)
		}
	}
	if err != nil {
		// Not written: keep it dirty so the next flush tries again.
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
}
