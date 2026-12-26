package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	crand "crypto/rand"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
)

type object = map[string]any

// provider is a pretended provider with a listener of its own.
type provider struct {
	*fake.Server
	url  string
	http *http.Server
}

func startProvider(name string, format chat.Format) (*provider, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &provider{Server: &fake.Server{Name: name, Format: format, Key: "not-a-real-key"}, url: "http://" + l.Addr().String()}
	p.http = &http.Server{Handler: p.Server, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
	go p.http.Serve(l)
	return p, nil
}

// app is a pretended application.
type app struct {
	team, name string
	format     chat.Format
	model      string
	every      time.Duration
	stream     bool
	repeat     bool // sends the same few questions, so that the cache has work
	key        string
}

func demo(args []string, out, errs io.Writer) error {
	f := flags("demo", errs)
	port := f.Int("port", 9500, "where the dashboard listens")
	seconds := f.Int("seconds", 0, "stop after this time. 0 runs until Ctrl-C")
	if err := parse(f, args); err != nil {
		return err
	}
	a, err := startProvider("fake-anthropic", chat.Anthropic)
	if err != nil {
		return err
	}
	defer a.http.Close()
	b, err := startProvider("fake-openai", chat.OpenAI)
	if err != nil {
		return err
	}
	defer b.http.Close()

	var broken atomic.Bool
	speak := func(slow time.Duration) fake.Plan {
		return fake.Plan{Delay: slow/2 + rand.N(slow), Pace: 12 * time.Millisecond, Words: 15 + rand.IntN(60)}
	}
	a.Plan = func(int64, map[string]any) fake.Plan {
		if !broken.Load() {
			return speak(250 * time.Millisecond)
		}
		switch rand.IntN(4) {
		case 0:
			return fake.Plan{Hang: true}
		case 1:
			return fake.Plan{ErrorAfter: -1}
		}
		return fake.Plan{Status: 529, Delay: 80 * time.Millisecond}
	}
	b.Plan = func(int64, map[string]any) fake.Plan { return speak(400 * time.Millisecond) }

	apps := []*app{
		{team: "support", name: "support-chat", format: chat.Anthropic, model: "claude", every: 260 * time.Millisecond, stream: true},
		{team: "search", name: "search-answers", format: chat.OpenAI, model: "claude", every: 330 * time.Millisecond, stream: true},
		{team: "search", name: "search-titles", format: chat.OpenAI, model: "gpt", every: 700 * time.Millisecond, repeat: true},
		{team: "nightly", name: "nightly-reports", format: chat.Anthropic, model: "gpt", every: 450 * time.Millisecond},
	}
	dir, err := os.MkdirTemp("", "switchyard-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	conf, err := demoConfig(apps, a.url, b.url, dir, *port)
	if err != nil {
		return err
	}
	token := crand.Text()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := newServer(conf, token, log, func(old *config.Config) (*config.Config, error) { return old, nil })
	if err != nil {
		return err
	}

	fmt.Fprintf(out, `Two pretended providers are running, and three teams send them requests.
No real provider is called, and all prices are invented.

  Dashboard   http://%s/admin/#%s

After 15 seconds fake-anthropic breaks for 20 seconds. Watch what the clients notice.

`, s.addr, token)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*seconds)*time.Second)
		defer cancel()
	}
	t := &traffic{url: "http://" + s.addr, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 100}}}
	var wg sync.WaitGroup
	for _, ap := range apps {
		wg.Go(func() { t.run(ctx, ap, &wg) })
	}
	begin := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	was := ""
	for running := true; running; {
		select {
		case <-tick.C:
		case err := <-s.failed:
			return err
		case <-ctx.Done():
			running = false
		}
		second := int(time.Since(begin).Seconds())
		// 15 seconds of peace, 20 of trouble, and so on once a minute.
		broken.Store(second%60 >= 15 && second%60 < 35)
		state := "works"
		if broken.Load() {
			state = "is broken"
		}
		if state != was || second%5 == 0 || !running {
			fmt.Fprintf(out, "%4ds  fake-anthropic %-9s  breaker %-9s  %4d answered, %d of them rescued, %d by the cache, %d over budget, %d failed\n",
				second, state, s.gateway.Upstreams()[0].State, t.ok.Load(), t.rescued.Load(), t.cached.Load(), t.budget.Load(), t.failed.Load())
			was = state
		}
	}
	wg.Wait()
	last, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.close(last); err != nil {
		return err
	}
	if n := t.failed.Load(); n > 0 {
		return fmt.Errorf("%d clients saw an error", n)
	}
	fmt.Fprintln(out, "\nNo client saw an error of a provider.")
	return nil
}

func demoConfig(apps []*app, urlA, urlB, dir string, port int) (*config.Config, error) {
	keys := object{}
	for _, ap := range apps {
		secret := make([]byte, 32)
		crand.Read(secret)
		key, hash := gateway.NewKey(ap.name, secret)
		ap.key = key
		keys[ap.name] = object{"team": ap.team, "hash": hash}
	}
	b, err := json.Marshal(object{
		"listen":   fmt.Sprintf("127.0.0.1:%d", port),
		"data_dir": filepath.Join(dir, "data"),
		"upstreams": object{
			"fake-anthropic": object{"format": "anthropic", "base_url": urlA, "key_env": "K", "max_concurrent": 12, "breaker": object{"open_for": "3s", "max_open_for": "5s"}},
			"fake-openai":    object{"format": "openai", "base_url": urlB + "/v1", "key_env": "K", "max_concurrent": 16},
		},
		"models": object{
			"claude-fake": object{"upstream": "fake-anthropic", "model": "claude-fake-1", "context_tokens": 100_000, "max_output_tokens": 4000,
				"price": object{"input": 3, "cache_read": 0.3, "cache_write_short": 3.75, "cache_write_long": 6, "output": 15}},
			"gpt-fake": object{"upstream": "fake-openai", "model": "gpt-fake-1", "context_tokens": 100_000, "max_output_tokens": 4000,
				"price": object{"input": 2, "cache_read": 0.2, "cache_write_short": 2.5, "cache_write_long": 5, "output": 10}},
		},
		"routes": object{
			"claude": object{"try": []string{"claude-fake", "gpt-fake"}, "start_timeout": "1500ms", "answer_timeout": "4s", "hedge_after": "1s"},
			"gpt":    object{"try": []string{"gpt-fake"}},
		},
		"teams": object{"support": object{"weight": 2}, "search": object{"cache": object{"ttl": "20s"}}, "nightly": object{}},
		"keys":  keys,
		"budgets": object{
			"everything": object{"window": "month", "soft": 8, "hard": 10},
			"nightly":    object{"team": "nightly", "window": "day", "soft": 0.03, "hard": 0.06},
		},
	})
	if err != nil {
		return nil, err
	}
	return config.Parse(b, func(string) string { return "not-a-real-key" })
}

// traffic counts what the pretended applications experience.
type traffic struct {
	url    string
	client *http.Client

	ok, rescued, cached, budget, failed atomic.Int64
}

func (t *traffic) run(ctx context.Context, ap *app, wg *sync.WaitGroup) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(ap.every/2 + rand.N(ap.every)):
		}
		wg.Go(func() { t.ask(ap) })
	}
}

var questions = []string{
	"Where is my order?", "How do I change my address?", "Summarize the last week.", "Which trains run on Sunday?",
	"Write a friendly reminder.", "Compare the two offers.", "What does this error mean?",
}

func (t *traffic) ask(ap *app) {
	question := questions[rand.IntN(len(questions))]
	if !ap.repeat {
		question = fmt.Sprintf("%s (%d)", question, rand.IntN(1_000_000))
	}
	body, _ := json.Marshal(object{
		"model": ap.model, "max_tokens": 300, "stream": ap.stream, "temperature": map[bool]float64{true: 0, false: 1}[ap.repeat],
		"messages": []object{{"role": "user", "content": question}},
	})
	path := "/v1/chat/completions"
	if ap.format == chat.Anthropic {
		path = "/v1/messages"
	}
	req, err := http.NewRequest(http.MethodPost, t.url+path, strings.NewReader(string(body)))
	if err != nil {
		t.failed.Add(1)
		return
	}
	req.Header.Set("Authorization", "Bearer "+ap.key)
	if ap.format == chat.Anthropic {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	resp, err := t.client.Do(req)
	if err != nil {
		t.failed.Add(1)
		return
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests && strings.Contains(string(answer), "budget"):
		t.budget.Add(1)
	case err != nil || resp.StatusCode != http.StatusOK || strings.Contains(string(answer), `"error"`):
		t.failed.Add(1)
	default:
		t.ok.Add(1)
		if h := resp.Header.Get("Switchyard-Cache"); h == "hit" || h == "shared" {
			t.cached.Add(1)
		} else if ap.model == "claude" && resp.Header.Get("Switchyard-Model") != "claude-fake" {
			t.rescued.Add(1)
		}
	}
}
