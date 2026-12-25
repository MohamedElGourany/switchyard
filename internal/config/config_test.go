package config

import (
	"os"
	"strings"
	"testing"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

func env(name string) string { return "key-of-" + name }

func TestExampleIsValid(t *testing.T) {
	b, err := os.ReadFile("../../switchyard.example.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(b, env)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Upstreams["anthropic"].URL; got != "https://api.anthropic.com/v1/messages" {
		t.Errorf("anthropic is at %s", got)
	}
	if got := c.Upstreams["openai"].URL; got != "https://api.openai.com/v1/chat/completions" {
		t.Errorf("openai is at %s", got)
	}
}

const small = `{ // a comment with a " in it
	"upstreams": {"a": {"format": "anthropic", "base_url": "http://127.0.0.1:1//", "key_env": "K"}},
	"models": {"m": {"upstream": "a", "model": "real", "context_tokens": 1000, "max_output_tokens": 100,
		"price": {"input": 3, "cache_read": "0.30", "cache_write_short": 3.75, "cache_write_long": 6, "output": 15}}},
	"routes": {"r": {"try": ["m"]}},
	"teams": {"t": {}},
	"keys": {"k": {"team": "t", "hash": "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}},
	"budgets": {"b": {"team": "t", "window": "day", "soft": 1, "hard": "2.50"}}
}`

func TestCost(t *testing.T) {
	c, err := Parse([]byte(small), env)
	if err != nil {
		t.Fatal(err)
	}
	m := c.Models["m"]
	u := chat.Usage{Input: 1_000_000, CacheRead: 1_000_000, WriteShort: 1_000_000, WriteLong: 1_000_000, Output: 1_000_000}
	if got := m.Cost(u).String(); got != "28.05" {
		t.Errorf("cost %s", got)
	}
	if got := m.Cost(chat.Usage{CacheRead: 1}).String(); got != "0.0000003" {
		t.Errorf("one cached token costs %s", got)
	}
	if m.MostExpensiveInput() != 6_000_000 {
		t.Errorf("most expensive input %d", m.MostExpensiveInput())
	}
}

func TestMistakes(t *testing.T) {
	for _, tc := range []struct{ old, new, want string }{
		{`"window": "day"`, `"window": "week"`, `budgets.b.window`},
		{`"hard": "2.50"`, `"hard": 0.5`, "soft limit is above"},
		{`"soft": 1`, `"soft": 1e2`, "1e2"},
		{`"teams": {"t": {}}`, `"teams": {"t": {"request_per_minute": 5}}`, "request_per_minute"},
		{`"output": 15`, `"output": null`, "models.m.price"},
		{`http://127.0.0.1:1//`, `http://10.0.0.1`, "without encryption"},
		{`http://127.0.0.1:1//`, `ftp://x`, "not a plain"},
		{`"key_env": "K"`, `"key_env": "UNSET"`, "UNSET is not set"},
		{`"try": ["m"]`, `"try": ["m", "x"]`, `no model "x"`},
		{`"try": ["m"]`, `"try": ["m"], "may_drop": ["messages"]`, "part of the request"},
		{`sha256:e3`, `sha256:`, "64 hex digits"},
		{`"team": "t", "hash"`, `"team": "x", "hash"`, `no team "x"`},
		{`"context_tokens": 1000`, `"context_tokens": 10`, "context_tokens"},
		{`"routes"`, `"routes" x`, "line 5"},
		{`"budgets": {`, `"retain_days": 7, "budgets": {`, "at least 32"},
	} {
		if !strings.Contains(small, tc.old) {
			t.Fatalf("%q is not in the example", tc.old)
		}
		_, err := Parse([]byte(strings.Replace(small, tc.old, tc.new, 1)), func(name string) string {
			if name == "UNSET" {
				return ""
			}
			return "x"
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.new, err, tc.want)
		}
	}
}

func TestReportsAllMistakes(t *testing.T) {
	bad := strings.NewReplacer(`"day"`, `"week"`, `["m"]`, `["x"]`).Replace(small)
	_, err := Parse([]byte(bad), env)
	if err == nil || !strings.Contains(err.Error(), "week") && !strings.Contains(err.Error(), "window") || !strings.Contains(err.Error(), "routes.r") {
		t.Errorf("got %v", err)
	}
}
