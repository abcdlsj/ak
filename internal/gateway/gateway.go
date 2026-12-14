// Package gateway is ak's local routing gateway for provider pools.
//
// A pool is a provider whose Members are other providers of the same kind. Its
// generated command points the engine at the gateway instead of an upstream, so
// the gateway sees every request, picks a member by the pool's strategy, injects
// that member's real key and hides it from the command. It speaks the same
// protocol as the engine: requests and responses pass through unchanged, except
// for the model name when a member maps one. Protocol translation is out of
// scope.
package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/secrets"
	"github.com/abcdlsj/ak/internal/translate"
)

// halfLife is how fast a member's served count stops counting against it when
// choosing by least-used: half after an hour.
const halfLife = time.Hour

// Cooldown bounds after a failure.
const (
	baseCooldown = 30 * time.Second
	maxCooldown  = 10 * time.Minute
)

// Bounds on a proxied request and its streams.
const (
	// maxBodyBytes is the largest request body buffered: failover replays it,
	// so it is held in memory and capped. A long prompt is a few megabytes;
	// 32 holds a whole one with room, and 256 of them in flight stay bounded.
	maxBodyBytes = 32 << 20
	// bodyReadTimeout is how long a client has to send its whole body.
	bodyReadTimeout = 60 * time.Second
	// maxErrorBody is how much of a 4xx body is read to classify its cause.
	maxErrorBody = 64 << 10
	// streamIdle is how long a stream may stall with no bytes before it is cut.
	streamIdle = 2 * time.Minute
	// streamHead is how much of an event stream is held back before its first
	// content, so an error that opens the stream can fail over.
	streamHead = 256 << 10
)

// Tunables for how long an upstream may take to answer with its headers. A
// stream opens quickly, so a silent member is left early; a plain request may
// legitimately think for minutes before its first byte, and since its reply is
// still being produced (and billed), it is not replayed elsewhere.
var (
	streamHeaderWait = 90 * time.Second
	plainHeaderWait  = 10 * time.Minute
)

// errHeaderWait is the cause recorded when an upstream sent no headers in time.
var errHeaderWait = errors.New("no response headers in time")

// errClientWrite marks a failure to write to the client: the agent hung up or
// was interrupted, which says nothing about the member.
var errClientWrite = errors.New("client write failed")

// Affinity bounds: how long a conversation's answerer is remembered, how many
// conversations are kept, and when staying there is worth it.
const (
	affinityTTL = 24 * time.Hour
	affinityMax = 512
	// affinityWarm is how long a conversation may sit idle before the vendor
	// has let go of its prompt. Past it nothing cached is lost by moving, so
	// the conversation is free to go where routing puts it. Anthropic and
	// OpenAI both keep a prefix about five minutes.
	affinityWarm = 5 * time.Minute
	// affinityWorth is how many tokens an answer read from the vendor's cache
	// or wrote to it to be worth keeping the conversation where it answered.
	// Shorter conversations leave no cache worth reading again, so pinning
	// them costs the strategy's choice and buys nothing.
	affinityWorth = 1024
	// cacheUnknown marks a conversation whose cache was never read: a pool's
	// own gateway does not tap its replies, so it keeps as it always has.
	cacheUnknown = -1
)

// Tunables, package variables so tests can shrink them.
var (
	// sameMemberRetries is how many times a transient failure retries the same
	// member before the request falls through to the next.
	sameMemberRetries = 1
	// retryPause is the pause before the first such retry; each after doubles.
	retryPause = time.Second
	// maxRetryWait bounds a retry pause so failover is not delayed past it.
	maxRetryWait = 8 * time.Second
)

// Server routes pool requests.
type Server struct {
	cfg    atomic.Pointer[config.Config]
	res    secrets.Resolver
	client *http.Client
	st     *state
	lanes  *lanes
	live   gate // how many requests are in flight

	// affinityPath is where the conversation table is kept between runs.
	affinityPath string
	// ref remembers what each account refused, and refusalPath is where it is
	// kept between runs.
	ref         *refusals
	refusalPath string

	// Logf, when set, logs routing decisions.
	Logf func(format string, a ...any)

	// queryQuota reads a provider's quota for smart pools; quotaKick asks for
	// a fresh reading, as after a reload.
	queryQuota func(ctx context.Context, name string, p config.Provider, key string) quota.Quota
	quotaKick  chan struct{}

	// The service's routes as pools (see routing), its own health and
	// affinity state, its usage and its accounts' last quota readings.
	svc             atomic.Pointer[config.Config]
	sst             *state
	svcAffinityPath string
	meter           *meter
	readings        readings
	// lat holds the service's recent timings per route.
	lat *latencies
}

// New builds a server over a config.
func New(cfg *config.Config) *Server {
	tr, _ := http.DefaultTransport.(*http.Transport)
	t := tr.Clone()
	// An agent fires several requests at one vendor at once; the default of
	// two idle connections per host makes the rest pay a TCP and TLS
	// handshake every time.
	t.MaxIdleConns = 128
	t.MaxIdleConnsPerHost = 32
	s := &Server{
		res:    secrets.Cached(secrets.Default()),
		client: &http.Client{Transport: t, CheckRedirect: sameHost},
		st:     newState(),
		lanes:  newLanes(),

		queryQuota: quota.Query,
		quotaKick:  make(chan struct{}, 1),
		sst:        newState(),
		readings:   readings{m: map[string]reading{}},
		lat:        newLatencies(),
		ref:        newRefusals(),
	}
	s.cfg.Store(cfg)
	s.svc.Store(routing(cfg))
	dir, err := config.DataDir()
	if err == nil {
		s.affinityPath = filepath.Join(dir, "affinity.json")
		s.svcAffinityPath = filepath.Join(dir, "service-affinity.json")
		s.refusalPath = filepath.Join(dir, "capabilities.json")
	}
	s.meter = newMeter(dir)
	return s
}

// config is the current config, which Reload may have replaced.
func (s *Server) config() *config.Config { return s.cfg.Load() }

// Reload swaps in a new config; the running gateway picks up an edited pool
// without a restart.
func (s *Server) Reload(cfg *config.Config) {
	s.cfg.Store(cfg)
	s.svc.Store(routing(cfg))
	s.logf("gateway reloaded %d provider(s)", len(cfg.Providers))
	select {
	case s.quotaKick <- struct{}{}:
	default:
	}
}

// Log writes a gateway message where Logf says to, else to the standard log.
func (s *Server) Log(format string, a ...any) { s.logf(format, a...) }

// Handler returns the gateway's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/stats", s.handleStats)
	mux.HandleFunc("/p/", s.handlePool)
	return mux
}

// handleHealth reports liveness and each pool member's state. Unlike /stats it
// is cheap and carries no traffic series, so a supervisor can poll it.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	now := time.Now()
	s.st.mu.Lock()
	type memberHealth struct {
		Cooling      bool       `json:"cooling"`
		CoolingUntil *time.Time `json:"cooling_until,omitempty"`
		OK           int64      `json:"ok"`
		Fail         int64      `json:"fail"`
		// Spent and Back are the last quota reading, for smart pools.
		Spent *bool      `json:"spent,omitempty"`
		Back  *time.Time `json:"back,omitempty"`
	}
	pools := map[string]map[string]memberHealth{}
	for name, p := range cfg.Providers {
		if !p.IsPool() {
			continue
		}
		ms := map[string]memberHealth{}
		for _, m := range cfg.Leaves(name) {
			k := key(name, m)
			h := memberHealth{OK: s.st.okN[k], Fail: s.st.failN[k]}
			if a := s.st.quota[m]; a.known {
				h.Spent, h.Back = &a.spent, a.back
			}
			if until, ok := s.st.cool[k]; ok && until.After(now) {
				u := until
				h.Cooling, h.CoolingUntil = true, &u
			}
			ms[m] = h
		}
		pools[name] = ms
	}
	s.st.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "at": now, "pools": pools})
}

// Serve listens on addr for local pools and, when service is not empty,
// on service for other machines, until ctx is cancelled. The service is
// refused on an address other machines reach while no token is defined.
func (s *Server) Serve(ctx context.Context, addr, service string) error {
	if service != "" {
		if err := CheckExposure(service, s.config()); err != nil {
			return err
		}
	}
	// Keep the conversation tables on disk, so a restart does not lose the
	// vendor's prompt cache for every session. Loaded before listening, so an
	// early request's entry is not overwritten by the older file.
	s.st.loadSticks(s.affinityPath)
	s.sst.loadSticks(s.svcAffinityPath)
	s.ref.load(s.refusalPath)
	s.meter.load()
	errCh := make(chan error, 2)
	var servers []*http.Server
	for _, l := range []struct {
		addr, what string
		h          http.Handler
	}{{addr, "gateway", s.Handler()}, {service, "service", s.ServiceHandler()}} {
		if l.addr == "" {
			continue
		}
		ln, err := net.Listen("tcp", l.addr)
		if err != nil {
			for _, srv := range servers {
				srv.Close()
			}
			return err
		}
		srv := &http.Server{
			Handler:           l.h,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       2 * time.Minute,
		}
		servers = append(servers, srv)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
		s.logf("%s listening on http://%s", l.what, ln.Addr())
	}
	stopFlush := make(chan struct{})
	go s.flushSticks(ctx, stopFlush)
	go s.refreshQuota(ctx)

	save := func() {
		s.st.saveSticks(s.affinityPath)
		s.sst.saveSticks(s.svcAffinityPath)
		s.ref.save(s.refusalPath)
		s.meter.save()
		close(stopFlush)
	}
	select {
	case <-ctx.Done():
		save()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		for _, srv := range servers {
			err = errors.Join(err, srv.Shutdown(shutCtx))
		}
		return err
	case err := <-errCh:
		save()
		for _, srv := range servers {
			srv.Close()
		}
		return err
	}
}

// flushSticks writes the conversation table periodically when it changed.
func (s *Server) flushSticks(ctx context.Context, stop <-chan struct{}) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.st.saveSticks(s.affinityPath)
			s.sst.saveSticks(s.svcAffinityPath)
			s.ref.save(s.refusalPath)
			s.meter.save()
		case <-ctx.Done():
			return
		case <-stop:
			return
		}
	}
}

func (s *Server) logf(format string, a ...any) {
	if s.Logf != nil {
		s.Logf(format, a...)
		return
	}
	log.Printf(format, a...)
}

// handlePool serves /p/<pool>/<rest>.
func (s *Server) handlePool(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	rest := strings.TrimPrefix(r.URL.Path, "/p/")
	name, tail, ok := strings.Cut(rest, "/")
	if !ok || name == "" {
		http.Error(w, "ak: malformed pool path", http.StatusBadRequest)
		return
	}
	p, found := cfg.Providers[name]
	if !found || !p.IsPool() {
		http.Error(w, "ak: no pool named "+name, http.StatusNotFound)
		return
	}

	// Refuse rather than queue when the gateway is already saturated, so one
	// runaway caller cannot starve the machine.
	s.live.setLimit(cfg.Settings.MaxInflight)
	if !s.live.enter() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "ak: gateway is at its in-flight limit; retry shortly", http.StatusServiceUnavailable)
		return
	}
	defer s.live.leave()

	// Buffer the request body once: failover needs to replay it, and a model
	// rewrite needs to read it.
	body, ok := readBody(w, r)
	if !ok {
		return
	}

	started := time.Now()
	conv := conversationKey(r, body)
	clientProto, count, protoOK := poolRequestProtocol(tail)
	var reqMeta struct {
		Model string `json:"model"`
	}
	if protoOK {
		_ = json.Unmarshal(body, &reqMeta)
	}
	routes := s.st.candidates(cfg, name, p, conv)
	// Per-model/tier routing: if the pool defines [routes] matching the
	// requested model (e.g. haiku -> cheap-fast), try the routed target first
	// and keep the pool's normal candidates as fallback.
	if target, matched := p.MatchRoute(reqMeta.Model); matched {
		if tp, ok := cfg.Providers[target]; ok {
			var routed []route
			if tp.IsPool() {
				routed = s.st.candidates(cfg, target, tp, conv)
			} else {
				routed = []route{{member: target, model: p.MemberModels[target], p: tp}}
			}
			if len(routed) > 0 {
				seen := make(map[string]bool, len(routed))
				merged := make([]route, 0, len(routed)+len(routes))
				for _, rt := range routed {
					seen[rt.member] = true
					merged = append(merged, rt)
				}
				for _, rt := range routes {
					if !seen[rt.member] {
						merged = append(merged, rt)
					}
				}
				routes = merged
			}
		}
	}
	if len(routes) == 0 {
		http.Error(w, "ak: pool "+name+" has no members", http.StatusServiceUnavailable)
		return
	}
	build := func(rt route) (leg, error) {
		mp := rt.p
		if mp.BaseURL == "" && mp.Kind == "" {
			mp = cfg.Providers[rt.member]
		}
		// What the member is asked for: the pool's mapping of it, else the
		// model the member was set up with. Only a member that names neither
		// gets the request's own model, so choosing a model for a pool or a
		// member is what decides it.
		model := rt.model
		if model == "" {
			model = mp.Model
		}
		if protoOK && mp.Account != "" {
			effModel := model
			if effModel == "" {
				effModel = reqMeta.Model
			}
			if lg, _, err := s.accountLeg(cfg, clientProto, count, r, body, rt.member, mp.Account, effModel); err == nil {
				return lg, nil
			} else if _, isRefused := err.(*refusedError); isRefused {
				return leg{}, err
			}
		}
		upProto := protocolOf(mp)
		if protoOK && upProto != clientProto {
			if count && upProto != translate.Anthropic {
				return leg{}, fmt.Errorf("member %s has no Anthropic endpoint to count tokens", rt.member)
			}
			effModel := model
			if effModel == "" {
				effModel = reqMeta.Model
			}
			translated, err := translate.Request(clientProto, upProto, body, effModel)
			if err != nil {
				return leg{}, fmt.Errorf("cannot translate %s to %s: %w", clientProto, upProto, err)
			}
			return leg{
				member:   rt.member,
				p:        mp,
				target:   endpoint(mp, upProto, count),
				body:     translated,
				model:    effModel,
				protocol: string(upProto),
				reply:    func(w http.ResponseWriter) replyWriter { return newTranslated(w, upProto, clientProto, effModel) },
				header: func(h http.Header) {
					h.Del("Cookie")
					if upProto == translate.Anthropic && h.Get("Anthropic-Version") == "" {
						h.Set("Anthropic-Version", "2023-06-01")
					}
				},
			}, nil
		}
		target := strings.TrimRight(mp.BaseURL, "/") + "/" + tail
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		out := body
		if model != "" {
			out = rewriteModel(body, model)
		}
		return leg{member: rt.member, p: mp, target: target, body: out,
			model: model, protocol: string(upProto)}, nil
	}
	t := newTap(w)
	member := s.relay(t, r, s.st, name, routes, conv, build, func(status int, retryAfter time.Duration, msg string) {
		if retryAfter > 0 {
			t.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		}
		http.Error(t, "ak: pool "+name+msg, status)
	})
	if count {
		return
	}
	first := t.first
	if first.IsZero() {
		first = time.Now()
	}
	s.lat.add(name, first.Sub(started), time.Since(started))
	u := t.done()
	if member != "" && conv != "" {
		cache := u.CacheRead + u.CacheWrite
		if u.CacheWrite == 0 {
			cache += u.Input
		}
		if cache > 0 {
			s.st.noteCache(name, member, conv, cache)
		}
	}
}

// poolRequestProtocol identifies the wire protocol of a local pool request
// path so handlePool can translate across protocols and consult refusal memory
// the same way ak serve does. Non-model paths return ok=false and pass through.
func poolRequestProtocol(tail string) (translate.Protocol, bool, bool) {
	clean := strings.TrimPrefix(strings.TrimLeft(tail, "/"), "v1/")
	switch clean {
	case "messages":
		return translate.Anthropic, false, true
	case "messages/count_tokens":
		return translate.Anthropic, true, true
	case "responses":
		return translate.Responses, false, true
	case "chat/completions":
		return translate.Chat, false, true
	default:
		return "", false, false
	}
}

// leg is one way to answer a request: the concrete provider whose key it
// carries and whose lane it waits in, where it goes and what it sends.
type leg struct {
	member string
	p      config.Provider
	target string
	body   []byte
	// model is what the member is asked for and protocol what it speaks, so a
	// refusal can be remembered against them.
	model    string
	protocol string
	// reply, when set, stands between the upstream's reply and the client,
	// as a translation does; finish is called once the reply is written.
	reply func(http.ResponseWriter) replyWriter
	// header, when set, adjusts what goes upstream once the key is in.
	header func(http.Header)
}

// replyWriter is a ResponseWriter that may hold back what it was given
// until finish.
type replyWriter interface {
	http.ResponseWriter
	http.Flusher
	finish()
}

// relay sends a request down routes in order until one answers, keeping
// health, use and affinity in st under name, the pool or route asked for.
// build makes each route's leg; a route it cannot build is passed over.
// When none answers, fail is told the status and the reason, which starts
// with ": " or " ". It returns the member that answered, or "".
func (s *Server) relay(w http.ResponseWriter, r *http.Request, st *state, name string, routes []route,
	conv string, build func(route) (leg, error), fail func(status int, retryAfter time.Duration, msg string)) string {
	var lastErr string
	var lastBuildErr error
	var tried []string
	// lastStatus and lastRetryAfter are the last answer a member gave, so a
	// rate limit reaches the agent as a rate limit with its Retry-After,
	// not as a gateway error it cannot back off from.
	lastStatus, lastRetryAfter := 0, time.Duration(0)
	unbuilt := 0
	for i, rt := range routes {
		lg, err := build(rt)
		if err != nil {
			unbuilt++
			lastBuildErr = err
			lastErr = err.Error()
			tried = append(tried, rt.member+": "+lastErr)
			s.logf("%s: member %s cannot serve the request (%s); trying next", name, rt.member, lastErr)
			continue
		}
		m := lg.member
		// A member with a concurrency bound queues its turn; waiting is not
		// failing and never moves the request to another member.
		limit := lg.p.MaxConcurrency
		if limit <= 0 {
			limit = s.config().Settings.MaxConcurrency
		}
		release, ok := s.lanes.acquire(r.Context(), m, limit)
		if !ok {
			return "" // the client went away while waiting
		}
		var res forwardOutcome
		for attempt := 0; ; attempt++ {
			out, rw := w, replyWriter(nil)
			if lg.reply != nil {
				rw = lg.reply(w)
				out = rw
			}
			res = s.forward(out, r, lg)
			if res.handled {
				if rw != nil {
					rw.finish()
				}
				release()
				switch {
				case res.ok:
					st.succeeded(name, m, conv)
					return m
				case res.err != nil && !clientGone(r, res.err):
					// A reply that broke after it began: it cannot be retried, but
					// the member that cut it is set aside for the next request.
					st.failed(name, m, 0)
				}
				return m
			}
			if clientGone(r, res.err) {
				// The agent hung up or was interrupted: not the member's fault,
				// and nobody is left to answer.
				release()
				return ""
			}
			if res.refusal != "" {
				// Not a fault: the member serves other models well, and asking
				// it again for this one would get the same answer. Now that the
				// refusal is on record, building the leg again finds the
				// protocol the account does serve it on.
				s.ref.note(lg.p.Account, lg.model, lg.protocol, res.refusal, res.status, "")
				lastErr = res.err.Error()
				if len(tried) < 8 {
					tried = append(tried, m+": "+lastErr)
				}
				if again, err := build(rt); err == nil && (again.protocol != lg.protocol || again.model != lg.model) {
					lg = again
					continue
				} else if err != nil {
					lastBuildErr = err
					lastErr = err.Error()
					if len(tried) < 8 {
						tried = append(tried, m+": "+lastErr)
					}
				}
				s.logf("%s: member %s refuses %s on %s (%s); trying next", name, m, lg.model, lg.protocol, res.refusal)
				break
			}
			if !res.retryable {
				break
			}
			// A busy vendor often answers the same member a moment later; try
			// it again before giving up on it.
			if attempt < sameMemberRetries && retrySame(res) {
				wait := retryBackoff(attempt, res.retryAfter)
				if wait <= maxRetryWait {
					s.logf("%s: member %s failed (%s); retrying in %s", name, m, res.err, wait)
					select {
					case <-time.After(wait):
						continue
					case <-r.Context().Done():
						release()
						return ""
					}
				}
			}
			break
		}
		release()
		if res.err == nil {
			res.err = errors.New("no response")
		}
		if !res.retryable {
			// Nothing was written and no other member can help (a request
			// that already took the member past its wait): tell the caller
			// instead of an empty 200.
			fail(http.StatusGatewayTimeout, res.retryAfter, ": "+res.err.Error())
			return ""
		}
		lastErr = res.err.Error()
		if res.status >= 400 {
			lastStatus, lastRetryAfter = res.status, res.retryAfter
		}
		if len(tried) < 8 {
			tried = append(tried, m+": "+lastErr)
		}
		st.failed(name, m, res.retryAfter)
		s.logf("%s: member %s failed (%s); trying next", name, m, lastErr)
		if i == len(routes)-1 {
			break
		}
	}
	// Every member failed before any bytes were written. When none could even
	// be asked, the request itself is what no member can take.
	status := http.StatusBadGateway
	// A model the account already refused is not a malformed request: the
	// answer says what it said, which an agent can act on.
	var re *refusedError
	switch {
	case errors.As(lastBuildErr, &re):
		status = http.StatusForbidden
		if strings.Contains(re.what, RefusalMissing) {
			status = http.StatusNotFound
		}
	case unbuilt == len(routes):
		status = http.StatusBadRequest
	case passThrough(lastStatus):
		status = lastStatus
	}
	fail(status, lastRetryAfter, " exhausted its members: "+lastErr+"\n  "+strings.Join(tried, "\n  "))
	return ""
}

// readCloser closes the body underneath a decompressor with it.
type readCloser struct {
	io.Reader
	io.Closer
}

// passThrough reports whether a member's own status is the one to answer
// with when every member failed: a rate limit or a spent plan says when to
// come back, which a 502 does not.
func passThrough(status int) bool {
	switch status {
	case http.StatusPaymentRequired, http.StatusTooManyRequests,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// readBody reads and bounds the request body. It writes the error itself and
// answers false when the body cannot be used.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > maxBodyBytes {
		http.Error(w, "ak: request body exceeds the gateway limit", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	ctl := http.NewResponseController(w)
	_ = ctl.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	defer ctl.SetReadDeadline(time.Time{})
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "ak: request body exceeds the gateway limit", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		http.Error(w, "ak: reading request body: "+err.Error(), http.StatusBadRequest)
		return nil, false
	}
	r.Body.Close()
	return body, true
}

// forwardOutcome is what one attempt at one member produced.
type forwardOutcome struct {
	status     int
	retryAfter time.Duration
	// retryable means nothing was written to the client, so another member
	// (or the same one again) may answer.
	retryable bool
	// handled means a response was written to the client; stop.
	handled bool
	// ok means that response was the upstream's success.
	ok bool
	// refusal is why the member will not serve this model at all, when that is
	// what it said: remembered, so the next request is answered at once.
	refusal string
	err     error
}

// forward sends one leg of a request.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, lg leg) forwardOutcome {
	member, mp, target, out := lg.member, lg.p, lg.target, lg.body

	// Each member has its own key: one that cannot be resolved sets that
	// member aside, and the next may still answer.
	key, err := s.res.Resolve(mp)
	if err != nil {
		return forwardOutcome{retryable: true, err: fmt.Errorf("key for member %s: %w", member, err)}
	}

	// The wait for headers is per request: a stream gets a short one, a plain
	// request a long one. Cancelling ctx also ends the body, so it is held
	// until forward returns.
	stream := isStreamRequest(out)
	wait := plainHeaderWait
	if stream {
		wait = streamHeaderWait
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	headerTimer := time.AfterFunc(wait, func() { cancel(errHeaderWait) })

	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(out))
	if err != nil {
		headerTimer.Stop()
		return forwardOutcome{retryable: true, err: err}
	}
	copyHeaders(req.Header, r.Header)
	// Let the transport negotiate compression itself, so it decompresses the
	// reply: a gzipped event stream or error body could not be inspected.
	// A stream is the exception: compressing it buys nothing at the size of
	// an event, and the decompressor is another buffer between the token and
	// the agent.
	req.Header.Del("Accept-Encoding")
	if stream {
		req.Header.Set("Accept-Encoding", "identity")
	}
	setAuth(req.Header, mp, key)
	if lg.header != nil {
		lg.header(req.Header)
	}

	resp, err := s.client.Do(req)
	headerTimer.Stop()
	if err != nil {
		if r.Context().Err() != nil {
			return forwardOutcome{err: r.Context().Err()} // the client went away
		}
		if context.Cause(ctx) == errHeaderWait {
			err = fmt.Errorf("upstream %s: %w after %s", mp.BaseURL, errHeaderWait, wait)
			// A plain request may still be running, and billed, upstream:
			// replaying it elsewhere would pay for it twice.
			return forwardOutcome{retryable: stream, err: err}
		}
		return forwardOutcome{retryable: true, err: err}
	}
	defer resp.Body.Close()

	// A stream asked for identity, so an upstream that gzips anyway was not
	// read by the transport: decompress it here, so the head of a stream can
	// still be inspected before it is committed.
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip") {
		if zr, err := gzip.NewReader(resp.Body); err == nil {
			resp.Body = readCloser{zr, resp.Body}
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1
		}
	}

	code := resp.StatusCode
	// A member that says this model is not for this account is not failing:
	// the same answer comes to every request, so it is remembered against the
	// model rather than counted as a fault of the member.
	if code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if reason := classifyRefusal(code, buf); reason != "" {
			return forwardOutcome{status: code, retryable: true, refusal: reason,
				err: fmt.Errorf("upstream %s returned %d: %s", mp.BaseURL, code, snippet(buf))}
		}
		return forwardOutcome{status: code, retryable: true,
			err: fmt.Errorf("upstream %s returned %d", mp.BaseURL, code)}
	}
	if isRetryableStatus(code) {
		drain(resp.Body)
		return forwardOutcome{status: code, retryAfter: retryAfterOf(resp.Header), retryable: true,
			err: fmt.Errorf("upstream %s returned %d", mp.BaseURL, code)}
	}
	// A 400/422 may mean "this member cannot serve the request" rather than
	// "the request is wrong"; the body says which.
	if code == http.StatusBadRequest || code == http.StatusUnprocessableEntity {
		buf, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if retryableBody(buf) {
			out := forwardOutcome{status: code, retryable: true,
				err: fmt.Errorf("upstream %s returned %d: %s", mp.BaseURL, code, snippet(buf))}
			if reason := classifyRefusal(code, buf); reason != "" {
				out.refusal = reason
			}
			return out
		}
		copyHeaders(w.Header(), resp.Header)
		w.Header().Del("Content-Length")
		w.WriteHeader(code)
		w.Write(buf)
		return forwardOutcome{status: code, handled: true}
	}

	if isEventStream(resp.Header) {
		return streamSSE(w, resp)
	}

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(code)
	err = copyIdle(w, resp.Body)
	return forwardOutcome{status: code, handled: true, ok: err == nil, err: err}
}

// retryableBody classifies a 400/422 body: a request the next member may serve
// better (an unserved model, a quota, a shape this vendor cannot read, a
// channel it refuses) is retryable; one every member would refuse — a
// conversation too long, a missing field — is not.
func retryableBody(body []byte) bool {
	if overflowWords.Match(body) {
		return false
	}
	return quotaWords.Match(body) || unservedWords.Match(body) ||
		refusedWords.Match(body) || shapeWords.Match(body)
}

var (
	quotaWords    = regexp.MustCompile(`(?i)insufficient|quota|out of credit|no credit|balance|billing|payment required|exceeded your current`)
	unservedWords = regexp.MustCompile(`(?i)not accessible|does not exist|doesn't exist|not found|no such model|unsupported model|model_not_found|not available|not supported`)
	refusedWords  = regexp.MustCompile(`(?i)unapproved channel|illegal api invocation`)
	shapeWords    = regexp.MustCompile(`(?i)failed to deserialize|unknown (item |content |input )?(type|variant|field|parameter)|unknown_parameter|unrecognized (request argument|field|parameter)|additional properties are not allowed`)
	overflowWords = regexp.MustCompile(`(?i)context length|maximum context|too long|prompt is too long|context window|max_tokens`)
)

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// sameHost follows a redirect only while it stays on the host the request was
// given to: Go drops Authorization and Cookie across hosts but not x-api-key,
// and the key we put there is the vendor's, so a redirect must not carry it.
func sameHost(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return fmt.Errorf("ak: refusing a redirect from %s to %s", via[0].URL.Host, req.URL.Host)
	}
	if len(via) >= 10 {
		return fmt.Errorf("ak: refusing to follow more than 10 redirects")
	}
	return nil
}

// setAuth writes the member's key the way its engine expects and drops any
// incoming auth, so the pool placeholder never reaches an upstream.
func setAuth(h http.Header, mp config.Provider, key string) {
	h.Del("Authorization")
	h.Del("X-Api-Key")
	if key == "" {
		return
	}
	if usesAPIKeyHeader(mp) {
		h.Set("X-Api-Key", key)
		return
	}
	h.Set("Authorization", "Bearer "+key)
}

// usesAPIKeyHeader reports whether a member's engine sends its key as
// x-api-key: claude with key_field api_key, and pi on the Anthropic API unless
// it is told to send a bearer token.
func usesAPIKeyHeader(mp config.Provider) bool {
	switch mp.Kind {
	case config.KindClaude:
		return mp.KeyField == "api_key"
	case config.KindPi:
		return (mp.PiAPI == "" || mp.PiAPI == "anthropic-messages") && !mp.PiAuthHeader
	}
	return false
}

// isStreamRequest reports whether a request body asks for a streamed reply.
func isStreamRequest(body []byte) bool {
	vs, ve, ok := findTopLevelValue(body, "stream")
	return ok && string(bytes.TrimSpace(body[vs:ve])) == "true"
}

// clientGone reports whether a failure was the client's: it hung up, or a
// write to it failed.
func clientGone(r *http.Request, err error) bool {
	return r.Context().Err() != nil || errors.Is(err, errClientWrite)
}

// copyHeaders copies src into dst, skipping hop-by-hop headers that must not be
// forwarded.
func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopByHop(k) {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func hopByHop(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

// isRetryableStatus reports whether a response status means "try the next
// member": an auth or routing failure of this one, rate limits, payment,
// server errors and Anthropic's overload.
func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusPaymentRequired,
		http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable,
		http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

// retrySame reports whether a retryable failure may clear on the same member a
// moment later (a busy vendor), as opposed to being that member's own state.
func retrySame(o forwardOutcome) bool {
	switch o.status {
	case 0, http.StatusRequestTimeout, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable,
		http.StatusGatewayTimeout, 529:
		return true
	case http.StatusTooManyRequests:
		return o.retryAfter > 0 && o.retryAfter <= maxRetryWait
	}
	return false
}

// retryBackoff is how long to wait before retrying the same member.
func retryBackoff(attempt int, after time.Duration) time.Duration {
	if after > 0 {
		return after
	}
	return retryPause << attempt
}

// retryAfterOf reads a vendor's Retry-After, seconds or HTTP date.
func retryAfterOf(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// drain reads and discards a small amount of a failed response so the
// connection can be reused.
func drain(r io.Reader) { io.CopyN(io.Discard, r, 1<<16) }

// sessionHeaders are where the engines name the conversation a request is part
// of: OpenCode, Pi, Codex and Claude Code.
var sessionHeaders = []string{
	"x-opencode-session", "x-session-affinity", "x-session-id",
	"session_id", "session-id", "x-claude-code-session-id",
}

// conversationKey names the conversation a request belongs to, for affinity.
// It is the engine's session header, else the request body's prompt_cache_key
// (Codex's thread id), else empty (no affinity).
func conversationKey(r *http.Request, body []byte) string {
	for _, h := range sessionHeaders {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			if len(v) > 128 {
				v = v[:128]
			}
			return "h:" + v
		}
	}
	if vs, ve, ok := findTopLevelValue(body, "prompt_cache_key"); ok && vs < len(body) && body[vs] == '"' {
		var s string
		if json.Unmarshal(body[vs:ve], &s) == nil && s != "" {
			if len(s) > 128 {
				s = s[:128]
			}
			return "k:" + s
		}
	}
	return ""
}
