package limit

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func TestRequestsPerMinute(t *testing.T) {
	l := NewLimiter()
	l.Configure(map[string]Rates{"k": {RPM: 60}, "team": {RPM: 90}})
	pass := func(at time.Duration) *Refused {
		ticket, refused := l.Admit(t0.Add(at), 0, "k", "team")
		if ticket != nil {
			ticket.Done(0)
		}
		return refused
	}
	for i := range 60 {
		if r := pass(0); r != nil {
			t.Fatalf("request %d: %+v", i, r)
		}
	}
	r := pass(0)
	if r == nil || r.User != "k" || r.Wait != time.Second {
		t.Fatalf("got %+v", r)
	}
	if r := pass(999 * time.Millisecond); r == nil {
		t.Fatal("too early")
	}
	if r := pass(time.Second); r != nil {
		t.Fatalf("the promised time has passed: %+v", r)
	}
	// A refusal must not cost anything, or a client that keeps asking never gets in.
	for range 1000 {
		pass(1500 * time.Millisecond)
	}
	if r := pass(2 * time.Second); r != nil {
		t.Fatalf("refusals were charged: %+v", r)
	}
}

func TestTokensAreCorrectedAfterwards(t *testing.T) {
	l := NewLimiter()
	l.Configure(map[string]Rates{"k": {TPM: 6000}})
	a, _ := l.Admit(t0, 1000, "k")
	a.Done(9000) // 3000 more than there were
	_, r := l.Admit(t0, 1000, "k")
	if r == nil || r.Wait != 40*time.Second { // 3000 of debt and 1000, at 100 a second
		t.Fatalf("got %+v", r)
	}
	b, r := l.Admit(t0.Add(time.Minute), 1000, "k")
	if r != nil {
		t.Fatal(r)
	}
	b.Done(0)
	// A request that is larger than the limit gets through when the bucket is full.
	if _, r = l.Admit(t0.Add(3*time.Minute), 50_000, "k"); r != nil {
		t.Fatalf("can never be sent: %+v", r)
	}
}

func TestConcurrentRequests(t *testing.T) {
	l := NewLimiter()
	l.Configure(map[string]Rates{"k": {MaxConcurrent: 5}})
	var running, most atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 200 {
				ticket, _ := l.Admit(time.Now(), 0, "k")
				if ticket == nil {
					continue
				}
				n := running.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				running.Add(-1)
				ticket.Done(0)
				ticket.Done(0)
			}
		})
	}
	wg.Wait()
	if most.Load() > 5 || l.users["k"].running != 0 {
		t.Errorf("%d at once, %d left over", most.Load(), l.users["k"].running)
	}
}

// One team floods the gate. The other one sends a request now and then, and must
// not wait longer than it takes for one place to become free.
func TestGateIsFair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const places, work = 4, 100 * time.Millisecond
		g := NewGate(places)
		var wg sync.WaitGroup
		for range 1000 {
			wg.Go(func() {
				leave, err := g.Enter(t.Context(), "loud", 1, time.Hour)
				if err != nil {
					t.Error(err)
					return
				}
				time.Sleep(work)
				leave()
			})
		}
		synctest.Wait()
		for range 20 {
			begin := time.Now()
			leave, err := g.Enter(t.Context(), "quiet", 1, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if waited := time.Since(begin); waited > work {
				t.Errorf("waited %v behind the other team", waited)
			}
			time.Sleep(work / 2)
			leave()
			time.Sleep(130 * time.Millisecond)
		}
		wg.Wait()
		if used, _, waiting := g.Load(); used != 0 || waiting != 0 || len(g.teams) != 0 {
			t.Errorf("%d used, %d waiting, %d teams left", used, waiting, len(g.teams))
		}
	})
}

// With all lines full, places are shared in the ratio of the weights.
func TestGateWeights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(8)
		var done [2]atomic.Int64
		ctx, stop := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for i, team := range []string{"one", "three"} {
			for w := range 40 {
				wg.Go(func() {
					rng := rand.New(rand.NewPCG(uint64(i), uint64(w)))
					for {
						leave, err := g.Enter(ctx, team, 1+2*i, time.Hour)
						if err != nil {
							return
						}
						time.Sleep(time.Duration(50+rng.IntN(100)) * time.Millisecond)
						leave()
						done[i].Add(1)
					}
				})
			}
		}
		time.Sleep(5 * time.Minute)
		stop()
		wg.Wait()
		if ratio := float64(done[1].Load()) / float64(done[0].Load()); ratio < 2.8 || ratio > 3.2 {
			t.Errorf("the ratio is %.2f", ratio)
		}
	})
}

// Waiters that give up at random moments must not take a place with them.
func TestGateLosesNoPlace(t *testing.T) {
	g := NewGate(3)
	var inside atomic.Int64
	var wg sync.WaitGroup
	for w := range 40 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 0))
			for range 300 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rng.IntN(300))*time.Microsecond)
				leave, err := g.Enter(ctx, string(rune('a'+w%5)), 1, time.Duration(rng.IntN(300))*time.Microsecond)
				if err == nil {
					if inside.Add(1) > 3 {
						t.Error("too many inside")
					}
					inside.Add(-1)
					leave()
					leave()
				} else if !errors.Is(err, ErrQueueTimeout) && !errors.Is(err, context.DeadlineExceeded) {
					t.Error(err)
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if used, _, waiting := g.Load(); used != 0 || waiting != 0 || len(g.teams) != 0 {
		t.Errorf("%d used, %d waiting, %d teams left", used, waiting, len(g.teams))
	}
}

func TestBreaker(t *testing.T) {
	b := NewBreaker(BreakerConfig{Window: 10 * time.Second, MinRequests: 4, FailPercent: 50, OpenFor: 5 * time.Second, MaxOpenFor: time.Minute})
	now := t0
	send := func(r Result) {
		t.Helper()
		done, retry := b.Allow(now)
		if done == nil {
			t.Fatalf("refused, %v to wait", retry)
		}
		done(now, r)
	}
	send(Failure)
	send(Failure)
	send(Failure)
	if s, _, _ := b.Look(now); s != Closed {
		t.Fatal("three failures are not enough to judge")
	}
	now = now.Add(11 * time.Second) // Those are forgotten now.
	send(Success)
	send(Success)
	send(Success)
	send(Failure)
	send(Unknown)
	send(Failure)
	late, _ := b.Allow(now)
	send(Failure)
	if s, retry, _ := b.Look(now); s != Open || retry != 5*time.Second {
		t.Fatalf("state %s for %v", s, retry)
	}
	late(now, Success) // The answer to an older request must not close it.
	if done, retry := b.Allow(now.Add(time.Second)); done != nil || retry != 4*time.Second {
		t.Fatalf("got permission, or %v to wait", retry)
	}

	now = now.Add(5 * time.Second)
	probe, _ := b.Allow(now)
	if probe == nil {
		t.Fatal("no probe")
	}
	if done, _ := b.Allow(now); done != nil || b.Ready(now) {
		t.Fatal("a second probe at the same time")
	}
	probe(now, Failure)
	if s, retry, _ := b.Look(now); s != Open || retry != 10*time.Second {
		t.Fatalf("after a failed probe: %s for %v", s, retry)
	}
	now = now.Add(10 * time.Second)
	send(Unknown) // A cancelled probe must not block the next one.
	send(Success)
	if s, _, _ := b.Look(now); s != Closed {
		t.Fatalf("after a good probe: %s", s)
	}
	send(Failure)
	if s, _, opened := b.Look(now); s != Closed || opened != 1 {
		t.Fatal("old failures still count after recovery")
	}
}
