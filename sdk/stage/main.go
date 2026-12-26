// Command stage runs Switchyard in front of two pretended providers, for the
// tests with the official SDKs. It prints one line of JSON and ends when its
// input is closed.
package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/journal"
)

type object = map[string]any

// plan lets a test ask for trouble in the text of its message.
func plan(_ int64, body map[string]any) fake.Plan {
	text := fmt.Sprint(body["messages"])
	switch {
	case strings.Contains(text, "break in the middle"):
		return fake.Plan{ErrorAfter: 6}
	case strings.Contains(text, "cut the line"):
		return fake.Plan{CutAfter: 6}
	case strings.Contains(text, "be busy"):
		return fake.Plan{Status: 429, Header: map[string]string{"Retry-After": "30"}}
	}
	return fake.Plan{Piece: 7}
}

func main() {
	quiet := func(s *fake.Server) string {
		srv := httptest.NewUnstartedServer(s)
		srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
		srv.Start()
		return srv.URL
	}
	a := quiet(&fake.Server{Name: "a", Format: chat.Anthropic, Key: "provider-key", Plan: plan})
	b := quiet(&fake.Server{Name: "b", Format: chat.OpenAI, Key: "provider-key", Plan: plan})
	key, hash := gateway.NewKey("sdk", bytes.Repeat([]byte{5}, 32))
	price := object{"input": 1, "cache_read": 1, "cache_write_short": 1, "cache_write_long": 1, "output": 1}
	model := func(upstream string) object {
		return object{"upstream": upstream, "model": "model-of-" + upstream, "context_tokens": 100_000, "max_output_tokens": 4000, "price": price}
	}
	raw, err := json.Marshal(object{
		"upstreams": object{
			"a": object{"format": "anthropic", "base_url": a, "key_env": "K"},
			"b": object{"format": "openai", "base_url": b + "/v1", "key_env": "K"},
		},
		"models": object{"ma": model("a"), "mb": model("b"), "busy": model("a")},
		"routes": object{"anthropic": object{"try": []string{"ma"}}, "openai": object{"try": []string{"mb"}}, "busy": object{"try": []string{"busy"}}},
		"teams":  object{"t": object{}},
		"keys":   object{"sdk": object{"team": "t", "hash": hash}},
	})
	if err != nil {
		log.Fatal(err)
	}
	conf, err := config.Parse(raw, func(string) string { return "provider-key" })
	if err != nil {
		log.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "switchyard-sdk-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ledger := budget.New(time.UTC, conf.Budgets)
	hist, _, err := history.Open(dir, journal.Options{MaxSegment: 1 << 20, SyncEvery: time.Second}, time.Hour, ledger)
	if err != nil {
		log.Fatal(err)
	}
	front := httptest.NewServer(http.Handler(gateway.New(conf, ledger, hist, slog.New(slog.NewTextHandler(os.Stderr, nil)))))
	line, _ := json.Marshal(map[string]string{"url": front.URL, "key": key}, json.Deterministic(true))
	fmt.Printf("%s\n", line)
	io.Copy(io.Discard, os.Stdin)
}
