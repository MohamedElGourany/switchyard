package cache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var limits = Limits{TTL: time.Minute, MaxBytes: 10_000}

func body(s string) *Entry { return &Entry{Body: []byte(s)} }

func TestSingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		var calls, same atomic.Int64
		var wg sync.WaitGroup
		for range 100 {
			wg.Go(func() {
				e, _, lead, err := c.Get(t.Context(), "t", KeyOf([]byte("q")), limits)
				if err != nil {
					t.Error(err)
				}
				if lead != nil {
					calls.Add(1)
					time.Sleep(time.Second)
					e = body("answer")
					lead.Finish(e)
				}
				if string(e.Body) == "answer" {
					same.Add(1)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 1 || same.Load() != 100 {
			t.Errorf("%d calls, %d answers", calls.Load(), same.Load())
		}
	})
}

// When the first caller fails or goes away, the others must neither fail with it
// nor all rush off at once.
func TestLeadIsPassedOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		var leads atomic.Int64
		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				e, _, lead, _ := c.Get(t.Context(), "t", Key{}, limits)
				if lead == nil {
					if string(e.Body) != "third time lucky" {
						t.Errorf("got %q", e.Body)
					}
					return
				}
				time.Sleep(time.Second)
				if leads.Add(1) < 3 {
					lead.Finish(nil)
				} else {
					lead.Finish(body("third time lucky"))
				}
			})
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		time.Sleep(time.Microsecond)
		if _, _, _, err := c.Get(ctx, "t", Key{}, limits); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a waiter that gave up got %v", err)
		}
		wg.Wait()
		if leads.Load() != 3 {
			t.Errorf("%d calls", leads.Load())
		}
	})
}

func TestTeamsAreSeparate(t *testing.T) {
	c := New()
	key := KeyOf([]byte("same question"))
	_, _, lead, _ := c.Get(t.Context(), "a", key, limits)
	// Team b must not even notice that team a is asking the same.
	_, waited, other, _ := c.Get(t.Context(), "b", key, limits)
	if other == nil || waited {
		t.Fatal("team b sees what team a does")
	}
	lead.Finish(body("secret"))
	other.Finish(nil)
	if e, _, _, _ := c.Get(t.Context(), "b", key, limits); e != nil {
		t.Fatalf("team b got %q", e.Body)
	}
	for i := range 100 { // Team b fills its own shelf.
		_, _, l, _ := c.Get(t.Context(), "b", KeyOf([]byte(fmt.Sprint(i))), limits)
		l.Finish(body(strings.Repeat("x", 1000)))
	}
	if e, _, _, _ := c.Get(t.Context(), "a", key, limits); e == nil {
		t.Error("team b pushed out the answer of team a")
	}
	if n, bytes := c.Size(); bytes > 2*limits.MaxBytes || n != 1+7 {
		t.Errorf("%d answers with %d bytes", n, bytes)
	}
}

func TestExpiryAndOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New()
		put := func(name string, size int) {
			_, _, l, _ := c.Get(t.Context(), "t", KeyOf([]byte(name)), limits)
			l.Finish(body(strings.Repeat("x", size)))
		}
		has := func(name string) bool {
			e, _, l, _ := c.Get(t.Context(), "t", KeyOf([]byte(name)), limits)
			if l != nil {
				l.Finish(nil)
			}
			return e != nil
		}
		put("a", 4000)
		put("b", 4000)
		has("a") // now b is the older one
		put("c", 4000)
		if !has("a") || has("b") || !has("c") {
			t.Error("did not remove the least recently used")
		}
		put("huge", 20_000)
		if has("huge") || !has("a") {
			t.Error("an answer above the limit was stored")
		}
		time.Sleep(time.Minute)
		if has("a") {
			t.Error("did not expire")
		}
	})
}

func TestKeyOf(t *testing.T) {
	if KeyOf([]byte("ab"), []byte("c")) == KeyOf([]byte("a"), []byte("bc")) {
		t.Error("the border between parts does not count")
	}
}
