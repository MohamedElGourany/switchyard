package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/fake"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
)

// bench sends the same requests to a pretended provider directly and through
// Switchyard. Client, proxy and provider share one process and its processors,
// so the throughput is a lower bound and only the difference in latency at one
// client says something about the proxy alone.
func bench(args []string, out, errs io.Writer) error {
	f := flags("bench", errs)
	span := f.Duration("time", 5*time.Second, "how long to measure each line")
	list := f.String("clients", "1,16,64", "how many clients send at the same time")
	words := f.Int("words", 100, "length of each answer")
	if err := parse(f, args); err != nil {
		return err
	}
	p, err := startProvider("fake", chat.Anthropic)
	if err != nil {
		return err
	}
	defer p.http.Close()
	// An answer that takes no time to think of.
	text := strings.Repeat("word ", *words)
	p.Plan = func(int64, map[string]any) fake.Plan { return fake.Plan{Text: text} }

	dir, err := os.MkdirTemp("", "switchyard-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	key, hash := gateway.NewKey("bench", bytes.Repeat([]byte{7}, 32))
	price := object{"input": 3, "cache_read": 0.3, "cache_write_short": 3.75, "cache_write_long": 6, "output": 15}
	b, _ := json.Marshal(object{
		"listen": "127.0.0.1:0", "data_dir": dir,
		"upstreams": object{"fake": object{"format": "anthropic", "base_url": p.url, "key_env": "K", "max_concurrent": 1000}},
		"models":    object{"m": object{"upstream": "fake", "model": "m", "context_tokens": 100_000, "max_output_tokens": 4000, "price": price}},
		"routes":    object{"m": object{"try": []string{"m"}}},
		"teams":     object{"t": object{"requests_per_minute": 100_000_000, "tokens_per_minute": 1_000_000_000_000}},
		"keys":      object{"bench": object{"team": "t", "hash": hash}},
		"budgets":   object{"b": object{"window": "month", "hard": 1_000_000_000}},
	})
	conf, err := config.Parse(b, func(string) string { return "not-a-real-key" })
	if err != nil {
		return err
	}
	s, err := newServer(conf, "bench", slog.New(slog.DiscardHandler), nil)
	if err != nil {
		return err
	}
	defer s.close(context.Background())

	message := `{"model":"m","max_tokens":1000,"stream":%v,"messages":[{"role":"user","content":"` + strings.Repeat("a question ", 90) + `"}]}`
	stream, whole := fmt.Sprintf(message, true), fmt.Sprintf(message, false)
	cases := []struct {
		name, url, path, body, key string
		stream                     bool
	}{
		{"in one piece, direct", p.url, "/v1/messages", whole, "not-a-real-key", false},
		{"in one piece, through Switchyard", "http://" + s.addr, "/v1/messages", whole, key, false},
		{"streamed, direct", p.url, "/v1/messages", stream, "not-a-real-key", true},
		{"streamed, through Switchyard", "http://" + s.addr, "/v1/messages", stream, key, true},
		{"streamed, translated", "http://" + s.addr, "/v1/chat/completions", stream, key, true},
	}
	fmt.Fprintf(out, "%s %s/%s, %d processors, answers of %d words, %v per line\n\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), *words, *span)
	fmt.Fprintln(out, "| Answer | Clients | Requests/s | First byte, median | First byte, 99% | Complete, median | Complete, 99% |")
	fmt.Fprintln(out, "| --- | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, field := range strings.Split(*list, ",") {
		clients, err := strconv.Atoi(field)
		if err != nil || clients < 1 {
			return fmt.Errorf("%q is not a number of clients", field)
		}
		for _, c := range cases {
			first, total, err := load(c.url+c.path, c.body, c.key, c.stream, clients, *span)
			if err != nil {
				return fmt.Errorf("%s: %w", c.name, err)
			}
			at := func(v []time.Duration, p int) string {
				return fmt.Sprintf("%.2f ms", float64(v[(len(v)*p+99)/100-1].Microseconds())/1000)
			}
			fmt.Fprintf(out, "| %s | %d | %.0f | %s | %s | %s | %s |\n", c.name, clients, float64(len(total))/span.Seconds(),
				at(first, 50), at(first, 99), at(total, 50), at(total, 99))
		}
	}
	return nil
}

func load(url, body, key string, stream bool, clients int, span time.Duration) (first, total []time.Duration, err error) {
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: clients}}
	defer client.CloseIdleConnections()
	var mu sync.Mutex
	var wg sync.WaitGroup
	warm := time.Now().Add(span / 10)
	end := warm.Add(span)
	for range clients {
		wg.Go(func() {
			var f, t []time.Duration
			buf := make([]byte, 64<<10)
			for {
				begin := time.Now()
				if begin.After(end) {
					break
				}
				one, all, e := once(client, url, body, key, buf)
				if e != nil {
					mu.Lock()
					err = e
					mu.Unlock()
					return
				}
				if begin.After(warm) {
					f, t = append(f, one), append(t, all)
				}
			}
			mu.Lock()
			first, total = append(first, f...), append(total, t...)
			mu.Unlock()
		})
	}
	wg.Wait()
	if err == nil && len(total) == 0 {
		err = fmt.Errorf("no request was completed in %v", span)
	}
	slices.Sort(first)
	slices.Sort(total)
	return first, total, err
}

func once(client *http.Client, url, body, key string, buf []byte) (first, total time.Duration, err error) {
	begin := time.Now()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	size := 0
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 && size == 0 {
			first = time.Since(begin)
		}
		size += n
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, err
		}
	}
	if resp.StatusCode != http.StatusOK || size == 0 {
		return 0, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	return first, time.Since(begin), nil
}
