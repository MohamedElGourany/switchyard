// Package limit decides which request may go on, and when: rate limits per key
// and team, fair queues in front of the upstreams, and circuit breakers.
package limit

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// Rates are the limits of one key or one team. Zero means no limit.
type Rates struct {
	RPM, TPM      int64
	MaxConcurrent int64
}

// Limiter enforces the rates of keys and teams.
type Limiter struct {
	mu    sync.Mutex
	users map[string]*user
}

type user struct {
	rates    Rates
	requests bucket
	tokens   bucket
	running  int64
}

// bucket fills up with the limit in the course of a minute and holds no more
// than that. It may be in debt: the tokens of an answer are known only when they
// have been used, and what was too much has to be waited off.
type bucket struct {
	level float64
	at    time.Time
}

func (b *bucket) fill(now time.Time, perMinute int64) {
	size := float64(perMinute)
	if b.at.IsZero() {
		b.level = size
	} else if d := now.Sub(b.at); d > 0 {
		b.level += size * d.Minutes()
	}
	b.level = min(b.level, size)
	if now.After(b.at) {
		b.at = now
	}
}

// wait returns how long it takes until n fit. A request that is larger than the
// whole bucket waits for a full one.
func (b *bucket) wait(n, perMinute int64) time.Duration {
	missing := float64(min(n, perMinute)) - b.level
	if missing <= 1e-9 { // The level is a sum of fractions.
		return 0
	}
	return time.Duration(math.Ceil(missing / float64(perMinute) * float64(time.Minute)))
}

func NewLimiter() *Limiter { return &Limiter{users: map[string]*user{}} }

// Configure sets the limits of all users. Known ones keep their level.
func (l *Limiter) Configure(rates map[string]Rates) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, r := range rates {
		if u := l.users[name]; u != nil {
			if (u.rates.RPM == 0) != (r.RPM == 0) {
				u.requests = bucket{}
			}
			if (u.rates.TPM == 0) != (r.TPM == 0) {
				u.tokens = bucket{}
			}
			u.rates = r
		} else {
			l.users[name] = &user{rates: r}
		}
	}
	for name := range l.users {
		if _, ok := rates[name]; !ok {
			// Tickets hold a pointer, so what still runs can end.
			delete(l.users, name)
		}
	}
}

// Refused says which limit stands in the way.
type Refused struct {
	User  string
	Limit string
	Wait  time.Duration
}

// Ticket is the permission for one request. It must be given back with Done.
type Ticket struct {
	l         *Limiter
	users     []*user
	estimated int64
	once      sync.Once
}

// Admit checks the limits of all named users and charges them, or none.
func (l *Limiter) Admit(now time.Time, tokens int64, names ...string) (*Ticket, *Refused) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := &Ticket{l: l, estimated: tokens}
	var refused *Refused
	refuse := func(name string, wait time.Duration, format string, args ...any) {
		if refused == nil || wait > refused.Wait {
			refused = &Refused{name, fmt.Sprintf(format, args...), wait}
		}
	}
	for _, name := range names {
		u := l.users[name]
		if u == nil {
			continue
		}
		t.users = append(t.users, u)
		r := u.rates
		if r.MaxConcurrent > 0 && u.running >= r.MaxConcurrent {
			refuse(name, time.Second, "%d requests at the same time", r.MaxConcurrent)
		}
		if r.RPM > 0 {
			u.requests.fill(now, r.RPM)
			if w := u.requests.wait(1, r.RPM); w > 0 {
				refuse(name, w, "%d requests per minute", r.RPM)
			}
		}
		if r.TPM > 0 {
			u.tokens.fill(now, r.TPM)
			if w := u.tokens.wait(max(tokens, 1), r.TPM); w > 0 {
				refuse(name, w, "%d tokens per minute", r.TPM)
			}
		}
	}
	if refused != nil {
		return nil, refused
	}
	for _, u := range t.users {
		u.running++
		u.requests.level--
		u.tokens.level -= float64(tokens)
	}
	return t, nil
}

// Done ends the request and corrects the estimate of its tokens.
func (t *Ticket) Done(tokens int64) {
	t.once.Do(func() {
		t.l.mu.Lock()
		defer t.l.mu.Unlock()
		for _, u := range t.users {
			u.running--
			u.tokens.level -= float64(tokens - t.estimated)
		}
	})
}
