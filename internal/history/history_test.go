package history

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/journal"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

var noon = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func ledger() *budget.Ledger {
	hard := config.Amount(1000)
	return budget.New(time.UTC, map[string]*config.Budget{"b": {Name: "b", Team: "t", Window: "day", Hard: &hard}})
}

func spent(l *budget.Ledger) money.Amount { return l.Status(noon)[0].Spent }

func open(t *testing.T, dir string, l *budget.Ledger) (*History, Report) {
	t.Helper()
	h, rep, err := Open(dir, journal.Options{MaxSegment: 1 << 20}, 90*24*time.Hour, l)
	if err != nil {
		t.Fatal(err)
	}
	return h, rep
}

// The journal is cut at every byte, as if the process had died there. The budget
// may then never show less than what the calls that were sent can have cost.
func TestSpendingSurvivesACrashAtAnyByte(t *testing.T) {
	dir := t.TempDir()
	h, _ := open(t, dir, ledger())
	type step struct {
		size  int64
		least money.Amount // what may have been spent once this much is on disk
	}
	path := filepath.Join(dir, "00000001.log")
	size := func() int64 { st, _ := os.Stat(path); return st.Size() }
	steps := []step{{size(), 0}}
	r := &Request{ID: "r1", Time: noon, Team: "t", Key: "k", Outcome: OK}

	r.Attempts = append(r.Attempts, Attempt{N: 1, Model: "m", Reserved: 100})
	if err := h.Begin(r, &r.Attempts[0], noon); err != nil {
		t.Fatal(err)
	}
	steps = append(steps, step{size(), 100}) // Now the first call goes out.
	r.Attempts = append(r.Attempts, Attempt{N: 2, Model: "m", Reserved: 200})
	if err := h.Begin(r, &r.Attempts[1], noon.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	steps = append(steps, step{size(), 300})
	r.Attempts[0].Cost, r.Attempts[1].Cost, r.Cost = 0, 40, 40
	if err := h.Finish(r); err != nil {
		t.Fatal(err)
	}
	steps = append(steps, step{size(), 40})
	h.Close()
	whole, _ := os.ReadFile(path)

	for n := range len(whole) + 1 {
		var want money.Amount
		for _, s := range steps {
			if s.size <= int64(n) {
				want = s.least
			}
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "00000001.log"), whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		l := ledger()
		h, rep := open(t, dir, l)
		if spent(l) != want || (rep.Interrupted == 1) != (want > 40) {
			t.Fatalf("cut to %d bytes: %d spent, want %d. %+v", n, spent(l), want, rep)
		}
		h.Close()
		// The next start must not book it again.
		l = ledger()
		h, rep = open(t, dir, l)
		if spent(l) != want || rep.Interrupted != 0 {
			t.Fatalf("cut to %d bytes, second start: %d spent, %+v", n, spent(l), rep)
		}
		if got, ok := h.Get("r1"); want > 40 && (!ok || got.Outcome != Interrupted || got.Cost != want) {
			t.Fatalf("cut to %d bytes: the request is %+v", n, got)
		}
		h.Close()
	}
}

func TestRecentAndExpire(t *testing.T) {
	dir := t.TempDir()
	h, _, err := Open(dir, journal.Options{MaxSegment: 500}, 32*24*time.Hour, ledger())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := h.Finish(&Request{ID: string(rune('a' + i)), Time: noon.Add(time.Duration(i) * 24 * time.Hour), Team: "t", Outcome: OK}); err != nil {
			t.Fatal(err)
		}
	}
	h.Mention(&Request{ID: "turned away", Time: noon.Add(20 * 24 * time.Hour), Outcome: Refused})
	got := h.Recent(3, func(it *Item) bool { return it.Outcome == OK })
	if len(got) != 3 || got[0].ID != "t" || got[2].ID != "r" {
		t.Errorf("got %+v", got)
	}
	if err := h.Expire(noon.Add(42 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.Get("a"); ok {
		t.Error("the oldest request is still there")
	}
	if r, ok := h.Get("t"); !ok || r.ID != "t" {
		t.Error("the newest request is gone")
	}
	if r, ok := h.Get("turned away"); !ok || r.Outcome != Refused {
		t.Error("the refused request is gone")
	}
	h.Close()
	h, _ = open(t, dir, ledger())
	defer h.Close()
	if n := len(h.Since(time.Time{}.Add(2 * time.Hour))); n < 9 || n >= 20 {
		t.Errorf("%d requests after expiry", n)
	}
}
