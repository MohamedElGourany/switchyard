//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
)

// These tests run the real program in a process of its own.

func TestMain(m *testing.M) {
	if os.Getenv("SWITCHYARD_TEST_AS_PROGRAM") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

type program struct {
	t    *testing.T
	cmd  *exec.Cmd
	url  string
	dir  string
	key  string
	errs *safeBuffer
	done chan error
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const adminToken = "an-admin-token-for-tests"

func writeConfig(t *testing.T, dir, upstream, route string, hard string) (key string) {
	t.Helper()
	key, hash := gateway.NewKey("app", bytes.Repeat([]byte{9}, 32))
	b, _ := json.Marshal(object{
		"listen": "127.0.0.1:0", "data_dir": filepath.Join(dir, "data"),
		"upstreams": object{"u": object{"format": "anthropic", "base_url": upstream, "key_env": "TEST_PROVIDER_KEY"}},
		"models": object{"m": object{"upstream": "u", "model": "m", "context_tokens": 100_000, "max_output_tokens": 1000,
			"price": object{"input": 1, "cache_read": 1, "cache_write_short": 1, "cache_write_long": 1, "output": 10}}},
		"routes":  object{route: object{"try": []string{"m"}}},
		"teams":   object{"t": object{}},
		"keys":    object{"app": object{"team": "t", "hash": hash}},
		"budgets": object{"b": object{"window": "month", "hard": hard}},
	})
	if err := os.WriteFile(filepath.Join(dir, "switchyard.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}

func run(t *testing.T, dir, key string) *program {
	t.Helper()
	p := &program{t: t, dir: dir, key: key, errs: &safeBuffer{}, done: make(chan error, 1)}
	p.cmd = exec.Command(os.Args[0], "serve", "-config", filepath.Join(dir, "switchyard.json"))
	p.cmd.Env = append(os.Environ(), "SWITCHYARD_TEST_AS_PROGRAM=1", "TEST_PROVIDER_KEY=provider-key-123", tokenVariable+"="+adminToken)
	p.cmd.Stdout, p.cmd.Stderr = p.errs, p.errs
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- p.cmd.Wait() }()
	t.Cleanup(func() { p.cmd.Process.Kill() })
	for range 500 {
		if m := regexp.MustCompile(`listens on (http://\S+),`).FindStringSubmatch(p.errs.String()); m != nil {
			p.url = m[1]
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the server does not start:\n%s", p.errs)
	return nil
}

func (p *program) ask(route string, stream bool) (*http.Response, error) {
	body := fmt.Sprintf(`{"model":%q,"max_tokens":500,"stream":%v,"messages":[{"role":"user","content":"hello"}]}`, route, stream)
	req, _ := http.NewRequest("POST", p.url+"/v1/messages", strings.NewReader(body))
	req.Header.Set("X-Api-Key", p.key)
	return http.DefaultClient.Do(req)
}

func (p *program) spent() float64 {
	p.t.Helper()
	req, _ := http.NewRequest("GET", p.url+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var v float64
	m := regexp.MustCompile(`switchyard_budget_dollars\{budget="b",what="spent"\} (\S+)`).FindSubmatch(b)
	if m == nil {
		p.t.Fatalf("no budget in\n%s", b)
	}
	fmt.Sscan(string(m[1]), &v)
	return v
}

func (p *program) wait() error {
	p.t.Helper()
	select {
	case err := <-p.done:
		return err
	case <-time.After(15 * time.Second):
		p.t.Fatalf("the program does not end:\n%s", p.errs)
		return nil
	}
}

func upstream(t *testing.T, plan func(int64, map[string]any) fake.Plan) (*fake.Server, string) {
	s := &fake.Server{Name: "u", Format: chat.Anthropic, Key: "provider-key-123", Plan: plan}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv.URL
}

// The process is killed while requests are running. The next one must know what
// has been spent, and count what was running with the most it could cost.
func TestKill(t *testing.T) {
	_, url := upstream(t, func(n int64, _ map[string]any) fake.Plan {
		if n > 5 {
			return fake.Plan{Pace: time.Second}
		}
		return fake.Plan{}
	})
	dir := t.TempDir()
	key := writeConfig(t, dir, url, "r", "0.05")
	p := run(t, dir, key)
	for range 5 {
		resp, err := p.ask("r", false)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(resp, err)
		}
		resp.Body.Close()
	}
	before := 0.0
	for range 100 { // The record is written after the answer.
		if v := p.spent(); v == before && v > 0 {
			break
		} else {
			before = v
		}
		time.Sleep(20 * time.Millisecond)
	}
	for range 3 {
		resp, err := p.ask("r", true) // returns when the stream has begun
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(resp, err)
		}
		defer resp.Body.Close()
	}
	p.cmd.Process.Signal(syscall.SIGKILL)
	p.wait()

	p = run(t, dir, key)
	// Each running request could have cost 500 tokens at ten millionths, and its prompt.
	if v := p.spent(); v < before+3*0.005 || v > before+3*0.007 {
		t.Errorf("spent %v, before the crash it was %v", v, before)
	}
	if !strings.Contains(p.errs.String(), "interrupted_requests=3") {
		t.Errorf("the log says:\n%s", p.errs)
	}
	if strings.Contains(p.errs.String(), "provider-key-123") || strings.Contains(p.errs.String(), adminToken) {
		t.Error("the log has a secret")
	}
}

// SIGTERM lets a running stream end and refuses new connections. SIGHUP reads
// the configuration, and keeps the old one if the new one is wrong.
func TestSignals(t *testing.T) {
	_, url := upstream(t, func(int64, map[string]any) fake.Plan { return fake.Plan{Pace: 60 * time.Millisecond} })
	dir := t.TempDir()
	key := writeConfig(t, dir, url, "old", "5")
	p := run(t, dir, key)

	os.WriteFile(filepath.Join(dir, "switchyard.json"), []byte("{"), 0o600)
	p.cmd.Process.Signal(syscall.SIGHUP)
	waitFor(t, func() bool { return strings.Contains(p.errs.String(), "old configuration stays") })
	resp, err := p.ask("old", true)
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	writeConfig(t, dir, url, "new", "5")
	p.cmd.Process.Signal(syscall.SIGHUP)
	waitFor(t, func() bool { return strings.Contains(p.errs.String(), "configuration loaded") })
	if resp, err := p.ask("old", false); err != nil || resp.StatusCode != 404 {
		t.Errorf("the old route: %v, %v", resp, err)
	}

	p.cmd.Process.Signal(syscall.SIGTERM)
	b, err := io.ReadAll(resp.Body)
	if err != nil || !strings.Contains(string(b), "message_stop") {
		t.Errorf("the running stream was cut: %v\n%s", err, b)
	}
	if err := p.wait(); err != nil {
		t.Errorf("ended with %v:\n%s", err, p.errs)
	}
	if _, err := p.ask("new", false); err == nil {
		t.Error("the server is still there")
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("it does not happen")
}

func TestDemoAndCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	call := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, os.Args[0], args...)
		cmd.Env = append(os.Environ(), "SWITCHYARD_TEST_AS_PROGRAM=1")
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	if out, err := call("demo", "-port", "0", "-seconds", "3"); err != nil || !strings.Contains(out, "No client saw an error") {
		t.Errorf("demo: %v\n%s", err, out)
	}
	if out, err := call("key", "-team", "t", "-name", "n"); err != nil || !regexp.MustCompile(`(?m)^  sy_[\w-]{43}_n$`).MatchString(out) {
		t.Errorf("key: %v\n%s", err, out)
	}
	if out, err := call("check", "-config", "../../switchyard.example.json", "-without-provider-keys"); err != nil || !strings.Contains(out, "is fine") {
		t.Errorf("check: %v\n%s", err, out)
	}
	if out, err := call("bench", "-time", "50ms", "-clients", "2"); err != nil || strings.Count(out, "\n| ") != 7 {
		t.Errorf("bench: %v\n%s", err, out)
	}
	for _, args := range [][]string{{}, {"dance"}, {"serve", "-config", "none.json"}, {"journal", "none"}, {"check", "extra"}, {"key"}} {
		if out, err := call(args...); err == nil {
			t.Errorf("%v succeeds: %s", args, out)
		}
	}
}
