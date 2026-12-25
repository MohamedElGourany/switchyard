package gateway

import (
	"slices"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/limit"
	"github.com/MohamedElGourany/switchyard/internal/metrics"
)

type counters struct {
	requests  *metrics.Counter
	attempts  *metrics.Counter
	rejected  *metrics.Counter
	tokens    *metrics.Counter
	cost      *metrics.Counter
	cached    *metrics.Counter
	overshoot *metrics.Counter
	first     *metrics.Histogram
	total     *metrics.Histogram
}

var seconds = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

func (g *Gateway) metrics() {
	s := &g.Metrics
	g.m = counters{
		requests:  s.Counter("switchyard_requests_total", "Finished requests.", "team", "route", "outcome"),
		attempts:  s.Counter("switchyard_attempts_total", "Calls to upstreams, and the reasons why there was none.", "upstream", "model", "kind", "outcome"),
		rejected:  s.Counter("switchyard_rejected_total", "Requests without a valid key, body or model.", "reason"),
		tokens:    s.Counter("switchyard_tokens_total", "Tokens by kind.", "team", "model", "kind"),
		cost:      s.Counter("switchyard_cost_dollars_total", "Money booked. The journal has the exact numbers.", "team", "model"),
		cached:    s.Counter("switchyard_cache_answers_total", "Answers that came from the cache or from the same request of somebody else.", "team", "how"),
		overshoot: s.Counter("switchyard_reservation_exceeded_total", "Answers that cost more than was reserved for them. Should stay at 0.", "model"),
		first:     s.Histogram("switchyard_first_byte_seconds", "Time until the client got the first piece of an answer.", seconds, "route"),
		total:     s.Histogram("switchyard_request_seconds", "Time until the answer was complete.", seconds, "route"),
	}
	s.Gauge("switchyard_running_requests", "Requests under way.", nil, func(set func(float64, ...string)) {
		g.mu.Lock()
		defer g.mu.Unlock()
		set(float64(len(g.live)))
	})
	s.Gauge("switchyard_upstream_places", "Places at an upstream, by state.", []string{"upstream", "state"}, func(set func(float64, ...string)) {
		for name, u := range g.state.Load().upstreams {
			used, places, waiting := u.gate.Load()
			set(float64(used), name, "used")
			set(float64(places), name, "total")
			set(float64(waiting), name, "waiting")
		}
	})
	s.Gauge("switchyard_breaker_open", "1 if the upstream is left alone, 0.5 while it is probed.", []string{"upstream"}, func(set func(float64, ...string)) {
		for name, u := range g.state.Load().upstreams {
			state, _, _ := u.breaker.Look(time.Now())
			set(map[limit.State]float64{limit.Open: 1, limit.HalfOpen: 0.5}[state], name)
		}
	})
	s.Gauge("switchyard_budget_dollars", "Budgets in their current window.", []string{"budget", "what"}, func(set func(float64, ...string)) {
		for _, b := range g.ledger.Status(time.Now()) {
			set(b.Spent.Dollars(), b.Name, "spent")
			set(b.Reserved.Dollars(), b.Name, "reserved")
			if b.Hard != nil {
				set(b.Hard.Dollars(), b.Name, "hard")
			}
			if b.Soft != nil {
				set(b.Soft.Dollars(), b.Name, "soft")
			}
		}
	})
	s.Gauge("switchyard_journal_ok", "0 if the journal cannot be written.", nil, func(set func(float64, ...string)) {
		if g.history.Err() == nil {
			set(1)
		} else {
			set(0)
		}
	})
}

func (g *Gateway) count(r *history.Request) {
	g.m.requests.Add(1, r.Team, r.Route, string(r.Outcome))
	for _, a := range r.Attempts {
		g.m.attempts.Add(1, a.Upstream, a.Model, a.Kind, string(a.Outcome))
		if a.Cost > 0 {
			g.m.cost.Add(a.Cost.Dollars(), r.Team, a.Model)
		}
		u := a.Usage
		for kind, n := range map[string]int64{"input": u.Input, "cache_read": u.CacheRead, "cache_write": u.WriteShort + u.WriteLong, "output": u.Output} {
			if n > 0 {
				g.m.tokens.Add(float64(n), r.Team, a.Model, kind)
			}
		}
	}
	if r.Cache != "" {
		g.m.cached.Add(1, r.Team, r.Cache)
	}
	if r.Outcome == history.OK {
		g.m.first.Observe(float64(r.First)/1e6, r.Route)
		g.m.total.Observe(float64(r.Total)/1e6, r.Route)
	}
}

// Live returns the requests that are running now, the newest first.
func (g *Gateway) Live() []history.Request {
	g.mu.Lock()
	calls := make([]*call, 0, len(g.live))
	for _, c := range g.live {
		calls = append(calls, c)
	}
	g.mu.Unlock()
	out := make([]history.Request, 0, len(calls))
	for _, c := range calls {
		r := c.snapshot()
		if r.Outcome == history.Running {
			r.Total = time.Since(c.begin).Microseconds()
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b history.Request) int { return b.Time.Compare(a.Time) })
	return out
}

// Upstream is the state of an upstream for the dashboard.
type Upstream struct {
	Name     string      `json:"name"`
	Format   string      `json:"format"`
	State    limit.State `json:"state"`
	RetryIn  int64       `json:"retry_in_ms,omitzero"`
	Opened   int         `json:"opened"`
	Used     int         `json:"used"`
	Places   int         `json:"places"`
	Waiting  int         `json:"waiting"`
	Models   []string    `json:"models"`
	CoolFor  int64       `json:"cool_ms,omitzero"`
	CoolName string      `json:"cool_model,omitzero"`
}

func (g *Gateway) Upstreams() []Upstream {
	now := time.Now()
	st := g.state.Load()
	out := make([]Upstream, 0, len(st.upstreams))
	for name, u := range st.upstreams {
		v := Upstream{Name: name, Format: string(u.conf.Format), Models: []string{}}
		var retry time.Duration
		v.State, retry, v.Opened = u.breaker.Look(now)
		v.RetryIn = retry.Milliseconds()
		v.Used, v.Places, v.Waiting = u.gate.Load()
		for _, m := range st.conf.Models {
			if m.Upstream != name {
				continue
			}
			v.Models = append(v.Models, m.Name)
			if d := g.coolFor(m.Name, now).Milliseconds(); d > v.CoolFor {
				v.CoolFor, v.CoolName = d, m.Name
			}
		}
		slices.Sort(v.Models)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b Upstream) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
	return out
}
