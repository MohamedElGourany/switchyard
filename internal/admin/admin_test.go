package admin

import (
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/journal"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

const token = "a-token-for-this-test"

func newAdmin(t *testing.T) (*httptest.Server, *history.History) {
	t.Helper()
	conf, err := config.Parse([]byte(`{
		"upstreams": {"u": {"format": "openai", "base_url": "http://127.0.0.1:1"}},
		"models": {"m": {"upstream": "u", "model": "m", "context_tokens": 10, "max_output_tokens": 5,
			"price": {"input": 1, "cache_read": 1, "cache_write_short": 1, "cache_write_long": 1, "output": 1}}},
		"routes": {"r": {"try": ["m"]}}, "teams": {"t": {}}}`), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	l := budget.New(time.UTC, nil)
	h, _, err := history.Open(t.TempDir(), journal.Options{MaxSegment: 1 << 20, SyncEvery: time.Hour}, time.Hour, l)
	if err != nil {
		t.Fatal(err)
	}
	g := gateway.New(conf, l, h, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(New(token, g, h, l, func() error { return io.ErrUnexpectedEOF }))
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	return srv, h
}

func do(t *testing.T, method, url, body string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestNothingWithoutSigningIn(t *testing.T) {
	srv, h := newAdmin(t)
	h.Finish(&history.Request{ID: "private", Time: time.Now(), Team: "t", Outcome: history.OK})
	for _, path := range []string{"GET /admin/api/now", "GET /admin/api/overview", "GET /admin/api/requests", "GET /admin/api/requests/private", "POST /admin/api/reload", "GET /metrics"} {
		method, path, _ := strings.Cut(path, " ")
		for name, header := range map[string][]string{
			"nothing":        nil,
			"a wrong token":  {"Authorization", "Bearer " + token + "x"},
			"an empty token": {"Authorization", "Bearer "},
			"a wrong cookie": {"Cookie", "switchyard=" + token},
		} {
			if resp, body := do(t, method, srv.URL+path, "", header...); resp.StatusCode != 401 || strings.Contains(body, "private") {
				t.Errorf("%s with %s: %d %s", path, name, resp.StatusCode, body)
			}
		}
		if resp, _ := do(t, method, srv.URL+path, "", "Authorization", "Bearer "+token); resp.StatusCode == 401 {
			t.Errorf("%s with the token: %d", path, resp.StatusCode)
		}
	}
}

func TestSession(t *testing.T) {
	srv, _ := newAdmin(t)
	if resp, _ := do(t, "POST", srv.URL+"/admin/api/login", `{"token":"guess"}`); resp.StatusCode != 401 || resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("got %d %v", resp.StatusCode, resp.Header)
	}
	resp, _ := do(t, "POST", srv.URL+"/admin/api/login", `{"token":"`+token+`"}`)
	cookie := resp.Header.Get("Set-Cookie")
	if resp.StatusCode != 200 || !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Strict") || strings.Contains(cookie, token) {
		t.Fatalf("got %d %s", resp.StatusCode, cookie)
	}
	session, _, _ := strings.Cut(cookie, ";")
	if resp, _ := do(t, "GET", srv.URL+"/admin/api/now", "", "Cookie", session); resp.StatusCode != 200 {
		t.Errorf("with the session: %d", resp.StatusCode)
	}
	do(t, "POST", srv.URL+"/admin/api/logout", "", "Cookie", session)
	if resp, _ := do(t, "GET", srv.URL+"/admin/api/now", "", "Cookie", session); resp.StatusCode != 401 {
		t.Errorf("after signing out: %d", resp.StatusCode)
	}
}

func TestPageLoadsNothingFromElsewhere(t *testing.T) {
	srv, _ := newAdmin(t)
	for _, path := range []string{"", "app.js", "util.js", "yard.js", "charts.js", "detail.js", "style.css", "icon.svg", "barlow-400.woff2"} {
		resp, body := do(t, "GET", srv.URL+"/admin/"+path, "")
		if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: %d %v", path, resp.StatusCode, resp.Header)
		}
		body = strings.ReplaceAll(body, "http://www.w3.org/2000/svg", "")
		if !strings.HasSuffix(path, "woff2") && (strings.Contains(body, "http://") || strings.Contains(body, "https://") || strings.Contains(body, "innerHTML")) {
			t.Errorf("%s refers to another place or builds HTML from text", path)
		}
	}
	if resp, body := do(t, "GET", srv.URL+"/healthz", ""); resp.StatusCode != 200 || !strings.Contains(body, "ok") {
		t.Errorf("health: %d %s", resp.StatusCode, body)
	}
}

func TestSummarize(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 30, 0, time.UTC)
	at := func(ago time.Duration, team string, first, total int64, attempts ...history.Short) *history.Item {
		it := &history.Item{Time: now.Add(-ago), Team: team, Key: team + "-key", Outcome: history.OK, First: first, Total: total, Input: 10, Output: 1, Attempts: attempts}
		for _, a := range attempts {
			it.Cost += a.Cost
		}
		return it
	}
	ok := history.Short{Model: "m1", Upstream: "u1", Outcome: history.OK, Cost: 100}
	bad := history.Short{Model: "m2", Upstream: "u2", Outcome: history.Failed, Cost: 7}
	refused := at(time.Minute, "a", 0, 0)
	refused.Outcome = history.Refused
	cached := at(time.Minute, "b", 1, 1)
	cached.Cache = true
	d := summarize([]*history.Item{
		at(0, "a", 10, 100, ok), at(0, "a", 30, 300, ok), at(0, "b", 20, 200, bad, ok), refused, cached,
		at(2*time.Hour, "a", 1, 1, ok), // too old
	}, now, time.Hour, time.Minute)

	if len(d.Buckets) != 60 || d.Total.Requests != 5 || d.Total.OK != 4 || d.Total.Refused != 1 || d.Total.Rescued != 1 || d.Total.Cached != 1 || d.Total.Cost != 307 {
		t.Errorf("total %+v", d.Total)
	}
	last := d.Buckets[59]
	if last.First50 != 20 || last.First95 != 30 || last.Total50 != 200 || last.Requests != 3 {
		t.Errorf("last bucket %+v", last)
	}
	if b := d.Buckets[58]; b.Requests != 2 || b.First50 != 0 {
		t.Errorf("the cache must not make the providers look fast: %+v", b)
	}
	sum := map[string]money.Amount{}
	for _, dim := range []string{"team", "key", "model"} {
		for _, g := range d.By[dim] {
			var parts money.Amount
			for _, c := range g.Costs {
				parts += c
			}
			if parts != g.Cost {
				t.Errorf("%s %s: %d in the chart, %d in the table", dim, g.Name, parts, g.Cost)
			}
			sum[dim] += g.Cost
		}
		if sum[dim] != 307 {
			t.Errorf("by %s it is %d", dim, sum[dim])
		}
	}
	b, err := json.Marshal(d)
	if err != nil || !strings.Contains(string(b), `"requests":5`) {
		t.Errorf("%v: %s", err, b)
	}
}
