package admin

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

type nowData struct {
	Time      time.Time          `json:"time"`
	Teams     []string           `json:"teams"`
	Upstreams []gateway.Upstream `json:"upstreams"`
	Live      []history.Request  `json:"live"`
	Budgets   []budget.Status    `json:"budgets"`
	Problem   string             `json:"problem,omitzero"`
}

func (a *Admin) now(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	d := nowData{
		Time: now, Teams: slices.Sorted(maps.Keys(a.gateway.Config().Teams)), Upstreams: a.gateway.Upstreams(),
		Live: a.gateway.Live(), Budgets: a.ledger.Status(now),
	}
	if len(d.Live) > 200 {
		d.Live = d.Live[:200]
	}
	for i := range d.Live {
		d.Live[i].Content = nil
	}
	if err := a.history.Err(); err != nil {
		d.Problem = "The journal cannot be written, so new requests are refused: " + err.Error()
	}
	reply(w, http.StatusOK, d)
}

// requests lists finished requests, the newest first.
func (a *Admin) requests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("n"))
	if err != nil || n < 1 || n > 200 {
		n = 50
	}
	team, show := q.Get("team"), q.Get("show")
	list := a.history.Recent(n, func(it *history.Item) bool {
		if team != "" && it.Team != team {
			return false
		}
		switch show {
		case "problems":
			return it.Outcome != history.OK || rescued(it)
		case "failed":
			return it.Outcome == history.Failed || it.Outcome == history.Refused || it.Outcome == history.Interrupted
		}
		return true
	})
	for i, item := range list {
		short := *item
		short.Content = nil
		list[i] = &short
	}
	if list == nil {
		list = []*history.Request{}
	}
	reply(w, http.StatusOK, map[string]any{"requests": list})
}

func (a *Admin) request(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if rec, ok := a.history.Get(id); ok {
		reply(w, http.StatusOK, rec)
		return
	}
	for _, rec := range a.gateway.Live() {
		if rec.ID == id {
			reply(w, http.StatusOK, rec)
			return
		}
	}
	reply(w, http.StatusNotFound, problem{"there is no request with this id, or it was deleted because of its age"})
}

// rescued means that the client got an answer although something failed.
func rescued(it *history.Item) bool {
	if it.Outcome != history.OK {
		return false
	}
	return slices.ContainsFunc(it.Attempts, func(s history.Short) bool {
		return s.Outcome == history.Failed || s.Outcome == history.Skipped || s.Outcome == history.Superseded || s.Outcome == history.Refused
	})
}

type overviewData struct {
	From    time.Time          `json:"from"`
	Step    int64              `json:"step"` // seconds per bucket
	Buckets []bucket           `json:"buckets"`
	Total   sums               `json:"total"`
	By      map[string][]group `json:"by"` // "team", "key", "model"
	Reasons []reason           `json:"reasons"`
}

type sums struct {
	Requests int          `json:"requests"`
	OK       int          `json:"ok"`
	Failed   int          `json:"failed"`
	Refused  int          `json:"refused"`
	Canceled int          `json:"canceled"`
	Rescued  int          `json:"rescued"`
	Cached   int          `json:"cached"`
	Input    int64        `json:"input"`
	Output   int64        `json:"output"`
	Cost     money.Amount `json:"cost"`
	Unsure   money.Amount `json:"unsure,omitzero"` // the part of the cost that no provider confirmed
}

type bucket struct {
	sums
	First50 int64 `json:"first50"` // microseconds until the first piece
	First95 int64 `json:"first95"`
	Total50 int64 `json:"total50"`
	Total95 int64 `json:"total95"`

	first, total []int64
}

type group struct {
	Name string `json:"name"`
	sums
	Costs []money.Amount `json:"costs"` // per bucket
}

// reason counts why attempts at an upstream did not work.
type reason struct {
	Upstream string `json:"upstream"`
	Outcome  string `json:"outcome"`
	Count    int    `json:"count"`
}

// steps are the ranges that the dashboard offers, with 30 to 60 buckets each.
var steps = map[string]struct{ span, step time.Duration }{
	"5m":  {5 * time.Minute, 5 * time.Second},
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 30 * time.Minute},
	"30d": {30 * 24 * time.Hour, 24 * time.Hour},
}

func (s *sums) add(it *history.Item, cost money.Amount) {
	s.Requests++
	switch it.Outcome {
	case history.OK:
		s.OK++
	case history.Refused:
		s.Refused++
	case history.Canceled:
		s.Canceled++
	default:
		s.Failed++
	}
	if rescued(it) {
		s.Rescued++
	}
	if it.Cache {
		s.Cached++
	}
	s.Input += it.Input
	s.Output += it.Output
	s.Cost += cost
	s.Unsure += it.Unsure
}

func (a *Admin) overview(w http.ResponseWriter, r *http.Request) {
	span, ok := steps[r.URL.Query().Get("range")]
	if !ok {
		span = steps["1h"]
	}
	reply(w, http.StatusOK, summarize(a.history.Since(time.Now().Add(-span.span)), time.Now(), span.span, span.step))
}

func summarize(items []*history.Item, now time.Time, span, step time.Duration) overviewData {
	n := int(span / step)
	from := now.Add(-span).Truncate(step).Add(step)
	d := overviewData{From: from, Step: int64(step / time.Second), Buckets: make([]bucket, n), By: map[string][]group{}, Reasons: []reason{}}
	groups := map[string]map[string]*group{"team": {}, "key": {}, "model": {}}
	reasons := map[reason]int{}
	for _, it := range items {
		i := int(it.Time.Sub(from) / step)
		if it.Time.Before(from) || i >= n {
			continue
		}
		b := &d.Buckets[i]
		b.add(it, it.Cost)
		d.Total.add(it, it.Cost)
		if it.Outcome == history.OK && !it.Cache {
			b.first = append(b.first, it.First)
			b.total = append(b.total, it.Total)
		}
		in := func(dim, name string, cost money.Amount) {
			g := groups[dim][name]
			if g == nil {
				g = &group{Name: name, Costs: make([]money.Amount, n)}
				groups[dim][name] = g
			}
			g.add(it, cost)
			g.Costs[i] += cost
		}
		in("team", it.Team, it.Cost)
		in("key", it.Key, it.Cost)
		// An attempt that lost has its cost at another model than the winner.
		models := map[string]money.Amount{}
		for _, at := range it.Attempts {
			models[at.Model] += at.Cost
			if at.Outcome != history.OK {
				reasons[reason{Upstream: at.Upstream, Outcome: string(at.Outcome)}]++
			}
		}
		for name, cost := range models {
			in("model", name, cost)
		}
	}
	for i := range d.Buckets {
		b := &d.Buckets[i]
		b.First50, b.First95 = percentiles(b.first)
		b.Total50, b.Total95 = percentiles(b.total)
	}
	for dim, m := range groups {
		list := []group{}
		for _, g := range m {
			list = append(list, *g)
		}
		slices.SortFunc(list, func(a, b group) int { return cmp.Or(cmp.Compare(b.Cost, a.Cost), cmp.Compare(a.Name, b.Name)) })
		d.By[dim] = list
	}
	for r, n := range reasons {
		r.Count = n
		d.Reasons = append(d.Reasons, r)
	}
	slices.SortFunc(d.Reasons, func(a, b reason) int {
		return cmp.Or(cmp.Compare(a.Upstream, b.Upstream), cmp.Compare(b.Count, a.Count))
	})
	return d
}

// percentiles returns the median and the 95th percentile by nearest rank.
func percentiles(v []int64) (p50, p95 int64) {
	if len(v) == 0 {
		return 0, 0
	}
	slices.Sort(v)
	at := func(p int) int64 { return v[(len(v)*p+99)/100-1] }
	return at(50), at(95)
}
