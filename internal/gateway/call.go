package gateway

import (
	"context"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/inspect"
	"github.com/MohamedElGourany/switchyard/internal/limit"
	"github.com/MohamedElGourany/switchyard/internal/redact"
	"github.com/MohamedElGourany/switchyard/internal/sse"

	"github.com/MohamedElGourany/switchyard/internal/openai"
)

// call is one request of a client.
type call struct {
	g      *Gateway
	st     *state
	key    *config.Key
	team   *config.Team
	route  *config.Route
	format chat.Format
	header http.Header
	query  string
	body   []byte
	info   *inspect.Info
	begin  time.Time
	ticket *limit.Ticket

	attempts sync.WaitGroup // those that did not win may end later than the answer

	mu   sync.Mutex
	rec  history.Request
	soft []string

	// The text of the answer, for teams that want it stored. Only the winner writes
	// it for good; until then every attempt has its own.
	texts  map[*attempt]*strings.Builder
	winner *attempt
}

const maxText = 256 << 10

func (c *call) update(f func(*history.Request)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.rec)
}

// snapshot returns a copy that nobody else changes.
func (c *call) snapshot() history.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.rec
	r.Attempts = slices.Clone(r.Attempts)
	return r
}

func (c *call) passedSoft(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range names {
		if !slices.Contains(c.soft, n) {
			c.soft = append(c.soft, n)
		}
	}
}

func (c *call) keepText(a *attempt, e chat.Event) {
	if !c.team.StoreContent {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.texts[a]
	if b == nil {
		b = &strings.Builder{}
		if c.texts == nil {
			c.texts = map[*attempt]*strings.Builder{}
		}
		c.texts[a] = b
	}
	if b.Len() < maxText && e.Kind != chat.EventThinking {
		b.WriteString(e.Text)
	}
}

func openaiUsageOnly(ev sse.Event) bool { return openai.UsageOnly(ev) }

// candidate is a model of the route, as seen by one call.
type candidate struct {
	model *config.Model
	tries int
	out   bool // of the question for this call
	noted bool // the record says why it was passed over
	ready time.Time
}

// maxWait is how long a client is kept waiting for a model that asked for a
// pause. If it takes longer, the client learns when to come back.
const maxWait = 10 * time.Second

// answer finds an attempt that has an answer. It returns the winner, which holds
// its connection open, or the failure that the client should see.
//
// ctx ends when the client goes away. All attempts but the winner are ended.
func (c *call) answer(ctx context.Context) (*attempt, *failure) {
	var candidates []*candidate
	for _, name := range c.route.Try {
		candidates = append(candidates, &candidate{model: c.st.conf.Models[name]})
	}
	deadline := time.NewTimer(c.route.Deadline.D())
	defer deadline.Stop()
	results := make(chan *attempt)
	running := map[*attempt]*candidate{}
	why := errSuperseded
	defer func() {
		// Whoever is still under way is not needed any more.
		for a := range running {
			a.cancel(why)
		}
		if n := len(running); n > 0 {
			go func() {
				for range n {
					if a := <-results; a.fail == nil {
						a.end(history.Superseded, why.Error())
					}
					c.attempts.Done()
				}
			}()
		}
	}()

	var last *failure
	attempts := 0
	launch := func(cd *candidate, kind string) {
		attempts++
		cd.tries++
		a := c.prepare(ctx, cd.model, kind)
		running[a] = cd
		c.attempts.Add(1)
		go func() {
			a.start()
			results <- a
		}()
	}

	var hedge, pause <-chan time.Time
	stopHedge := func() {}
	defer func() { stopHedge() }()
	advance := func() bool { // starts the next attempt or sets a pause, or says that there is no way on
		cd, wait := c.choose(candidates)
		if cd == nil || attempts >= c.route.MaxAttempts {
			return false
		}
		if wait > 0 {
			pause = time.After(wait)
			return true
		}
		for _, other := range candidates {
			if other == cd {
				break
			}
			if other.tries == 0 && !other.out {
				c.skip(other)
			}
		}
		kind := "first"
		if cd.tries > 0 {
			kind = "retry"
		} else if attempts > 0 || cd != candidates[0] {
			kind = "failover"
		}
		launch(cd, kind)
		if h := c.route.HedgeAfter.D(); h > 0 && hedge == nil {
			t := time.NewTimer(h)
			hedge, stopHedge = t.C, func() { t.Stop() }
		}
		return true
	}

	if !advance() {
		return nil, c.nothing(candidates, last)
	}
	for {
		select {
		case a := <-results:
			cd := running[a]
			delete(running, a)
			if a.fail == nil {
				c.mu.Lock()
				c.winner = a
				c.mu.Unlock()
				a.commit()
				return a, nil // The caller ends it and calls attempts.Done.
			}
			c.attempts.Done()
			f := a.fail
			if last == nil || f.outcome != history.Refused || last.outcome == history.Refused {
				last = f
			}
			if !f.next {
				return nil, f // For example a request that no provider would take.
			}
			cd.out = cd.out || !f.again
			cd.ready = time.Now().Add(backoff(cd.tries))
			if len(running) > 0 || pause != nil {
				continue // A hedge is under way, or the next attempt is planned.
			}
			if !advance() {
				return nil, c.nothing(candidates, last)
			}
		case <-pause:
			pause = nil
			if !advance() && len(running) == 0 {
				return nil, c.nothing(candidates, last)
			}
		case <-hedge:
			hedge = nil
			if len(running) != 1 || attempts >= c.route.MaxAttempts {
				continue
			}
			for _, cd := range candidates {
				if cd.tries == 0 && c.wait(cd) == 0 {
					launch(cd, "hedge")
					break
				}
			}
		case <-deadline.C:
			why = errDeadline
			return nil, interrupted("", errDeadline)
		case <-ctx.Done():
			return nil, interrupted("", errClient)
		}
	}
}

// choose picks the next model: the first one that was not tried and is ready,
// or else the one that is ready soonest.
func (c *call) choose(candidates []*candidate) (best *candidate, wait time.Duration) {
	for _, cd := range candidates {
		if cd.out {
			continue
		}
		w := c.wait(cd)
		if cd.tries == 0 && w == 0 {
			return cd, 0
		}
		if best == nil || w < wait {
			best, wait = cd, w
		}
	}
	if wait > maxWait {
		return nil, wait
	}
	return best, wait
}

// wait returns how long a model should be left alone.
func (c *call) wait(cd *candidate) time.Duration {
	now := time.Now()
	w := max(cd.ready.Sub(now), c.g.coolFor(cd.model.Name, now))
	if up := c.st.upstreams[cd.model.Upstream]; !up.breaker.Ready(now) {
		_, retry, _ := up.breaker.Look(now)
		w = max(w, retry, 50*time.Millisecond)
	}
	return max(w, 0)
}

// skip records why a model was passed over.
func (c *call) skip(cd *candidate) {
	if cd.noted {
		return
	}
	cd.noted = true
	why := "asked for a pause"
	if state, _, _ := c.st.upstreams[cd.model.Upstream].breaker.Look(time.Now()); state != limit.Closed {
		why = cd.model.Upstream + " kept failing and is left alone"
	}
	now := time.Since(c.begin).Microseconds()
	c.update(func(r *history.Request) {
		r.Attempts = append(r.Attempts, history.Attempt{
			N: len(r.Attempts) + 1, Kind: "first", Model: cd.model.Name, Upstream: cd.model.Upstream,
			Start: now, End: now, Outcome: history.Skipped, Message: why,
		})
	})
}

// nothing is the failure of a call that has run out of possibilities.
func (c *call) nothing(candidates []*candidate, last *failure) *failure {
	var soonest time.Duration
	var why []string
	for _, cd := range candidates {
		if cd.out {
			continue
		}
		w := c.wait(cd)
		if soonest == 0 || w < soonest {
			soonest = w
		}
		if cd.tries == 0 && w > 0 {
			why = append(why, cd.model.Name)
		}
	}
	if last == nil {
		last = failed(chat.Overloaded, "all models of this route need a pause: %s", strings.Join(why, ", "))
		last.outcome = history.Refused
	}
	if last.fault.RetryAfter == 0 && (last.fault.Kind == chat.Overloaded || last.fault.Kind == chat.RateLimit) {
		last.fault.RetryAfter = max(soonest, time.Second)
	}
	return last
}

func backoff(tries int) time.Duration {
	d := min(250*time.Millisecond<<min(tries-1, 5), 5*time.Second)
	return d/2 + rand.N(d/2)
}

// prepare makes an attempt and its place in the record.
func (c *call) prepare(ctx context.Context, m *config.Model, kind string) *attempt {
	a := &attempt{c: c, model: m, up: c.st.upstreams[m.Upstream]}
	// The attempt must outlive neither the client nor the gateway's patience.
	a.ctx, a.cancel = context.WithCancelCause(ctx)
	c.update(func(r *history.Request) {
		a.index = len(r.Attempts)
		r.Attempts = append(r.Attempts, history.Attempt{
			N: a.index + 1, Kind: kind, Model: m.Name, Upstream: m.Upstream,
			Start: time.Since(c.begin).Microseconds(), Outcome: history.Running,
		})
	})
	return a
}

func (g *Gateway) cool(model string, until time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.cooling[model]) {
		g.cooling[model] = until
	}
}

func (g *Gateway) coolFor(model string, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cooling[model].Sub(now)
}

// finish writes the record. It runs after the client has its answer.
func (c *call) finish(out sent) {
	c.attempts.Wait()
	c.mu.Lock()
	r := &c.rec
	r.Outcome, r.Status, r.Message, r.First, r.Total = out.outcome, out.status, trim(out.message, 2000), out.first, out.total
	var tokens int64
	for i := range r.Attempts {
		a := &r.Attempts[i]
		a.Message = trim(a.Message, 2000)
		r.Cost += a.Cost
		r.Estimated = r.Estimated || a.Estimated
		if a.Cost > 0 || a.Outcome == history.OK {
			tokens += a.Usage.AllInput() - a.Usage.CacheRead + a.Usage.Output
		}
	}
	if c.winner != nil {
		w := r.Attempts[c.winner.index]
		r.Model, r.Usage = w.Model, w.Usage
	}
	if c.team.StoreContent && r.Outcome != history.Refused {
		r.Content = c.content(out)
	}
	rec := *r
	c.mu.Unlock()

	if c.ticket != nil {
		c.ticket.Done(tokens)
	}
	c.g.count(&rec)
	if rec.Outcome == history.Refused && !slices.ContainsFunc(rec.Attempts, func(a history.Attempt) bool { return a.Reserved > 0 }) {
		c.g.history.Mention(&rec)
	} else if err := c.g.history.Finish(&rec); err != nil {
		c.g.log.Error("cannot write the journal", "request", rec.ID, "error", err)
	}
	c.g.mu.Lock()
	delete(c.g.live, rec.ID)
	c.g.mu.Unlock()
}

// content is called with the lock held.
func (c *call) content(out sent) *history.Content {
	more := c.st.conf.Redactors
	req, err := redact.JSON(c.body, more)
	if err != nil {
		req = "[could not be read, so it was not stored]"
	}
	res := ""
	if b := c.texts[c.winner]; b != nil {
		res = redact.Text(b.String(), more)
	} else if len(out.whole) > 0 {
		if res, err = redact.JSON(out.whole, more); err != nil {
			res = "[could not be read, so it was not stored]"
		}
	}
	return &history.Content{Request: trim(req, maxText), Response: trim(res, maxText)}
}
