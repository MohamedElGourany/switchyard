// Package gateway answers requests with the help of the upstreams.
//
// One request becomes a call, and a call makes one or more attempts. At most one
// attempt is ever committed, and only a committed attempt can write to the
// client. That is why an answer is never a mixture of two.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/cache"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/limit"
	"github.com/MohamedElGourany/switchyard/internal/metrics"
)

// Gateway is an http.Handler for the endpoints of both APIs.
type Gateway struct {
	state   atomic.Pointer[state]
	limiter *limit.Limiter
	ledger  *budget.Ledger
	history *history.History
	cache   *cache.Cache
	log     *slog.Logger
	client  *http.Client
	mux     *http.ServeMux
	Metrics metrics.Set
	m       counters

	reload  sync.Mutex
	pending sync.WaitGroup // requests, and what is left to do after their answer

	mu      sync.Mutex
	live    map[string]*call
	cooling map[string]time.Time // models that asked to be left alone
}

// state is one version of the configuration. A request uses the same version
// from its beginning to its end.
type state struct {
	conf      *config.Config
	upstreams map[string]*upstream
}

// upstream has what outlives a change of the configuration.
type upstream struct {
	conf    *config.Upstream
	gate    *limit.Gate
	breaker *limit.Breaker
}

// New returns a gateway. The ledger knows already what has been spent.
func New(conf *config.Config, ledger *budget.Ledger, hist *history.History, log *slog.Logger) *Gateway {
	g := &Gateway{
		limiter: limit.NewLimiter(), ledger: ledger, history: hist, cache: cache.New(), log: log,
		live: map[string]*call{}, cooling: map[string]time.Time{},
	}
	g.client = &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			MaxIdleConns:          1000,
			MaxIdleConnsPerHost:   256,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true, // A compressed stream arrives in lumps.
			ResponseHeaderTimeout: 0,    // The attempt has its own clock.
		},
		// A redirect would carry the key to an address that nobody configured.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	g.metrics()
	g.Configure(conf)
	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /v1/messages", g.messages)
	g.mux.HandleFunc("POST /v1/chat/completions", g.completions)
	g.mux.HandleFunc("POST /v1/messages/count_tokens", g.countTokens)
	g.mux.HandleFunc("GET /v1/models", g.models)
	g.mux.HandleFunc("/v1/", g.unknown)
	return g
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

// Config returns the version in use.
func (g *Gateway) Config() *config.Config { return g.state.Load().conf }

// Configure switches to another configuration. Requests that are running keep
// the old one. Breakers, queues, rate limits and budgets carry on.
func (g *Gateway) Configure(conf *config.Config) {
	g.reload.Lock()
	defer g.reload.Unlock()
	next := &state{conf: conf, upstreams: map[string]*upstream{}}
	old := g.state.Load()
	for name, u := range conf.Upstreams {
		b := limit.BreakerConfig{Window: u.Breaker.Window.D(), MinRequests: u.Breaker.MinRequests, FailPercent: u.Breaker.FailPercent, OpenFor: u.Breaker.OpenFor.D(), MaxOpenFor: u.Breaker.MaxOpenFor.D()}
		if old != nil && old.upstreams[name] != nil && old.upstreams[name].conf.URL == u.URL {
			was := old.upstreams[name]
			was.gate.Resize(u.MaxConcurrent)
			was.breaker.Configure(b)
			next.upstreams[name] = &upstream{u, was.gate, was.breaker}
		} else {
			next.upstreams[name] = &upstream{u, limit.NewGate(u.MaxConcurrent), limit.NewBreaker(b)}
		}
	}
	rates := map[string]limit.Rates{}
	for name, t := range conf.Teams {
		rates["team "+name] = limit.Rates{RPM: t.RPM, TPM: t.TPM, MaxConcurrent: t.MaxConcurrent}
	}
	for name, k := range conf.Keys {
		rates["key "+name] = limit.Rates{RPM: k.RPM, TPM: k.TPM, MaxConcurrent: k.MaxConcurrent}
	}
	g.limiter.Configure(rates)
	g.ledger.Configure(conf.Budgets)
	g.state.Store(next)
}

// Wait blocks until every request is finished and written down.
func (g *Gateway) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		g.pending.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Keys look like sy_<43 characters>_<name>. The name finds the entry, and the
// hash of the whole key proves it.
const secretLength = 43

// NewKey returns a key and what belongs into the configuration.
func NewKey(name string, random []byte) (key, hash string) {
	key = "sy_" + encodeSecret(random) + "_" + name
	return key, fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(key)))
}

func (st *state) authenticate(r *http.Request) (*config.Key, *config.Team) {
	token := r.Header.Get("X-Api-Key")
	if kind, value, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(kind, "bearer") {
		token = strings.TrimSpace(value)
	}
	var name string
	if len(token) > 4+secretLength && strings.HasPrefix(token, "sy_") {
		name = token[4+secretLength:]
	}
	key := st.conf.Keys[name]
	var want [32]byte
	if key != nil {
		want = key.Sum
	}
	// The comparison happens in any case, and takes the same time in all of them.
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 || key == nil || key.Disabled {
		return nil, nil
	}
	return key, st.conf.Teams[key.Team]
}

// Causes for ending an attempt.
var (
	errSuperseded = errors.New("another attempt was faster")
	errStart      = errors.New("no answer in time")
	errIdle       = errors.New("the upstream went silent")
	errDeadline   = errors.New("the deadline of the route has passed")
	errClient     = errors.New("the client went away")
)
