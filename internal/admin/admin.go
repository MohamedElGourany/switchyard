// Package admin serves the dashboard, its data and the metrics.
package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json/v2"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/history"
)

//go:embed web
var files embed.FS

// Admin is an http.Handler for everything that is not the API of a provider.
type Admin struct {
	token   [32]byte // hash of the admin token
	gateway *gateway.Gateway
	history *history.History
	ledger  *budget.Ledger
	reload  func() error
	mux     *http.ServeMux
	Closing func() bool // true while the server shuts down

	mu       sync.Mutex
	sessions map[[32]byte]time.Time // hash of the cookie, and when it ends
}

const (
	cookieName  = "switchyard"
	sessionTime = 12 * time.Hour
)

func New(token string, g *gateway.Gateway, h *history.History, l *budget.Ledger, reload func() error) *Admin {
	a := &Admin{token: sha256.Sum256([]byte(token)), gateway: g, history: h, ledger: l, reload: reload, sessions: map[[32]byte]time.Time{}}
	web, _ := fs.Sub(files, "web")
	static := http.FileServerFS(web)
	a.mux = http.NewServeMux()
	a.mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/admin/", http.StatusFound) })
	a.mux.HandleFunc("GET /healthz", a.health)
	a.mux.HandleFunc("GET /metrics", a.metrics)
	a.mux.Handle("GET /admin/", http.StripPrefix("/admin", static))
	a.mux.HandleFunc("POST /admin/api/login", a.login)
	a.mux.HandleFunc("POST /admin/api/logout", a.logout)
	a.mux.Handle("GET /admin/api/now", a.private(a.now))
	a.mux.Handle("GET /admin/api/overview", a.private(a.overview))
	a.mux.Handle("GET /admin/api/requests", a.private(a.requests))
	a.mux.Handle("GET /admin/api/requests/{id}", a.private(a.request))
	a.mux.Handle("POST /admin/api/reload", a.private(a.reloadConfig))
	return a
}

func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	a.mux.ServeHTTP(w, r)
}

func reply(w http.ResponseWriter, status int, v any) {
	var b bytes.Buffer
	if err := json.MarshalWrite(&b, v); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b.Bytes())
}

type problem struct {
	Error string `json:"error"`
}

// matches compares a token in constant time.
func (a *Admin) matches(token string) bool {
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], a.token[:]) == 1
}

// allowed accepts the token itself, for scripts, or the cookie of a session.
func (a *Admin) allowed(r *http.Request) bool {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return a.matches(token)
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	end, ok := a.sessions[sha256.Sum256([]byte(c.Value))]
	return ok && time.Now().Before(end)
}

func (a *Admin) private(f http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.allowed(r) {
			reply(w, http.StatusUnauthorized, problem{"sign in first"})
			return
		}
		f(w, r)
	})
}

func (a *Admin) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 4096), &in); err != nil || !a.matches(strings.TrimSpace(in.Token)) {
		reply(w, http.StatusUnauthorized, problem{"this is not the admin token"})
		return
	}
	value := rand.Text()
	now := time.Now()
	a.mu.Lock()
	for s, end := range a.sessions {
		if now.After(end) {
			delete(a.sessions, s)
		}
	}
	a.sessions[sha256.Sum256([]byte(value))] = now.Add(sessionTime)
	a.mu.Unlock()
	// Strict: other sites cannot make the browser use this session. The script
	// cannot read it either.
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/admin/", MaxAge: int(sessionTime.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	reply(w, http.StatusOK, struct{}{})
}

func (a *Admin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.mu.Lock()
		delete(a.sessions, sha256.Sum256([]byte(c.Value)))
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/admin/", MaxAge: -1})
	reply(w, http.StatusOK, struct{}{})
}

// health says whether requests should be sent here.
func (a *Admin) health(w http.ResponseWriter, r *http.Request) {
	switch {
	case a.Closing != nil && a.Closing():
		reply(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting down"})
	case a.history.Err() != nil:
		reply(w, http.StatusServiceUnavailable, map[string]string{"status": "the journal cannot be written"})
	default:
		reply(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

func (a *Admin) metrics(w http.ResponseWriter, r *http.Request) {
	if !a.gateway.Config().OpenMetrics && !a.allowed(r) {
		reply(w, http.StatusUnauthorized, problem{"send the admin token, or set open_metrics"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	a.gateway.Metrics.Write(w)
}

func (a *Admin) reloadConfig(w http.ResponseWriter, r *http.Request) {
	if err := a.reload(); err != nil {
		reply(w, http.StatusUnprocessableEntity, problem{err.Error()})
		return
	}
	reply(w, http.StatusOK, struct{}{})
}

// Maintain deletes what is too old, once a day.
func (a *Admin) Maintain(ctx context.Context, log func(error)) {
	tick := time.NewTicker(24 * time.Hour)
	defer tick.Stop()
	for {
		now := time.Now()
		if err := a.history.Expire(now); err != nil {
			log(err)
		}
		a.ledger.Forget(now.AddDate(0, 0, -32))
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}
