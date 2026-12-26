package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/journal"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

// world is a gateway in front of three pretended providers: a and c speak the
// Anthropic API, b speaks the other one. Prices are round numbers: every token
// that goes in costs a millionth of a dollar, and every one that comes out ten.
type world struct {
	t       *testing.T
	a, b, c *fake.Server
	g       *Gateway
	h       *history.History
	ledger  *budget.Ledger
	url     string
	key     string // of team red
	blue    string
	conf    map[string]any
	dir     string
	log     *lockedBuffer
	client  *http.Client
	servers []*httptest.Server
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type obj = map[string]any

const secret = "provider-secret-that-nobody-may-see"

func newWorld(t *testing.T, change func(conf obj)) *world {
	t.Helper()
	w := &world{t: t, dir: t.TempDir(), log: &lockedBuffer{}}
	serve := func(s *fake.Server) string {
		srv := httptest.NewUnstartedServer(s)
		srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
		srv.Start()
		w.servers = append(w.servers, srv)
		return srv.URL
	}
	w.a = &fake.Server{Name: "a", Format: chat.Anthropic, Key: secret}
	w.b = &fake.Server{Name: "b", Format: chat.OpenAI, Key: secret}
	w.c = &fake.Server{Name: "c", Format: chat.Anthropic, Key: secret}
	price := obj{"input": 1, "cache_read": 1, "cache_write_short": 1, "cache_write_long": 1, "output": 10}
	model := func(up string) obj {
		return obj{"upstream": up, "model": "real-" + up, "context_tokens": 100000, "max_output_tokens": 1000, "price": price}
	}
	var red, blue string
	w.key, red = NewKey("red-1", bytes.Repeat([]byte{1}, 32))
	w.blue, blue = NewKey("blue-1", bytes.Repeat([]byte{2}, 32))
	w.conf = obj{
		"upstreams": obj{
			"a": obj{"format": "anthropic", "base_url": serve(w.a), "key_env": "KEY"},
			"b": obj{"format": "openai", "base_url": serve(w.b) + "/v1", "key_env": "KEY"},
			"c": obj{"format": "anthropic", "base_url": serve(w.c), "key_env": "KEY"},
		},
		"models": obj{"ma": model("a"), "mb": model("b"), "mc": model("c")},
		"routes": obj{
			"only-a": obj{"try": []string{"ma"}}, "only-b": obj{"try": []string{"mb"}},
			"ab": obj{"try": []string{"ma", "mb"}}, "abc": obj{"try": []string{"ma", "mb", "mc"}},
		},
		"teams":   obj{"red": obj{}, "blue": obj{}},
		"keys":    obj{"red-1": obj{"team": "red", "hash": red}, "blue-1": obj{"team": "blue", "hash": blue}},
		"budgets": obj{"all": obj{"window": "month", "hard": 1000}},
	}
	if change != nil {
		change(w.conf)
	}
	conf := w.parse()
	w.ledger = budget.New(time.UTC, conf.Budgets)
	h, _, err := history.Open(w.dir, journal.Options{MaxSegment: 1 << 20, SyncEvery: time.Hour}, time.Hour, w.ledger)
	if err != nil {
		t.Fatal(err)
	}
	w.h = h
	w.g = New(conf, w.ledger, h, slog.New(slog.NewTextHandler(w.log, nil)))
	front := httptest.NewServer(w.g)
	w.url = front.URL
	w.client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 100}}
	t.Cleanup(func() {
		w.client.CloseIdleConnections()
		front.Close()
		w.settle()
		for _, u := range w.g.Upstreams() {
			if u.Used != 0 || u.Waiting != 0 {
				t.Errorf("%s: %d places are still taken, %d wait", u.Name, u.Used, u.Waiting)
			}
		}
		for _, b := range w.ledger.Status(time.Now()) {
			if b.Reserved != 0 {
				t.Errorf("budget %s: %d is still reserved", b.Name, b.Reserved)
			}
		}
		if n := len(w.g.Live()); n != 0 {
			t.Errorf("%d requests are still live", n)
		}
		if strings.Contains(w.log.String(), secret) {
			t.Error("the log contains the key of a provider")
		}
		w.g.client.CloseIdleConnections()
		for _, s := range w.servers {
			s.Close()
		}
		h.Close()
	})
	return w
}

func (w *world) parse() *config.Config {
	w.t.Helper()
	b, err := json.Marshal(w.conf)
	if err != nil {
		w.t.Fatal(err)
	}
	conf, err := config.Parse(b, func(string) string { return secret })
	if err != nil {
		w.t.Fatal(err)
	}
	return conf
}

// settle waits until all requests are written down.
func (w *world) settle() {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.g.Wait(ctx); err != nil {
		w.t.Fatal("requests do not end")
	}
}

func (w *world) spent() money.Amount {
	w.settle()
	for _, s := range w.ledger.Status(time.Now()) {
		if s.Name == "all" {
			return s.Spent
		}
	}
	return 0
}

type answer struct {
	status int
	header http.Header
	body   string
	text   string // what the model said
	done   bool   // the answer is complete
	fault  string // the error, if there is one
	usage  chat.Usage
}

// ask sends a request. body may be text for the only message, or a whole body.
func (w *world) ask(f chat.Format, model, body string, stream bool, header ...string) answer {
	w.t.Helper()
	resp, err := w.send(context.Background(), f, model, body, stream, header...)
	if err != nil {
		w.t.Error(err)
		return answer{}
	}
	return readAnswer(f, resp)
}

func (w *world) send(ctx context.Context, f chat.Format, model, body string, stream bool, header ...string) (*http.Response, error) {
	path := "/v1/messages"
	if f == chat.OpenAI {
		path = "/v1/chat/completions"
	}
	if !strings.HasPrefix(body, "{") {
		if body == "" {
			body = "hello"
		}
		body = fmt.Sprintf(`{"model":%q,"max_tokens":50,"stream":%v,"messages":[{"role":"user","content":%q}]}`, model, stream, body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+w.key)
	if f == chat.Anthropic {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return w.client.Do(req)
}

// readAnswer is a client of its own that shares no code with the gateway.
func readAnswer(f chat.Format, resp *http.Response) answer {
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	a := answer{status: resp.StatusCode, header: resp.Header, body: string(b)}
	if err != nil {
		a.fault = err.Error()
		return a
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var m struct {
			Content []struct{ Text string }
			Choices []struct{ Message struct{ Content string } }
			Error   *struct{ Message string }
		}
		if err := json.Unmarshal(b, &m, json.MatchCaseInsensitiveNames(true)); err != nil {
			a.fault = err.Error()
		}
		for _, c := range m.Content {
			a.text += c.Text
		}
		for _, c := range m.Choices {
			a.text += c.Message.Content
		}
		if m.Error != nil {
			a.fault = m.Error.Message
		}
		a.done = a.fault == "" && resp.StatusCode == 200
		return a
	}
	lines := bufio.NewScanner(bytes.NewReader(b))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		if a.done || a.fault != "" {
			a.fault = "something follows the end: " + data
			return a
		}
		if data == "[DONE]" {
			a.done = true
			continue
		}
		var m struct {
			Type    string
			Delta   struct{ Text string }
			Choices []struct {
				Delta        struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
			Error *struct{ Message string }
		}
		if err := json.Unmarshal([]byte(data), &m, json.MatchCaseInsensitiveNames(true)); err != nil {
			a.fault = err.Error()
			return a
		}
		if m.Error != nil {
			a.fault = m.Error.Message
		}
		a.text += m.Delta.Text
		for _, c := range m.Choices {
			a.text += c.Delta.Content
		}
		a.done = m.Type == "message_stop"
	}
	return a
}

// last returns the record of the request that arrived last. Records are written
// after the answer, so their own order can differ by a hair.
func (w *world) last() *history.Request {
	w.t.Helper()
	w.settle()
	list := w.h.Recent(50, func(*history.Item) bool { return true })
	if len(list) == 0 {
		w.t.Fatal("there is no record")
	}
	return slices.MaxFunc(list, func(a, b *history.Request) int { return a.Time.Compare(b.Time) })
}

func outcomes(r *history.Request) string {
	var s []string
	for _, a := range r.Attempts {
		s = append(s, a.Kind+" "+a.Model+" "+string(a.Outcome))
	}
	return strings.Join(s, ", ")
}
