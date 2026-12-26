package limit

import (
	"sync"
	"time"
)

// State of a breaker.
type State string

const (
	Closed   State = "closed"    // requests pass
	Open     State = "open"      // the upstream is left alone
	HalfOpen State = "half-open" // one request at a time finds out if it is back
)

// BreakerConfig says when a breaker opens.
type BreakerConfig struct {
	Window      time.Duration // how far back failures count
	MinRequests int           // fewer results than this prove nothing
	FailPercent int
	OpenFor     time.Duration // doubles with every failed probe
	MaxOpenFor  time.Duration // but not beyond this
}

// Breaker stops requests to an upstream that keeps failing.
type Breaker struct {
	mu      sync.Mutex
	conf    BreakerConfig
	state   State
	slots   [10]struct{ ok, failed int } // the window in ten parts
	slot    int64
	until   time.Time
	openFor time.Duration
	probing bool
	opened  int // how often it went from closed to open
}

func NewBreaker(conf BreakerConfig) *Breaker {
	return &Breaker{conf: conf, state: Closed, openFor: conf.OpenFor}
}

func (b *Breaker) Configure(conf BreakerConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.conf = conf
}

// Result is how a permitted request ended.
type Result int

const (
	Success Result = iota
	Failure
	Unknown // cancelled or refused for another reason: says nothing about the upstream
)

// Allow asks for permission to send a request. If it is given, done must be
// called with the result. Otherwise retry says when to ask again.
func (b *Breaker) Allow(now time.Time) (done func(time.Time, Result), retry time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if now.Before(b.until) {
			return nil, b.until.Sub(now)
		}
		b.state = HalfOpen
		fallthrough
	case HalfOpen:
		if b.probing {
			return nil, time.Second
		}
		b.probing = true
		return b.once(b.probed), 0
	}
	return b.once(b.counted), 0
}

// Ready reports whether Allow would say yes, without asking.
func (b *Breaker) Ready(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == Closed || b.state == Open && !now.Before(b.until) || b.state == HalfOpen && !b.probing
}

func (b *Breaker) once(f func(time.Time, Result)) func(time.Time, Result) {
	var once sync.Once
	return func(now time.Time, r Result) {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			f(now, r)
		})
	}
}

// Report adds a result that comes after done has been called, such as a stream
// that began well and broke off later.
func (b *Breaker) Report(now time.Time, r Result) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counted(now, r)
}

func (b *Breaker) probed(now time.Time, r Result) {
	b.probing = false
	switch r {
	case Success:
		b.state = Closed
		b.openFor = b.conf.OpenFor
		b.slots = [10]struct{ ok, failed int }{}
	case Failure:
		b.openFor = min(2*b.openFor, max(b.conf.MaxOpenFor, b.conf.OpenFor))
		b.state, b.until = Open, now.Add(b.openFor)
	}
	// After Unknown, the next request is the probe.
}

func (b *Breaker) counted(now time.Time, r Result) {
	if b.state != Closed || r == Unknown {
		return // It began before the breaker opened, and is old news.
	}
	b.turn(now)
	s := &b.slots[b.slot%10]
	if r == Success {
		s.ok++
		return
	}
	s.failed++
	ok, failed := 0, 0
	for _, s := range b.slots {
		ok, failed = ok+s.ok, failed+s.failed
	}
	if n := ok + failed; n >= b.conf.MinRequests && failed*100 >= b.conf.FailPercent*n {
		b.state, b.until, b.openFor = Open, now.Add(b.conf.OpenFor), b.conf.OpenFor
		b.opened++
	}
}

// turn empties the parts of the window that have passed.
func (b *Breaker) turn(now time.Time) {
	slot := now.UnixNano() / max(int64(b.conf.Window)/10, 1)
	for i := b.slot + 1; i <= slot && i <= b.slot+10; i++ {
		b.slots[i%10] = struct{ ok, failed int }{}
	}
	b.slot = max(b.slot, slot)
}

// Look returns the state for the dashboard.
func (b *Breaker) Look(now time.Time) (state State, retry time.Duration, opened int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == Open {
		retry = max(b.until.Sub(now), 0)
	}
	return b.state, retry, b.opened
}
