package limit

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	// ErrQueueTimeout means that no place became free in time.
	ErrQueueTimeout = errors.New("no free place at the upstream")
)

// Gate lets a limited number of requests through to an upstream. When all places
// are taken, requests wait in one line per team.
//
// A free place goes to the waiting team that uses the fewest places for its
// weight. So a team that sends a thousand requests at once fills its own line,
// and the first request of another team gets the next place that becomes free.
type Gate struct {
	mu      sync.Mutex
	places  int
	used    int
	clock   uint64 // counts places given, to break ties
	teams   map[string]*lane
	waiting int
}

type lane struct {
	weight int
	used   int
	last   uint64 // when this team got its last place
	line   []*waiter
}

type waiter struct{ ready chan struct{} }

func NewGate(places int) *Gate { return &Gate{places: places, teams: map[string]*lane{}} }

// Resize changes the number of places. Requests that are through stay through.
func (g *Gate) Resize(places int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.places = places
	g.advance()
}

// Enter waits for a place. On success, leave gives it back.
func (g *Gate) Enter(ctx context.Context, team string, weight int, timeout time.Duration) (leave func(), err error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	g.mu.Lock()
	l := g.teams[team]
	if l == nil {
		l = &lane{}
		g.teams[team] = l
	}
	l.weight = max(weight, 1)
	w := &waiter{ready: make(chan struct{})}
	l.line = append(l.line, w)
	g.waiting++
	g.advance()
	g.mu.Unlock()

	var once sync.Once
	leave = func() { once.Do(func() { g.leave(team, l) }) }

	select {
	case <-w.ready:
		return leave, nil
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.ready:
		return leave, nil
	case <-ctx.Done():
		err = context.Cause(ctx)
	case <-timer.C:
		err = ErrQueueTimeout
	}
	if !g.abandon(team, l, w) {
		// The place came at the same moment. Pass it on.
		leave()
	}
	return nil, err
}

// abandon takes a waiter out of its line. It returns false if the waiter has
// a place already.
func (g *Gate) abandon(team string, l *lane, w *waiter) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, other := range l.line {
		if other == w {
			l.line = append(l.line[:i], l.line[i+1:]...)
			g.waiting--
			g.tidy(team, l)
			return true
		}
	}
	return false
}

func (g *Gate) leave(team string, l *lane) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.used--
	l.used--
	g.advance()
	g.tidy(team, l)
}

func (g *Gate) tidy(team string, l *lane) {
	if l.used == 0 && len(l.line) == 0 && g.teams[team] == l {
		delete(g.teams, team)
	}
}

// advance hands out free places.
func (g *Gate) advance() {
	for g.used < g.places && g.waiting > 0 {
		var next *lane
		for _, l := range g.teams {
			if len(l.line) > 0 && (next == nil || l.before(next)) {
				next = l
			}
		}
		w := next.line[0]
		next.line[0] = nil
		next.line = next.line[1:]
		g.waiting--
		g.used++
		g.clock++
		next.used++
		next.last = g.clock
		close(w.ready)
	}
}

// before compares used/weight without dividing.
func (l *lane) before(o *lane) bool {
	a, b := l.used*o.weight, o.used*l.weight
	return a < b || a == b && l.last < o.last
}

// Load returns how many requests are through and how many wait.
func (g *Gate) Load() (used, places, waiting int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.used, g.places, g.waiting
}
