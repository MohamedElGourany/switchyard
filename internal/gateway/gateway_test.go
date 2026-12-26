package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

var both = []chat.Format{chat.Anthropic, chat.OpenAI}

func always(p fake.Plan) func(int64, map[string]any) fake.Plan {
	return func(int64, map[string]any) fake.Plan { return p }
}

// words is a check that an answer is whole and from one attempt only.
var word = regexp.MustCompile(`^([abc])-(\d+)\.(\d+)$`)

func sound(t *testing.T, text string, want int) {
	t.Helper()
	list := strings.Fields(text)
	if want >= 0 && len(list) != want {
		t.Errorf("%d words instead of %d: %q", len(list), want, text)
	}
	from := ""
	for i, w := range list {
		m := word.FindStringSubmatch(w)
		if m == nil || m[3] != fmt.Sprint(i) {
			t.Errorf("word %d is %q in %q", i, w, text)
			return
		}
		if from == "" {
			from = m[1] + m[2]
		}
		if m[1]+m[2] != from {
			t.Errorf("the answer is a mixture: %q", text)
		}
	}
}

func TestEveryPairOfFormats(t *testing.T) {
	w := newWorld(t, nil)
	w.a.Plan, w.b.Plan = always(fake.Plan{Piece: 1}), always(fake.Plan{Piece: 1})
	for _, f := range both {
		for _, model := range []string{"only-a", "only-b"} {
			for _, stream := range []bool{true, false} {
				got := w.ask(f, model, "", stream)
				if !got.done || got.fault != "" {
					t.Errorf("%s to %s, stream %v: %+v", f, model, stream, got)
				}
				sound(t, got.text, 12)
				r := w.last()
				if r.Outcome != history.OK || r.Usage.Output != 12 || r.Usage.Input < 10 || r.Cost != money.Amount(r.Usage.Input*1000+r.Usage.Output*10000) {
					t.Errorf("%s to %s, stream %v: the record is %+v", f, model, stream, r)
				}
			}
		}
	}
}

// What is not translated must arrive as it was sent, in both directions.
func TestPassesUnknownThingsOn(t *testing.T) {
	w := newWorld(t, func(c obj) { c["teams"].(obj)["red"].(obj)["allow_unpriced"] = true })
	reply := `{"id":"x","new_member":[1.0,1e2],"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":4,"more":1}}`
	w.a.Plan = always(fake.Plan{Status: 200, Body: reply, Header: map[string]string{"Content-Type": "application/json"}})
	got := w.ask(chat.Anthropic, "", `{"model":"only-a", "max_tokens":50,"messages":[{"role":"user","content":"x"}], "brand_new":{"a":1.50}}`, false,
		"Anthropic-Beta", "some-feature", "Anthropic-Version", "2026-10-21", "Cookie", "private=1")
	if got.body != reply {
		t.Errorf("answer: %s", got.body)
	}
	if want := `{"model":"real-a", "max_tokens":50,"messages":[{"role":"user","content":"x"}], "brand_new":{"a":1.50}}`; string(*w.a.LastBody.Load()) != want {
		t.Errorf("request: %s", *w.a.LastBody.Load())
	}
	h := *w.a.LastHead.Load()
	if h.Get("X-Api-Key") != secret || h.Get("Anthropic-Beta") != "some-feature" || h.Get("Anthropic-Version") != "2026-10-21" {
		t.Errorf("headers: %v", h)
	}
	if h.Get("Cookie") != "" || h.Get("Authorization") != "" {
		t.Errorf("private headers went out: %v", h)
	}
	if r := w.last(); r.Usage.Input != 3 || r.Usage.Output != 4 {
		t.Errorf("usage %+v", r.Usage)
	}
}

func TestUsageChunkOnlyIfWanted(t *testing.T) {
	w := newWorld(t, nil)
	body := `{"model":"only-b","stream":true,"messages":[{"role":"user","content":"x"}]%s}`
	got := w.ask(chat.OpenAI, "", fmt.Sprintf(body, ""), true)
	if strings.Contains(got.body, `"prompt_tokens"`) || !got.done {
		t.Errorf("the client did not ask for the usage: %s", got.body)
	}
	if r := w.last(); r.Usage.Output != 12 {
		t.Errorf("the record needs it anyway: %+v", r.Usage)
	}
	w.ask(chat.OpenAI, "", fmt.Sprintf(body, `,"stream_options":{"include_obfuscation":false}`), true)
	if sent := string(*w.b.LastBody.Load()); !strings.Contains(sent, `"stream_options":{"include_obfuscation":false,"include_usage":true}`) {
		t.Errorf("the other options were lost: %s", sent)
	}
	got = w.ask(chat.OpenAI, "", fmt.Sprintf(body, `,"stream_options":{"include_usage":true}`), true)
	if !strings.Contains(got.body, `"prompt_tokens"`) {
		t.Errorf("the client asked for the usage: %s", got.body)
	}
}

func TestRefusesWhatCannotBeTranslated(t *testing.T) {
	w := newWorld(t, func(c obj) { c["routes"].(obj)["ab"].(obj)["may_drop"] = []string{"top_k"} })
	body := `{"model":%q,"max_tokens":5,"messages":[{"role":"user","content":"x"}],%s}`
	got := w.ask(chat.Anthropic, "", fmt.Sprintf(body, "only-b", `"top_k":3`), false)
	if got.status != 400 || !strings.Contains(got.fault, "top_k") {
		t.Errorf("got %+v", got)
	}
	// The first model can do it, so a broken first model is where it matters.
	w.a.Plan = always(fake.Plan{Status: 500})
	got = w.ask(chat.Anthropic, "", fmt.Sprintf(body, "ab", `"top_k":3`), false)
	if got.status != 200 || got.header.Get("Switchyard-Notes") != "left out: top_k" {
		t.Errorf("got %+v", got)
	}
}

// TestNoClientSeesAMixture injects every kind of fault at random and checks what
// clients see: a whole answer from one attempt, or an error that says so. It
// also checks the books against what the providers reported.
func TestNoClientSeesAMixture(t *testing.T) {
	const clients, each = 8, 60
	w := newWorld(t, func(c obj) {
		r := c["routes"].(obj)["abc"].(obj)
		r["start_timeout"], r["idle_timeout"], r["answer_timeout"], r["hedge_after"], r["max_attempts"] = "60ms", "60ms", "120ms", "25ms", 4
		for _, u := range c["upstreams"].(obj) {
			u.(obj)["breaker"] = obj{"open_for": "20ms", "fail_percent": 80}
		}
	})
	var mu sync.Mutex
	rng := rand.New(rand.NewPCG(3, 4))
	faults := map[string]int{}
	plan := func(int64, map[string]any) fake.Plan {
		mu.Lock()
		defer mu.Unlock()
		p, name := fake.Plan{Piece: 1 + rng.IntN(200)}, "none"
		switch rng.IntN(14) {
		case 0:
			p.Status, name = 500, "500"
		case 1:
			p.Status, p.Header, name = 429, map[string]string{"Retry-After-Ms": "15"}, "429"
		case 2:
			p.Status, p.Body, name = 503, "<html>down</html>", "503"
		case 3:
			p.Hang, name = true, "hangs"
		case 4:
			p.CutAfter, name = -1, "cut at once"
		case 5, 6:
			p.CutAfter, name = 1+rng.IntN(15), "cut"
		case 7:
			p.ErrorAfter, name = -1, "error at once"
		case 8:
			p.ErrorAfter, name = 1+rng.IntN(15), "error in the stream"
		case 9:
			p.Reset, name = true, "reset"
		case 10:
			p.Delay, name = time.Duration(10+rng.IntN(40))*time.Millisecond, "slow"
		}
		faults[name]++
		return p
	}
	w.a.Plan, w.b.Plan, w.c.Plan = plan, plan, plan

	var good, late, refused atomic.Int64
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			for j := range each {
				f, stream := both[(i+j)%2], j%4 != 0
				got := w.ask(f, "abc", "", stream)
				switch {
				case got.done && got.fault == "":
					good.Add(1)
					sound(t, got.text, 12)
				case got.status == 200:
					// The stream broke off after it had begun. The client has the first
					// part of one answer, and then an error.
					late.Add(1)
					sound(t, got.text, -1)
					if !stream || got.fault == "" {
						t.Errorf("no answer and no error: %+v", got)
					}
				default:
					refused.Add(1)
					if got.fault == "" || got.text != "" {
						t.Errorf("got %+v", got)
					}
				}
			}
		})
	}
	wg.Wait()
	w.settle()
	t.Logf("%d good, %d broken off, %d refused, faults %v", good.Load(), late.Load(), refused.Load(), faults)
	if good.Load() < clients*each/4 || late.Load() == 0 {
		t.Error("the mixture of faults does not test much")
	}

	var booked money.Amount
	kinds := map[string]int{}
	for _, r := range w.h.Recent(10_000, func(*history.Item) bool { return true }) {
		var sum money.Amount
		won := 0
		for _, a := range r.Attempts {
			sum += a.Cost
			kinds[a.Kind+" "+string(a.Outcome)]++
			if a.Outcome == history.OK {
				won++
				if a.Usage.Output != 12 || a.Estimated {
					t.Errorf("%s: a complete answer has the usage %+v", r.ID, a.Usage)
				}
			}
			if a.Outcome == history.Running || a.Cost > a.Reserved {
				t.Errorf("%s: attempt %+v", r.ID, a)
			}
		}
		if sum != r.Cost || (won == 1) != (r.Outcome == history.OK) || won > 1 {
			t.Errorf("%s: %d won, cost %d, sum of attempts %d, outcome %s", r.ID, won, r.Cost, sum, r.Outcome)
		}
		booked += r.Cost
	}
	t.Logf("attempts: %v", kinds)
	if kinds["hedge ok"] == 0 || kinds["first superseded"]+kinds["failover superseded"] == 0 {
		t.Error("no hedge was ever useful")
	}
	if spent := w.spent(); spent != booked {
		t.Errorf("the ledger says %s, the records %s", spent, booked)
	}
	// Providers bill what they reported. The books must not show less.
	reported := money.Amount(1000*(w.a.Input.Load()+w.b.Input.Load()+w.c.Input.Load()) + 10_000*(w.a.Output.Load()+w.b.Output.Load()+w.c.Output.Load()))
	if booked < reported {
		t.Errorf("booked %s, but the providers count %s", booked, reported)
	}
}

// An upstream can open a stream and fail before it has said anything. Nothing of
// that may reach the client, and another attempt is still possible.
func TestFailsAfterTheStreamWasOpened(t *testing.T) {
	for name, p := range map[string]fake.Plan{"error": {ErrorAfter: 1}, "cut": {CutAfter: 1}, "silence": {Pace: time.Hour}} {
		for _, f := range both {
			w := newWorld(t, func(c obj) { c["routes"].(obj)["ab"].(obj)["start_timeout"] = "100ms" })
			w.a.Plan = always(p)
			got := w.ask(f, "ab", "", true)
			if !got.done || !strings.HasPrefix(got.text, "b-") || strings.Contains(got.body, "real-a") {
				t.Errorf("%s, %s: %+v", name, f, got)
			}
			if o := outcomes(w.last()); o != "first ma failed, failover mb ok" {
				t.Errorf("%s, %s: %s", name, f, o)
			}
		}
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	w := newWorld(t, nil)
	var times []time.Time
	var mu sync.Mutex
	w.a.Plan = func(n int64, _ map[string]any) fake.Plan {
		mu.Lock()
		defer mu.Unlock()
		times = append(times, time.Now())
		if n == 1 {
			return fake.Plan{Status: 429, Header: map[string]string{"Retry-After": "1"}}
		}
		return fake.Plan{}
	}
	if got := w.ask(chat.Anthropic, "only-a", "", true); !got.done {
		t.Fatalf("got %+v", got)
	}
	if d := times[1].Sub(times[0]); d < time.Second {
		t.Errorf("asked again after %v", d)
	}

	// If the pause is too long to keep the client waiting, he gets the number.
	w.a.Plan = always(fake.Plan{Status: 429, Header: map[string]string{"Retry-After": "120"}})
	begin := time.Now()
	got := w.ask(chat.Anthropic, "only-a", "", false)
	if got.status != 429 || got.header.Get("Retry-After") == "" || time.Since(begin) > time.Second {
		t.Errorf("got %+v after %v", got, time.Since(begin))
	}
	// And other requests leave the model alone for that time.
	calls := w.a.Calls.Load()
	got = w.ask(chat.OpenAI, "ab", "", false)
	if got.status != 200 || w.a.Calls.Load() != calls || outcomes(w.last()) != "first ma skipped, failover mb ok" {
		t.Errorf("got %+v, %s", got, outcomes(w.last()))
	}
}

func TestBreakerLeavesTheUpstreamAlone(t *testing.T) {
	w := newWorld(t, func(c obj) {
		c["upstreams"].(obj)["a"].(obj)["breaker"] = obj{"min_requests": 3, "open_for": "300ms"}
	})
	w.a.Plan = always(fake.Plan{Status: 500})
	for range 20 {
		if got := w.ask(chat.Anthropic, "ab", "", true); !got.done {
			t.Fatalf("got %+v", got)
		}
	}
	if n := w.a.Calls.Load(); n != 3 {
		t.Errorf("%d calls to the broken upstream", n)
	}
	w.a.Plan = nil
	time.Sleep(350 * time.Millisecond)
	got := w.ask(chat.Anthropic, "ab", "", true)
	if !strings.HasPrefix(got.text, "a-") || got.header.Get("Switchyard-Model") != "ma" {
		t.Errorf("the upstream is back, but the answer is %q", got.text)
	}
}

func TestHedge(t *testing.T) {
	w := newWorld(t, func(c obj) { c["routes"].(obj)["ab"].(obj)["hedge_after"] = "30ms" })
	w.a.Plan = always(fake.Plan{Delay: 5 * time.Second})
	begin := time.Now()
	got := w.ask(chat.Anthropic, "ab", "", true)
	if d := time.Since(begin); !got.done || d > time.Second {
		t.Fatalf("got %+v after %v", got, d)
	}
	r := w.last()
	if outcomes(r) != "first ma superseded, hedge mb ok" {
		t.Errorf("got %s", outcomes(r))
	}
	if a := r.Attempts[0]; a.Cost != a.Reserved || !a.Estimated {
		t.Errorf("nobody knows what the slow one cost, so it has to count in full: %+v", a)
	}
	for i := 0; w.a.Dropped.Load() == 0; i++ {
		if i == 200 {
			t.Fatal("the slow attempt was not cancelled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The parallel attempt can fail for reasons that say nothing about the first one.
func TestHedgeThatIsRefusedDoesNoHarm(t *testing.T) {
	w := newWorld(t, func(c obj) { c["routes"].(obj)["ab"].(obj)["hedge_after"] = "20ms" })
	w.a.Plan = always(fake.Plan{Delay: 150 * time.Millisecond})
	w.b.Plan = always(fake.Plan{Status: 400})
	if got := w.ask(chat.Anthropic, "ab", "", true); !got.done || !strings.HasPrefix(got.text, "a-") {
		t.Errorf("got %+v", got)
	}
	if o := outcomes(w.last()); o != "first ma ok, hedge mb failed" {
		t.Errorf("got %s", o)
	}
}

func TestClientGoesAway(t *testing.T) {
	for _, mode := range []string{"reserve", "estimate"} {
		w := newWorld(t, func(c obj) { c["unknown_cost"] = mode })
		w.a.Plan = always(fake.Plan{Words: 1000, Pace: 5 * time.Millisecond})
		ctx, cancel := context.WithCancel(context.Background())
		resp, err := w.send(ctx, chat.Anthropic, "only-a", `{"model":"only-a","max_tokens":1000,"stream":true,"messages":[{"role":"user","content":"x"}]}`, true)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadFull(resp.Body, make([]byte, 1000))
		cancel()
		resp.Body.Close()
		r := w.last()
		if r.Outcome != history.Canceled || r.Status != 499 {
			t.Errorf("%s: %+v", mode, r)
		}
		for i := 0; w.a.Dropped.Load() == 0; i++ {
			if i == 200 {
				t.Fatalf("%s: the upstream is still sending", mode)
			}
			time.Sleep(10 * time.Millisecond)
		}
		a := r.Attempts[0]
		in := a.Usage.Input
		if in == 0 || !a.Estimated {
			t.Fatalf("%s: the size of the prompt is known from the first event: %+v", mode, a)
		}
		// 1000 words are possible and a few have been sent.
		full := money.Amount(in*1000 + 1000*10_000)
		if mode == "reserve" && a.Cost != full || mode == "estimate" && (a.Cost >= full/2 || a.Cost <= money.Amount(in*1000)) {
			t.Errorf("%s: booked %d, the most is %d", mode, a.Cost, full)
		}
	}
}

// A client that stops reading must stop the upstream, not fill the memory.
func TestSlowClientHoldsTheUpstreamBack(t *testing.T) {
	old := writeTimeout
	writeTimeout = 300 * time.Millisecond
	defer func() { writeTimeout = old }()
	w := newWorld(t, nil)
	const size = 200 << 20
	var pushed atomic.Int64
	up := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(rw, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"x\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		line := []byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + strings.Repeat("x", 10_000) + "\"}}\n\n")
		for pushed.Load() < size {
			n, err := rw.Write(line)
			if err != nil {
				return
			}
			pushed.Add(int64(n))
		}
	})
	w.servers[0].Config.Handler = up
	resp, err := w.send(context.Background(), chat.Anthropic, "only-a", "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(150 * time.Millisecond) // reads nothing
	if n := pushed.Load(); n > 40<<20 {
		t.Errorf("the upstream could send %d MB to a client that does not read", n>>20)
	}
	r := w.last() // The write times out, and the place becomes free.
	if r.Outcome != history.Canceled {
		t.Errorf("got %+v", r)
	}
}

// TestBudgetHoldsOverHTTP lets many clients run into a hard limit at once and
// adds up what the providers say they delivered.
func TestBudgetHoldsOverHTTP(t *testing.T) {
	const hard = 30_000_000 // three cents
	w := newWorld(t, func(c obj) {
		c["budgets"] = obj{"all": obj{"window": "month", "hard": "0.03", "soft": "0.01"}}
	})
	var wg sync.WaitGroup
	var ok, denied, warned atomic.Int64
	for i := range 40 {
		wg.Go(func() {
			for j := range 15 {
				got := w.ask(both[i%2], "ab", "", j%2 == 0)
				switch got.status {
				case 200:
					ok.Add(1)
					if got.header.Get("Switchyard-Budget") != "" {
						warned.Add(1)
					}
				case 429:
					denied.Add(1)
					if !strings.Contains(got.fault, `budget "all"`) || got.header.Get("X-Should-Retry") != "false" {
						t.Errorf("got %+v", got)
					}
				default:
					t.Errorf("got %+v", got)
				}
			}
		})
	}
	wg.Wait()
	in := w.a.Input.Load() + w.b.Input.Load()
	out := w.a.Output.Load() + w.b.Output.Load()
	real := money.Amount(in*1000 + out*10_000)
	t.Logf("%d answered, %d with a warning, %d denied, %s of 0.03 dollars spent", ok.Load(), warned.Load(), denied.Load(), real)
	if real > hard || real != w.spent() {
		t.Errorf("spent %s, booked %s", real, w.spent())
	}
	if real < hard/2 || denied.Load() == 0 || warned.Load() == 0 {
		t.Error("the limit was never reached")
	}
}

func TestUnpricedFeatures(t *testing.T) {
	body := `{"model":"only-a","max_tokens":5,"messages":[{"role":"user","content":"x"}],"tools":[{"type":"web_search_20260318","name":"web_search"}]}`
	w := newWorld(t, nil)
	if got := w.ask(chat.Anthropic, "", body, false); got.status != 400 || !strings.Contains(got.fault, "web_search_20260318") || w.a.Calls.Load() != 0 {
		t.Errorf("got %+v", got)
	}
	w = newWorld(t, func(c obj) { c["teams"].(obj)["red"].(obj)["allow_unpriced"] = true })
	if got := w.ask(chat.Anthropic, "", body, false); got.status != 200 {
		t.Errorf("got %+v", got)
	}
}

func TestCache(t *testing.T) {
	w := newWorld(t, func(c obj) {
		c["teams"].(obj)["red"].(obj)["cache"] = obj{"ttl": "1h"}
		c["teams"].(obj)["blue"].(obj)["cache"] = obj{"ttl": "1h"}
	})
	w.a.Plan = always(fake.Plan{Delay: 50 * time.Millisecond})
	body := `{"model":"only-a","max_tokens":50,"temperature":0,"stream":true,"messages":[{"role":"user","content":"x"}]}`
	var wg sync.WaitGroup
	texts := make([]answer, 10)
	for i := range texts {
		wg.Go(func() { texts[i] = w.ask(chat.Anthropic, "", body, true) })
	}
	wg.Wait()
	for _, got := range texts {
		if !got.done || got.text != texts[0].text {
			t.Errorf("got %+v", got)
		}
	}
	if n := w.a.Calls.Load(); n != 1 {
		t.Errorf("%d calls for the same question", n)
	}
	cost := w.spent()
	got := w.ask(chat.Anthropic, "", body, true)
	if got.header.Get("Switchyard-Cache") != "hit" || got.body != texts[0].body || w.spent() != cost {
		t.Errorf("got %+v", got)
	}

	for name, ask := range map[string]func() answer{
		"another team": func() answer { return w.ask(chat.Anthropic, "", body, true, "Authorization", "Bearer "+w.blue) },
		"the other API": func() answer {
			w.ask(chat.Anthropic, "", body, true, "Anthropic-Version", "")
			return w.ask(chat.OpenAI, "", body, true)
		},
		"another version":  func() answer { return w.ask(chat.Anthropic, "", body, true, "Anthropic-Version", "2026-10-21") },
		"another question": func() answer { return w.ask(chat.Anthropic, "", strings.Replace(body, `"x"`, `"y"`, 1), true) },
		"skip":             func() answer { return w.ask(chat.Anthropic, "", body, true, "Switchyard-Cache", "skip") },
		"not deterministic": func() answer {
			return w.ask(chat.Anthropic, "", strings.Replace(body, `"temperature":0`, `"temperature":1`, 1), true)
		},
	} {
		if got := ask(); got.header.Get("Switchyard-Cache") == "hit" || !got.done {
			t.Errorf("%s: %+v", name, got.header)
		}
	}
	// Newer models take no temperature. A header says the same.
	plain := strings.Replace(body, `"temperature":0,`, "", 1)
	w.ask(chat.Anthropic, "", plain, true, "Switchyard-Cache", "use")
	if got := w.ask(chat.Anthropic, "", plain, true, "Switchyard-Cache", "use"); got.header.Get("Switchyard-Cache") != "hit" {
		t.Errorf("got %+v", got.header)
	}
	// An answer that broke off must not be kept.
	w.a.Plan = always(fake.Plan{CutAfter: 5})
	other := strings.Replace(body, `"x"`, `"z"`, 1)
	w.ask(chat.Anthropic, "", other, true)
	w.a.Plan = nil
	if got := w.ask(chat.Anthropic, "", other, true); got.header.Get("Switchyard-Cache") != "miss" || !got.done {
		t.Errorf("got %+v", got)
	}
}

func TestReloadKeepsRunningRequests(t *testing.T) {
	w := newWorld(t, nil)
	w.a.Plan = always(fake.Plan{Pace: 20 * time.Millisecond})
	resp, err := w.send(context.Background(), chat.OpenAI, "only-a", "", true)
	if err != nil {
		t.Fatal(err)
	}
	w.conf["routes"] = obj{"new": obj{"try": []string{"mb"}}}
	w.conf["budgets"] = obj{"all": obj{"window": "day", "hard": 5}}
	w.conf["keys"].(obj)["blue-1"].(obj)["disabled"] = true
	w.g.Configure(w.parse())
	if got := w.ask(chat.OpenAI, "new", "", false); got.status != 200 {
		t.Errorf("the new route: %+v", got)
	}
	if got := w.ask(chat.OpenAI, "only-a", "", false); got.status != 404 {
		t.Errorf("the old route: %+v", got)
	}
	if got := w.ask(chat.OpenAI, "new", "", false, "Authorization", "Bearer "+w.blue); got.status != 401 {
		t.Errorf("the disabled key: %+v", got)
	}
	if got := readAnswer(chat.OpenAI, resp); !got.done || got.fault != "" {
		t.Errorf("the running request: %+v", got)
	}
	var sum money.Amount
	w.settle()
	for _, r := range w.h.Recent(10, func(*history.Item) bool { return true }) {
		sum += r.Cost
	}
	if w.spent() != sum {
		t.Errorf("the new budget knows of %s, spent were %s", w.spent(), sum)
	}
}

func TestLimitsOverHTTP(t *testing.T) {
	w := newWorld(t, func(c obj) { c["keys"].(obj)["red-1"].(obj)["requests_per_minute"] = 2 })
	w.ask(chat.OpenAI, "only-b", "", false)
	w.ask(chat.OpenAI, "only-b", "", false)
	got := w.ask(chat.OpenAI, "only-b", "", false)
	if got.status != 429 || got.header.Get("Retry-After") != "30" || !strings.Contains(got.fault, "2 requests per minute") {
		t.Errorf("got %+v", got)
	}
	if got := w.ask(chat.OpenAI, "only-b", "", false, "Authorization", "Bearer "+w.blue); got.status != 200 {
		t.Errorf("the other team: %+v", got)
	}
}

func TestKeys(t *testing.T) {
	w := newWorld(t, func(c obj) { c["teams"].(obj)["red"].(obj)["routes"] = []string{"only-b"} })
	for _, token := range []string{"", "x", "sy_", w.key + "x", strings.Replace(w.key, "red-1", "blue-1", 1), w.key[:len(w.key)-6], secret} {
		if got := w.ask(chat.OpenAI, "only-b", "", false, "Authorization", "Bearer "+token); got.status != 401 {
			t.Errorf("%q: %+v", token, got)
		}
	}
	if got := w.ask(chat.OpenAI, "only-b", "", false, "Authorization", "", "X-Api-Key", w.key); got.status != 200 {
		t.Errorf("got %+v", got)
	}
	if got := w.ask(chat.OpenAI, "only-a", "", false); got.status != 404 {
		t.Errorf("a route of other teams: %+v", got)
	}
	if n := w.a.Calls.Load(); n != 0 {
		t.Errorf("%d calls went through", n)
	}
}

// If the provider rejects the key of Switchyard, the client must not think that
// it is about his own, and must not get to see it.
func TestProviderKeyStaysInside(t *testing.T) {
	w := newWorld(t, nil)
	w.a.Plan = always(fake.Plan{Status: 401, Body: `{"type":"error","error":{"type":"authentication_error","message":"bad key ` + secret + `"}}`})
	got := w.ask(chat.Anthropic, "only-a", "", false)
	if got.status != 500 || strings.Contains(got.body, secret) || !strings.Contains(got.fault, "key of Switchyard") {
		t.Errorf("got %+v", got)
	}
	w.a.Plan = always(fake.Plan{Status: 302, Header: map[string]string{"Location": w.servers[2].URL}})
	if got := w.ask(chat.Anthropic, "only-a", "", false); got.status != 500 || w.c.Calls.Load() != 0 {
		t.Errorf("the key was carried to another address: %+v", got)
	}
}

func TestOriginalErrorForTheSameFormat(t *testing.T) {
	w := newWorld(t, nil)
	body := `{"type":"error","error":{"type":"invalid_request_error","message":"no","details":{"x":1}}}`
	w.a.Plan = always(fake.Plan{Status: 400, Body: body})
	if got := w.ask(chat.Anthropic, "ab", "", true); got.status != 400 || got.body != body || w.b.Calls.Load() != 0 {
		t.Errorf("got %+v", got)
	}
	if got := w.ask(chat.OpenAI, "ab", "", true); got.status != 400 || got.fault != "no" {
		t.Errorf("got %+v", got)
	}
}

func TestContentIsStoredOnlyOnRequest(t *testing.T) {
	const private = "my secret plan, write to ann@example.org"
	for _, store := range []bool{false, true} {
		w := newWorld(t, func(c obj) { c["teams"].(obj)["red"].(obj)["store_content"] = store })
		w.a.Plan = always(fake.Plan{Text: "sure, bob@example.org knows"})
		for _, stream := range []bool{false, true} {
			w.ask(chat.OpenAI, "only-a", private, stream)
			r := w.last()
			if !store {
				if r.Content != nil {
					t.Errorf("stored %+v", r.Content)
				}
				continue
			}
			if r.Content == nil || !strings.Contains(r.Content.Request, "my secret plan, write to [email removed]") || !strings.Contains(r.Content.Response, "sure, [email removed] knows") {
				t.Errorf("stored %+v", r.Content)
			}
		}
		files, _ := filepath.Glob(filepath.Join(w.dir, "*.log"))
		for _, f := range files {
			b, _ := os.ReadFile(f)
			if bytes.Contains(b, []byte("example.org")) || bytes.Contains(b, []byte("secret plan")) != store {
				t.Errorf("store %v: the journal has %s", store, b)
			}
		}
	}
}

func TestModelsAndTokenCount(t *testing.T) {
	w := newWorld(t, nil)
	get := func(anthropic bool) obj {
		req, _ := http.NewRequest("GET", w.url+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+w.key)
		if anthropic {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		resp, err := w.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m obj
		if err := json.UnmarshalRead(resp.Body, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := get(true); m["first_id"] != "ab" || m["has_more"] != false {
		t.Errorf("got %v", m)
	}
	if m := get(false); m["object"] != "list" || len(m["data"].([]any)) != 4 {
		t.Errorf("got %v", m)
	}

	req, _ := http.NewRequest("POST", w.url+"/v1/messages/count_tokens", strings.NewReader(`{"model":"ab","messages":[]}`))
	req.Header.Set("X-Api-Key", w.key)
	resp, err := w.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if string(b) != `{"input_tokens":8}` || !strings.Contains(string(*w.a.LastBody.Load()), "real-a") {
		t.Errorf("got %s", b)
	}
	if resp, _ := w.client.Get(w.url + "/v1/embeddings"); resp.StatusCode != 404 {
		t.Errorf("got %d", resp.StatusCode)
	}
}
