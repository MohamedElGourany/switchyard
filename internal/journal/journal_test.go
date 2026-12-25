package journal

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var everyRecord = Options{MaxSegment: 1 << 20}

func open(t testing.TB, dir string, opts Options) (*Journal, []string, Report, error) {
	t.Helper()
	var got []string
	j, rep, err := Open(dir, opts, func(_ Pos, b []byte) error {
		got = append(got, string(b))
		return nil
	})
	return j, got, rep, err
}

func mustOpen(t testing.TB, dir string, opts Options) (*Journal, []string, Report) {
	t.Helper()
	j, got, rep, err := open(t, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return j, got, rep
}

func appendAll(t testing.TB, j *Journal, records ...string) []Pos {
	t.Helper()
	var out []Pos
	for _, r := range records {
		p, err := j.Append([]byte(r))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestAppendAndReopen(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, Options{MaxSegment: 200})
	var want []string
	for i := range 50 {
		want = append(want, fmt.Sprintf("record %d %s", i, strings.Repeat("x", i)))
	}
	want = append(want, "")
	pos := appendAll(t, j, want...)
	if pos[len(pos)-1].Segment < 5 {
		t.Errorf("only %d segments", pos[len(pos)-1].Segment)
	}
	for i, p := range pos {
		if b, err := j.Read(p); err != nil || string(b) != want[i] {
			t.Errorf("record %d: %q, %v", i, b, err)
		}
	}
	if _, _, _, err := open(t, dir, everyRecord); err == nil {
		t.Error("two processes can write to one journal")
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Append(nil); err == nil {
		t.Error("a closed journal accepts records")
	}

	j, got, rep := mustOpen(t, dir, everyRecord)
	if !slices.Equal(got, want) || rep.Cut != 0 {
		t.Errorf("got %q, %+v", got, rep)
	}
	if err := j.RemoveBefore(3); err != nil {
		t.Fatal(err)
	}
	j.Close()
	j, got, _ = mustOpen(t, dir, everyRecord)
	defer j.Close()
	if len(got) == 0 || !slices.Equal(got, want[len(want)-len(got):]) || len(got) == len(want) {
		t.Errorf("after removal: %q", got)
	}
}

// write makes a folder with one file.
func write(t testing.TB, name string, b []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestCutAtEveryByte is what a crash in the middle of a write leaves behind.
func TestCutAtEveryByte(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, everyRecord)
	records := []string{"first", "", "third, somewhat longer", "\x00\x00\x00\x00", "last"}
	pos := appendAll(t, j, records...)
	j.Close()
	whole, err := os.ReadFile(filepath.Join(dir, "00000001.log"))
	if err != nil {
		t.Fatal(err)
	}
	for size := range len(whole) + 1 {
		complete := 0
		for i := range pos {
			if pos[i].Offset+header+int64(len(records[i])) <= int64(size) {
				complete++
			}
		}
		dir := write(t, "00000001.log", whole[:size])
		j, got, _, err := open(t, dir, everyRecord)
		if err != nil {
			t.Fatalf("cut to %d bytes: %v", size, err)
		}
		if !slices.Equal(got, records[:complete]) {
			t.Fatalf("cut to %d bytes: got %q, want %q", size, got, records[:complete])
		}
		// And life goes on.
		appendAll(t, j, "new")
		j.Close()
		j, got, rep := mustOpen(t, dir, everyRecord)
		if !slices.Equal(got, append(slices.Clone(records[:complete]), "new")) || rep.Cut != 0 {
			t.Fatalf("cut to %d bytes, then: %q, %+v", size, got, rep)
		}
		j.Close()
	}
}

// Damage must never turn into a wrong record. If the disk had confirmed the
// damaged part, the journal must not open and must not touch the file.
func TestDamageAtEveryByte(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, everyRecord)
	records := []string{"first", "second", "third", "fourth"}
	pos := appendAll(t, j, records...)
	j.Close()
	whole, _ := os.ReadFile(filepath.Join(dir, "00000001.log"))
	for at := range whole {
		b := bytes.Clone(whole)
		b[at] ^= 0x41
		dir := write(t, "00000001.log", b)
		j, got, _, err := open(t, dir, everyRecord)
		if at >= int(pos[3].Offset) {
			// Nothing behind the last frame can vouch for it.
			if err != nil || !slices.Equal(got, records[:3]) {
				t.Fatalf("byte %d: %q, %v", at, got, err)
			}
			j.Close()
			continue
		}
		if !errors.Is(err, ErrDamaged) {
			t.Fatalf("byte %d: got %v", at, err)
		}
		if after, _ := os.ReadFile(filepath.Join(dir, "00000001.log")); !bytes.Equal(after, b) {
			t.Fatalf("byte %d: the evidence was changed", at)
		}
	}
}

// When the power fails, what was not flushed can have holes with good frames
// behind them. That is no damage: nobody was told that it is on disk.
func TestHoleInUnconfirmedPart(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, Options{MaxSegment: 1 << 20, SyncEvery: time.Hour})
	appendAll(t, j, "a", "b")
	if err := j.Sync(); err != nil {
		t.Fatal(err)
	}
	pos := appendAll(t, j, "c", "d", "e")
	whole, _ := os.ReadFile(filepath.Join(dir, "00000001.log")) // before Close flushes
	j.Close()
	clear(whole[pos[0].Offset:pos[1].Offset])
	j, got, rep := mustOpen(t, write(t, "00000001.log", whole), everyRecord)
	defer j.Close()
	if !slices.Equal(got, []string{"a", "b"}) || rep.Cut == 0 {
		t.Errorf("got %q, %+v", got, rep)
	}
}

func TestMissingAndForeignFiles(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, Options{MaxSegment: 30})
	appendAll(t, j, "one", "two", "three", "four", "five")
	j.Close()
	os.Remove(filepath.Join(dir, "00000002.log"))
	if _, _, _, err := open(t, dir, everyRecord); !errors.Is(err, ErrDamaged) {
		t.Errorf("a missing segment gives %v", err)
	}
	if _, _, _, err := open(t, write(t, "00000001.log", []byte("something else")), everyRecord); !errors.Is(err, ErrDamaged) {
		t.Errorf("a foreign file gives %v", err)
	}
	if _, _, _, err := open(t, write(t, "notes.log", nil), everyRecord); err == nil {
		t.Error("a foreign name was ignored")
	}
}

func TestManyWriters(t *testing.T) {
	dir := t.TempDir()
	j, _, _ := mustOpen(t, dir, Options{MaxSegment: 5000, SyncEvery: time.Millisecond})
	const writers, each = 8, 500
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 0))
			for i := range each {
				p, err := j.Append(fmt.Appendf(nil, "%d %d %s", w, i, strings.Repeat("x", rng.IntN(50))))
				if err != nil {
					t.Error(err)
					return
				}
				if b, err := j.Read(p); err != nil || !strings.HasPrefix(string(b), fmt.Sprintf("%d %d ", w, i)) {
					t.Errorf("read %q, %v", b, err)
				}
			}
		})
	}
	wg.Wait()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	next := make([]int, writers)
	j, got, _ := mustOpen(t, dir, everyRecord)
	defer j.Close()
	for _, r := range got {
		var w, i int
		fmt.Sscan(r, &w, &i)
		if i != next[w] {
			t.Fatalf("writer %d: record %d where %d was expected", w, i, next[w])
		}
		next[w]++
	}
	if len(got) != writers*each {
		t.Errorf("%d records", len(got))
	}
}
