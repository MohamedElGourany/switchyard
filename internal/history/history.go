// Package history remembers every request: on disk in a journal, and in memory
// for the dashboard.
//
// Each attempt is written down twice: before the call, with what it may cost at
// most, and with the finished request. If the process dies in between, the next
// start finds the first without the second and books the full amount. So a crash
// can make spending look too high, and never too low.
package history

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/journal"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

// Outcome of a request or an attempt.
type Outcome string

const (
	Running     Outcome = "running"
	OK          Outcome = "ok"
	Failed      Outcome = "failed"      // an upstream did not deliver
	Refused     Outcome = "refused"     // a limit, a budget or a request that cannot be sent
	Canceled    Outcome = "canceled"    // the client went away
	Superseded  Outcome = "superseded"  // another attempt was faster
	Skipped     Outcome = "skipped"     // the model was not asked, because it needed a pause
	Interrupted Outcome = "interrupted" // Switchyard itself stopped
)

// Request is everything that is kept about one request. Times are in
// microseconds since it arrived.
type Request struct {
	ID        string       `json:"id"`
	Time      time.Time    `json:"time"`
	Team      string       `json:"team"`
	Key       string       `json:"key"`
	Route     string       `json:"route"`
	Format    chat.Format  `json:"format"`
	Stream    bool         `json:"stream,omitzero"`
	Outcome   Outcome      `json:"outcome"`
	Status    int          `json:"status,omitzero"`
	Message   string       `json:"message,omitzero"`
	Cache     string       `json:"cache,omitzero"` // "hit" or "shared"
	Model     string       `json:"model,omitzero"` // the one whose answer was used
	First     int64        `json:"first,omitzero"` // the first piece of the answer went out
	Total     int64        `json:"total"`
	Usage     chat.Usage   `json:"usage"`
	Cost      money.Amount `json:"cost"` // of all attempts
	Estimated bool         `json:"estimated,omitzero"`
	Notes     []string     `json:"notes,omitempty"`
	Attempts  []Attempt    `json:"attempts,omitempty"`
	Content   *Content     `json:"content,omitzero"`
}

// Attempt is one call to an upstream, or the reason why there was none.
type Attempt struct {
	N         int          `json:"n"`
	Kind      string       `json:"kind"` // "first", "retry", "failover" or "hedge"
	Model     string       `json:"model"`
	Upstream  string       `json:"upstream"`
	Start     int64        `json:"start"`
	Sent      int64        `json:"sent,omitzero"`  // left the queue
	First     int64        `json:"first,omitzero"` // the answer began
	End       int64        `json:"end,omitzero"`
	Outcome   Outcome      `json:"outcome"`
	Status    int          `json:"status,omitzero"`
	Message   string       `json:"message,omitzero"`
	RequestID string       `json:"request_id,omitzero"` // the provider's own, for its support
	Usage     chat.Usage   `json:"usage"`
	Reserved  money.Amount `json:"reserved,omitzero"`
	Cost      money.Amount `json:"cost"`
	Estimated bool         `json:"estimated,omitzero"` // the provider did not say, so this is an upper bound or an estimate
}

// Content is stored only for teams that asked for it, after redaction.
type Content struct {
	Request  string `json:"request"`
	Response string `json:"response"`
}

type opening struct {
	ID       string       `json:"id"`
	N        int          `json:"n"`
	Time     time.Time    `json:"time"`
	Team     string       `json:"team"`
	Key      string       `json:"key"`
	Route    string       `json:"route"`
	Format   chat.Format  `json:"format"`
	Model    string       `json:"model"`
	Upstream string       `json:"upstream"`
	Reserved money.Amount `json:"reserved"`
}

type line struct {
	Open *opening `json:"open,omitzero"`
	Done *Request `json:"done,omitzero"`
}

// History may be used from any goroutine.
type History struct {
	journal *journal.Journal
	retain  time.Duration

	mu     sync.Mutex
	names  map[string]string // one copy of every name
	items  []*Item           // by time of their end, the oldest first
	byID   map[string]*Item
	newest map[uint32]time.Time // the last time that a segment mentions
}

// maxItems is how many requests the dashboard can look back on.
const maxItems = 200_000

// Item is the short form of a request that stays in memory.
type Item struct {
	Time      time.Time
	Team      string
	Key       string
	Route     string
	Model     string
	Outcome   Outcome
	Status    int
	Cache     bool
	First     int64
	Total     int64
	Input     int64
	Output    int64
	Cost      money.Amount
	Unsure    money.Amount // the part of the cost that no provider confirmed
	Attempts  []Short
	id        string
	pos       journal.Pos
	forgotten *Request // for requests that are not in the journal
}

// Short is an attempt in an Item.
type Short struct {
	Model    string
	Upstream string
	Kind     string
	Outcome  Outcome
	Cost     money.Amount
}

// Report says what was found on disk.
type Report struct {
	journal.Report
	Interrupted int
}

// Open reads the journal, tells the ledger what has been spent, and books what
// was running when the process died.
func Open(dir string, opts journal.Options, retain time.Duration, ledger *budget.Ledger) (*History, Report, error) {
	h := &History{retain: retain, names: map[string]string{}, byID: map[string]*Item{}, newest: map[uint32]time.Time{}}
	open := map[string][]opening{}
	j, rep, err := journal.Open(dir, opts, func(p journal.Pos, b []byte) error {
		var l line
		if err := json.Unmarshal(b, &l); err != nil {
			return err
		}
		switch {
		case l.Open != nil:
			open[l.Open.ID] = append(open[l.Open.ID], *l.Open)
			h.seen(p.Segment, l.Open.Time)
		case l.Done != nil:
			delete(open, l.Done.ID)
			for _, a := range l.Done.Attempts {
				ledger.Replay(l.Done.Time.Add(time.Duration(a.Start)*time.Microsecond), budget.Scope{Team: l.Done.Team, Key: l.Done.Key, Model: a.Model}, a.Cost)
			}
			h.seen(p.Segment, l.Done.Time)
			h.add(l.Done, p, true)
		}
		return nil
	})
	if err != nil {
		return nil, Report{Report: rep}, err
	}
	h.journal = j
	for _, calls := range open {
		r := &Request{
			ID: calls[0].ID, Time: calls[0].Time, Team: calls[0].Team, Key: calls[0].Key, Route: calls[0].Route, Format: calls[0].Format,
			Outcome: Interrupted, Message: "Switchyard stopped while this was running. The cost is the most it can have been.", Estimated: true,
		}
		for _, o := range calls {
			r.Attempts = append(r.Attempts, Attempt{
				N: o.N, Model: o.Model, Upstream: o.Upstream, Start: o.Time.Sub(r.Time).Microseconds(),
				Outcome: Interrupted, Reserved: o.Reserved, Cost: o.Reserved, Estimated: true,
			})
			r.Cost = money.Add(r.Cost, o.Reserved)
			ledger.Replay(o.Time, budget.Scope{Team: o.Team, Key: o.Key, Model: o.Model}, o.Reserved)
		}
		if err := h.Finish(r); err != nil {
			j.Close()
			return nil, Report{Report: rep}, err
		}
	}
	return h, Report{Report: rep, Interrupted: len(open)}, nil
}

func (h *History) seen(segment uint32, t time.Time) {
	if t.After(h.newest[segment]) {
		h.newest[segment] = t
	}
}

// Begin writes down that an attempt is about to be sent.
func (h *History) Begin(r *Request, a *Attempt, at time.Time) error {
	_, err := h.write(line{Open: &opening{
		ID: r.ID, N: a.N, Time: at, Team: r.Team, Key: r.Key, Route: r.Route, Format: r.Format,
		Model: a.Model, Upstream: a.Upstream, Reserved: a.Reserved,
	}}, at)
	return err
}

// Finish writes down a request that is over.
func (h *History) Finish(r *Request) error {
	p, err := h.write(line{Done: r}, r.Time)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.add(r, p, err == nil)
	return err
}

// Mention shows a request on the dashboard without writing it to disk. It is for
// requests that were turned away: a client that ignores its limit must not be
// able to fill the disk.
func (h *History) Mention(r *Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.add(r, journal.Pos{}, false)
}

func (h *History) write(l line, t time.Time) (journal.Pos, error) {
	b, err := json.Marshal(l)
	if err != nil {
		return journal.Pos{}, fmt.Errorf("history: %w", err)
	}
	p, err := h.journal.Append(b)
	if err == nil {
		h.mu.Lock()
		h.seen(p.Segment, t)
		h.mu.Unlock()
	}
	return p, err
}

func (h *History) name(s string) string {
	if known, ok := h.names[s]; ok {
		return known
	}
	h.names[s] = s
	return s
}

func (h *History) add(r *Request, p journal.Pos, stored bool) {
	it := &Item{
		Time: r.Time, Team: h.name(r.Team), Key: h.name(r.Key), Route: h.name(r.Route), Model: h.name(r.Model),
		Outcome: Outcome(h.name(string(r.Outcome))), Status: r.Status, Cache: r.Cache != "", First: r.First, Total: r.Total,
		Input: r.Usage.AllInput(), Output: r.Usage.Output, Cost: r.Cost, id: r.ID, pos: p,
	}
	for _, a := range r.Attempts {
		it.Attempts = append(it.Attempts, Short{h.name(a.Model), h.name(a.Upstream), h.name(a.Kind), Outcome(h.name(string(a.Outcome))), a.Cost})
		if a.Estimated {
			it.Unsure = money.Add(it.Unsure, a.Cost)
		}
	}
	if !stored {
		it.forgotten = r
	}
	h.items = append(h.items, it)
	h.byID[it.id] = it
	if len(h.items) > maxItems {
		h.drop(maxItems / 10)
	}
}

func (h *History) drop(n int) {
	for _, it := range h.items[:n] {
		delete(h.byID, it.id)
	}
	h.items = slices.Clone(h.items[n:])
}

// Get returns a finished request.
func (h *History) Get(id string) (*Request, bool) {
	h.mu.Lock()
	it := h.byID[id]
	h.mu.Unlock()
	if it == nil {
		return nil, false
	}
	return h.load(it)
}

func (h *History) load(it *Item) (*Request, bool) {
	if it.forgotten != nil {
		return it.forgotten, true
	}
	b, err := h.journal.Read(it.pos)
	if err != nil {
		return nil, false
	}
	var l line
	if json.Unmarshal(b, &l) != nil || l.Done == nil {
		return nil, false
	}
	return l.Done, true
}

// Recent returns the last requests for which keep is true, the newest first.
func (h *History) Recent(n int, keep func(*Item) bool) []*Request {
	h.mu.Lock()
	var found []*Item
	for i := len(h.items) - 1; i >= 0 && len(found) < n; i-- {
		if keep(h.items[i]) {
			found = append(found, h.items[i])
		}
	}
	h.mu.Unlock()
	var out []*Request
	for _, it := range found {
		if r, ok := h.load(it); ok {
			out = append(out, r)
		}
	}
	return out
}

// Since returns the requests that began at or after a time.
func (h *History) Since(t time.Time) []*Item {
	h.mu.Lock()
	defer h.mu.Unlock()
	// The order is that of their end, and some take long. Look back far enough.
	i := len(h.items)
	for i > 0 && h.items[i-1].Time.After(t.Add(-time.Hour)) {
		i--
	}
	var out []*Item
	for _, it := range h.items[i:] {
		if !it.Time.Before(t) {
			out = append(out, it)
		}
	}
	return out
}

// Expire deletes files in which everything is older than the retention time.
func (h *History) Expire(now time.Time) error {
	limit := now.Add(-h.retain)
	h.mu.Lock()
	first := h.journal.Segment()
	for n, newest := range h.newest {
		if newest.After(limit) {
			first = min(first, n)
		}
	}
	for n := range h.newest {
		if n < first {
			delete(h.newest, n)
		}
	}
	old := 0
	for old < len(h.items) && h.items[old].forgotten == nil && h.items[old].pos.Segment < first {
		old++
	}
	h.drop(old)
	h.mu.Unlock()
	return h.journal.RemoveBefore(first)
}

// Err is set when nothing can be written any more.
func (h *History) Err() error { return h.journal.Err() }

func (h *History) Close() error { return h.journal.Close() }
