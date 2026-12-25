package budget

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

func amount(a money.Amount) *config.Amount { c := config.Amount(a); return &c }

func budgets(list ...*config.Budget) map[string]*config.Budget {
	m := map[string]*config.Budget{}
	for _, b := range list {
		m[b.Name] = b
	}
	return m
}

var noon = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// TestHardLimitHolds is the promise of this package. Many goroutines reserve and
// settle at random, budgets are swapped in between, and the test keeps its own
// books with atomics, which know nothing of the ledger's lock.
func TestHardLimitHolds(t *testing.T) {
	const workers, rounds = 32, 3000
	teams, models := []string{"a", "b", "c"}, []string{"x", "y"}
	conf := budgets(
		&config.Budget{Name: "all", Window: "month", Hard: amount(400_000)},
		&config.Budget{Name: "a", Team: "a", Window: "day", Hard: amount(90_000), Soft: amount(10_000)},
		&config.Budget{Name: "b-x", Team: "b", Model: "x", Window: "day", Hard: amount(70_000)},
		&config.Budget{Name: "key", Key: "a1", Window: "day", Hard: amount(30_000)},
	)
	l := New(time.UTC, conf)

	covers := func(b *config.Budget, s Scope) bool {
		return (b.Team == "" || b.Team == s.Team) && (b.Key == "" || b.Key == s.Key) && (b.Model == "" || b.Model == s.Model)
	}
	spent := map[string]*atomic.Int64{} // what really was spent
	for name := range conf {
		spent[name] = &atomic.Int64{}
	}
	var refused, accepted atomic.Int64

	stop := make(chan struct{})
	var watchers, wg sync.WaitGroup
	watchers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, s := range l.Status(noon) {
				if s.Spent+s.Reserved > *s.Hard || s.Reserved < 0 || s.Spent < 0 {
					t.Errorf("%s: spent %d and reserved %d of %d", s.Name, s.Spent, s.Reserved, *s.Hard)
					return
				}
			}
			l.Configure(conf) // A reload must not lose or invent money.
		}
	})
	for w := range workers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 1))
			for range rounds {
				team := teams[rng.IntN(3)]
				s := Scope{team, fmt.Sprint(team, rng.IntN(2)), models[rng.IntN(2)]}
				worst := money.Amount(1 + rng.IntN(500))
				h, denied, _ := l.Reserve(noon, s, worst)
				if denied != nil {
					refused.Add(1)
					if denied.Spent+denied.Reserved+worst <= denied.Limit {
						t.Errorf("refused although there was room: %+v", denied)
					}
					continue
				}
				accepted.Add(1)
				cost := money.Amount(rng.Int64N(int64(worst) + 1))
				for name, b := range conf {
					if covers(b, s) {
						if total := spent[name].Add(int64(cost)); total > int64(*b.Hard) {
							t.Errorf("%s: %d spent of %d", name, total, *b.Hard)
						}
					}
				}
				h.Settle(cost)
				h.Settle(cost) // must change nothing
			}
		})
	}
	wg.Wait()
	close(stop)
	watchers.Wait()
	for _, s := range l.Status(noon) {
		if s.Reserved != 0 || int64(s.Spent) != spent[s.Name].Load() {
			t.Errorf("%s: ledger says %d spent and %d reserved, really spent %d", s.Name, s.Spent, s.Reserved, spent[s.Name].Load())
		}
		if s.Spent < *s.Hard/2 {
			t.Errorf("%s: only %d of %d spent, so the limit was never tested", s.Name, s.Spent, *s.Hard)
		}
	}
	t.Logf("%d accepted, %d refused", accepted.Load(), refused.Load())
}

// If calls cost more than they reserved, the limit is passed by what they cost
// too much, and not by more.
func TestOvershootIsBounded(t *testing.T) {
	l := New(time.UTC, budgets(&config.Budget{Name: "b", Window: "day", Hard: amount(10_000)}))
	var over atomic.Int64
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 2))
			for range 500 {
				if h, _, _ := l.Reserve(noon, Scope{}, 100); h != nil {
					cost := rng.Int64N(120)
					over.Add(max(cost-100, 0))
					h.Settle(money.Amount(cost))
				}
			}
		})
	}
	wg.Wait()
	s := l.Status(noon)[0]
	if s.Spent > 10_000+money.Amount(over.Load()) {
		t.Errorf("spent %d with an overshoot of %d", s.Spent, over.Load())
	}
}

func TestWindows(t *testing.T) {
	zurich, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Skip(err)
	}
	l := New(zurich, budgets(
		&config.Budget{Name: "d", Window: "day", Hard: amount(10)},
		&config.Budget{Name: "m", Window: "month", Hard: amount(15)},
	))
	before := time.Date(2026, 11, 29, 22, 59, 0, 0, time.UTC) // 23:59 in Zurich
	h, denied, _ := l.Reserve(before, Scope{}, 10)
	if denied != nil {
		t.Fatal(denied)
	}
	if _, denied, _ = l.Reserve(before, Scope{}, 1); denied == nil || denied.Budget != "d" || !denied.Until.Equal(before.Add(time.Minute)) {
		t.Fatalf("got %+v", denied)
	}
	after := before.Add(time.Minute) // the next day, in the same month
	if _, denied, _ = l.Reserve(after, Scope{}, 6); denied == nil || denied.Budget != "m" {
		t.Fatalf("got %+v", denied)
	}
	// The request ends after midnight and still belongs to the day it began.
	h.Settle(9)
	for _, s := range l.Status(after) {
		if want := map[string]money.Amount{"d": 0, "m": 9}[s.Name]; s.Spent != want {
			t.Errorf("%s: %d spent", s.Name, s.Spent)
		}
	}
	december := time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC)
	if _, denied, _ = l.Reserve(december, Scope{}, 10); denied != nil {
		t.Errorf("a new month starts from zero: %+v", denied)
	}
}

func TestNewBudgetKnowsThePast(t *testing.T) {
	l := New(time.UTC, nil)
	l.Replay(noon, Scope{Team: "a", Model: "x"}, 70)
	h, _, _ := l.Reserve(noon, Scope{Team: "a"}, 20)
	l.Configure(budgets(&config.Budget{Name: "a", Team: "a", Window: "month", Hard: amount(100), Soft: amount(80)}))
	if s := l.Status(noon)[0]; s.Spent != 70 || s.Reserved != 20 {
		t.Errorf("got %+v", s)
	}
	h.Settle(5)
	if _, _, soft := l.Reserve(noon, Scope{Team: "a"}, 10); len(soft) != 1 {
		t.Error("the soft limit was passed without a word")
	}
	if s := l.Status(noon)[0]; s.Spent != 75 || s.Reserved != 10 {
		t.Errorf("got %+v", s)
	}
}
