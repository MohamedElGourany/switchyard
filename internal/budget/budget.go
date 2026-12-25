// Package budget keeps spending below its limits while many requests run at
// the same time.
//
// Every call to a provider first reserves the most it could cost and is refused
// if a hard limit has no room for that. When the real cost is known, it takes
// the place of the reservation. For every hard limit the ledger keeps
//
//	spent + reserved <= limit
//
// at all times, provided that no call costs more than it reserved.
package budget

import (
	"slices"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

// Scope says who spends money on what.
type Scope struct{ Team, Key, Model string }

// Ledger counts money. All methods may be called from any goroutine.
type Ledger struct {
	mu      sync.Mutex
	loc     *time.Location
	budgets []*account
	holds   map[*Hold]struct{}
	days    map[cell]money.Amount // everything that was spent, for new budgets
}

type cell struct {
	day int // 20261224
	Scope
}

type account struct {
	config.Budget
	windows map[int]*window // by day (20261224) or month (202612)
}

type window struct{ spent, reserved money.Amount }

// Hold is a reservation. It has to be settled exactly once.
type Hold struct {
	ledger *Ledger
	day    int
	scope  Scope
	amount money.Amount
}

// Denied explains why a reservation was refused.
type Denied struct {
	Budget string
	Window string
	Limit  money.Amount
	Spent  money.Amount
	// Reserved is what other running requests may still cost.
	Reserved money.Amount
	Asked    money.Amount
	Until    time.Time // when the next window begins
}

func New(loc *time.Location, budgets map[string]*config.Budget) *Ledger {
	l := &Ledger{loc: loc, holds: map[*Hold]struct{}{}, days: map[cell]money.Amount{}}
	l.Configure(budgets)
	return l
}

// Configure replaces the budgets. New ones start with what has been spent in
// their window already, and with what running requests have reserved.
func (l *Ledger) Configure(budgets map[string]*config.Budget) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.budgets = nil
	for _, b := range budgets {
		a := &account{Budget: *b, windows: map[int]*window{}}
		for c, spent := range l.days {
			if a.covers(c.Scope) {
				w := a.window(c.day)
				w.spent = money.Add(w.spent, spent)
			}
		}
		for h := range l.holds {
			if a.covers(h.scope) {
				w := a.window(h.day)
				w.reserved = money.Add(w.reserved, h.amount)
			}
		}
		l.budgets = append(l.budgets, a)
	}
	slices.SortFunc(l.budgets, func(a, b *account) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
}

func (a *account) covers(s Scope) bool {
	return (a.Team == "" || a.Team == s.Team) && (a.Key == "" || a.Key == s.Key) && (a.Model == "" || a.Model == s.Model)
}

func (a *account) window(day int) *window {
	if a.Window == "month" {
		day /= 100
	}
	w := a.windows[day]
	if w == nil {
		w = &window{}
		a.windows[day] = w
	}
	return w
}

func (l *Ledger) day(t time.Time) int {
	y, m, d := t.In(l.loc).Date()
	return y*10000 + int(m)*100 + d
}

func (l *Ledger) end(t time.Time, kind string) time.Time {
	y, m, d := t.In(l.loc).Date()
	if kind == "month" {
		return time.Date(y, m+1, 1, 0, 0, 0, 0, l.loc)
	}
	return time.Date(y, m, d+1, 0, 0, 0, 0, l.loc)
}

// Reserve sets an amount aside in all budgets that cover the scope, or in none
// of them. It also names the budgets whose soft limit is passed.
func (l *Ledger) Reserve(now time.Time, s Scope, amount money.Amount) (h *Hold, denied *Denied, soft []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := l.day(now)
	for _, a := range l.budgets {
		if a.Hard == nil || !a.covers(s) {
			continue
		}
		w := a.window(day)
		if money.Add(money.Add(w.spent, w.reserved), amount) > money.Amount(*a.Hard) {
			return nil, &Denied{
				Budget: a.Name, Window: a.Window, Limit: money.Amount(*a.Hard),
				Spent: w.spent, Reserved: w.reserved, Asked: amount, Until: l.end(now, a.Window),
			}, nil
		}
	}
	for _, a := range l.budgets {
		if !a.covers(s) {
			continue
		}
		w := a.window(day)
		w.reserved = money.Add(w.reserved, amount)
		if a.Soft != nil && money.Add(w.spent, w.reserved) > money.Amount(*a.Soft) {
			soft = append(soft, a.Name)
		}
	}
	h = &Hold{ledger: l, day: day, scope: s, amount: amount}
	l.holds[h] = struct{}{}
	return h, nil, soft
}

// Amount is what was reserved.
func (h *Hold) Amount() money.Amount { return h.amount }

// Settle replaces the reservation with the real cost. The money counts for the
// window in which the request began. Only the first call has an effect.
func (h *Hold) Settle(cost money.Amount) {
	l := h.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, open := l.holds[h]; !open {
		return
	}
	delete(l.holds, h)
	for _, a := range l.budgets {
		if a.covers(h.scope) {
			w := a.window(h.day)
			w.reserved -= h.amount
			w.spent = money.Add(w.spent, cost)
		}
	}
	l.record(h.day, h.scope, cost)
}

func (l *Ledger) record(day int, s Scope, cost money.Amount) {
	if cost > 0 {
		c := cell{day, s}
		l.days[c] = money.Add(l.days[c], cost)
	}
}

// Replay adds spending from the log, before the first request.
func (l *Ledger) Replay(began time.Time, s Scope, cost money.Amount) {
	l.mu.Lock()
	defer l.mu.Unlock()
	day := l.day(began)
	for _, a := range l.budgets {
		if a.covers(s) {
			w := a.window(day)
			w.spent = money.Add(w.spent, cost)
		}
	}
	l.record(day, s, cost)
}

// Forget drops what was spent before a time. Budgets look back one month at most.
func (l *Ledger) Forget(before time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldest := l.day(before)
	for c := range l.days {
		if c.day < oldest {
			delete(l.days, c)
		}
	}
	for _, a := range l.budgets {
		for id, w := range a.windows {
			if w.reserved == 0 && (a.Window == "month" && id < oldest/100 || a.Window == "day" && id < oldest) {
				delete(a.windows, id)
			}
		}
	}
}

// Status is the state of one budget.
type Status struct {
	Name     string        `json:"name"`
	Team     string        `json:"team,omitzero"`
	Key      string        `json:"key,omitzero"`
	Model    string        `json:"model,omitzero"`
	Window   string        `json:"window"`
	Soft     *money.Amount `json:"soft,omitzero"`
	Hard     *money.Amount `json:"hard,omitzero"`
	Spent    money.Amount  `json:"spent"`
	Reserved money.Amount  `json:"reserved"`
	Until    time.Time     `json:"until"`
}

func (l *Ledger) Status(now time.Time) []Status {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Status, 0, len(l.budgets))
	for _, a := range l.budgets {
		w := a.window(l.day(now))
		out = append(out, Status{
			Name: a.Name, Team: a.Team, Key: a.Key, Model: a.Model, Window: a.Window,
			Soft: (*money.Amount)(a.Soft), Hard: (*money.Amount)(a.Hard), Spent: w.spent, Reserved: w.reserved, Until: l.end(now, a.Window),
		})
	}
	return out
}

// Hard reports whether a hard limit covers the scope, whatever the model is.
func (l *Ledger) Hard(team, key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.budgets, func(a *account) bool {
		return a.Hard != nil && (a.Team == "" || a.Team == team) && (a.Key == "" || a.Key == key)
	})
}
