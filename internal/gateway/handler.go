package gateway

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/MohamedElGourany/switchyard/internal/cache"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/codec"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/inspect"
)

// writeTimeout is how long a client may take to accept one piece. A client that
// stops reading holds a place at the upstream that others need.
var writeTimeout = 30 * time.Second

func (g *Gateway) messages(w http.ResponseWriter, r *http.Request) { g.serve(w, r, chat.Anthropic) }

func (g *Gateway) completions(w http.ResponseWriter, r *http.Request) { g.serve(w, r, chat.OpenAI) }

// formatOf guesses the format of clients at paths that both APIs have.
func formatOf(r *http.Request) chat.Format {
	if r.Header.Get("Anthropic-Version") != "" || strings.HasPrefix(r.URL.Path, "/v1/messages") {
		return chat.Anthropic
	}
	return chat.OpenAI
}

func (g *Gateway) unknown(w http.ResponseWriter, r *http.Request) {
	reply{w: w, format: formatOf(r)}.fault(chat.Faultf(chat.NotFound,
		"Switchyard has no %s %s. It offers POST /v1/messages, POST /v1/messages/count_tokens, POST /v1/chat/completions and GET /v1/models", r.Method, r.URL.Path))
}

// reply writes to one client.
type reply struct {
	w      http.ResponseWriter
	format chat.Format
	id     string
}

func (p reply) headers() {
	if p.id != "" {
		p.w.Header().Set("Switchyard-Request-Id", p.id)
		// The names under which the official SDKs look for it.
		if p.format == chat.Anthropic {
			p.w.Header().Set("Request-Id", p.id)
		} else {
			p.w.Header().Set("X-Request-Id", p.id)
		}
	}
}

func (p reply) fault(f *chat.Fault) int {
	status, body := codec.EncodeFault(p.format, f, p.id)
	p.raw(status, body, f)
	return status
}

func (p reply) raw(status int, body []byte, f *chat.Fault) {
	p.headers()
	h := p.w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if f.RetryAfter > 0 {
		h.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(f.RetryAfter.Seconds())), 10))
	}
	if f.Final {
		h.Set("X-Should-Retry", "false")
	}
	p.w.WriteHeader(status)
	p.w.Write(body)
}

// sent is what a client got.
type sent struct {
	outcome      history.Outcome
	status       int
	message      string
	first, total int64
	whole        []byte // of an answer in one piece
}

// admit does what comes before every request: who is it, and is the body sound?
func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, format chat.Format) (*call, bool) {
	begin := time.Now()
	p := reply{w: w, format: format, id: "sy-" + uuid.New().String()}
	st := g.state.Load()
	refuse := func(why string, f *chat.Fault) (*call, bool) {
		g.m.rejected.Add(1, why)
		p.fault(f)
		return nil, false
	}
	key, team := st.authenticate(r)
	if key == nil {
		return refuse("key", chat.Faultf(chat.Auth, "this key is not known to Switchyard"))
	}
	if enc := r.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return refuse("body", chat.Faultf(chat.Invalid, "a body with Content-Encoding %s is not accepted", enc))
	}
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(begin.Add(time.Minute))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, st.conf.MaxBodyMB<<20))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			return refuse("body", chat.Faultf(chat.TooLarge, "the request is larger than %d MB", st.conf.MaxBodyMB))
		}
		return refuse("body", chat.Faultf(chat.Invalid, "the request could not be read"))
	}
	rc.SetReadDeadline(time.Time{})
	info, err := inspect.Request(format, body)
	if err != nil {
		return refuse("body", chat.Faultf(chat.Invalid, "%v", err))
	}
	route := st.conf.Routes[info.Model]
	if route == nil || len(team.Routes) > 0 && !slices.Contains(team.Routes, info.Model) {
		return refuse("model", chat.Faultf(chat.NotFound, "there is no model %q for team %s", info.Model, team.Name))
	}
	c := &call{
		g: g, st: st, key: key, team: team, route: route, format: format, header: r.Header, body: body, info: info, begin: begin,
		rec: history.Request{ID: p.id, Time: begin, Team: team.Name, Key: key.Name, Route: route.Name, Format: format, Stream: info.Stream, Outcome: history.Running},
	}
	if r.URL.Query().Get("beta") == "true" {
		c.query = "beta=true" // The only one that the Messages API knows.
	}
	return c, true
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, format chat.Format) {
	c, ok := g.admit(w, r, format)
	if !ok {
		return
	}
	g.pending.Add(1)
	g.mu.Lock()
	g.live[c.rec.ID] = c
	g.mu.Unlock()
	out := c.serve(reply{w: w, format: format, id: c.rec.ID}, r)
	out.total = time.Since(c.begin).Microseconds()
	go func() {
		defer g.pending.Done()
		c.finish(out)
	}()
}

func (c *call) serve(p reply, r *http.Request) sent {
	refuse := func(f *chat.Fault) sent {
		return sent{outcome: history.Refused, status: p.fault(f), message: f.Message}
	}
	if len(c.info.Unpriced) > 0 && !c.team.AllowUnpriced && c.g.ledger.Hard(c.team.Name, c.key.Name) {
		return refuse(chat.Faultf(chat.Invalid, "%s cannot be used under a hard budget, because its cost has no bound that is known in advance. "+
			"The team can be configured with allow_unpriced", strings.Join(c.info.Unpriced, ", ")))
	}
	ticket, refused := c.g.limiter.Admit(time.Now(), c.info.Estimate(), "key "+c.key.Name, "team "+c.team.Name)
	if refused != nil {
		f := chat.Faultf(chat.RateLimit, "%s may send %s", refused.User, refused.Limit)
		f.RetryAfter = refused.Wait
		return refuse(f)
	}
	c.ticket = ticket

	var lead *cache.Lead
	if use, limits := c.cacheable(); use {
		entry, waited, l, err := c.g.cache.Get(r.Context(), c.team.Name, c.cacheKey(), limits)
		if err != nil {
			return sent{outcome: history.Canceled, status: 499, message: errClient.Error()}
		}
		if entry != nil {
			how := "hit"
			if waited {
				how = "shared"
			}
			c.update(func(r *history.Request) { r.Cache, r.Model = how, entry.Model })
			return c.replay(p, entry, how)
		}
		lead = l
		defer lead.Finish(nil) // unless it was finished with an answer
	}

	a, f := c.answer(r.Context())
	if f != nil {
		out := sent{outcome: f.outcome, message: f.fault.Message}
		switch {
		case f.outcome == history.Canceled:
			out.status = 499
		case f.body != nil && f.format == c.format:
			// The client knows the errors of its API. Let it see the original.
			p.raw(f.status, f.body, f.fault)
			out.status = f.status
		default:
			out.status = p.fault(f.fault)
		}
		return out
	}
	defer c.attempts.Done()
	return c.relay(p, r, a, lead)
}

// cacheable reports whether the answer to this request may be used again. The
// team must want it, and the request must say that a repeated answer is as good
// as a new one: by a temperature of 0, or by a header.
func (c *call) cacheable() (bool, cache.Limits) {
	conf := c.team.Cache
	if conf == nil || !c.info.Zero && c.header.Get("Switchyard-Cache") != "use" || c.header.Get("Switchyard-Cache") == "skip" {
		return false, cache.Limits{}
	}
	return true, cache.Limits{TTL: conf.TTL.D(), MaxBytes: conf.MaxMB << 20}
}

func (c *call) cacheKey() cache.Key {
	return cache.KeyOf([]byte(c.format), []byte(strings.Join(c.route.Try, " ")), []byte(strings.Join(c.route.MayDrop, " ")), []byte(c.query),
		[]byte(c.header.Get("Anthropic-Version")), []byte(strings.Join(c.header.Values("Anthropic-Beta"), ",")), c.body)
}

func (c *call) replay(p reply, e *cache.Entry, how string) sent {
	p.headers()
	h := p.w.Header()
	h.Set("Content-Type", e.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(e.Body)))
	h.Set("Switchyard-Cache", how)
	h.Set("Switchyard-Model", e.Model)
	rc := http.NewResponseController(p.w)
	rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	out := sent{outcome: history.OK, status: 200, first: time.Since(c.begin).Microseconds()}
	if _, err := p.w.Write(e.Body); err != nil {
		return sent{outcome: history.Canceled, status: 499, message: errClient.Error()}
	}
	return out
}

// relay sends the answer of the winner to the client, and ends the attempt.
func (c *call) relay(p reply, r *http.Request, a *attempt, lead *cache.Lead) sent {
	p.headers()
	h := p.w.Header()
	h.Set("Content-Type", a.kind)
	h.Set("Switchyard-Model", a.model.Name)
	c.mu.Lock()
	calls := 0
	for _, a := range c.rec.Attempts {
		if a.Sent > 0 {
			calls++
		}
	}
	h.Set("Switchyard-Attempts", strconv.Itoa(calls))
	c.rec.Notes = a.notes
	if len(c.soft) > 0 {
		h.Set("Switchyard-Budget", "soft limit passed: "+strings.Join(c.soft, ", "))
	}
	c.mu.Unlock()
	if len(a.notes) > 0 {
		h.Set("Switchyard-Notes", strings.Join(a.notes, "; "))
	}
	if lead != nil {
		h.Set("Switchyard-Cache", "miss")
	}

	out := sent{outcome: history.OK, status: 200}
	var copied []byte // for the cache
	rc := http.NewResponseController(p.w)
	write := func(flush bool) error {
		if len(a.out) == 0 && !flush {
			return nil
		}
		// A client that does not read blocks this write, and with it the reading from
		// the upstream. Nothing piles up in memory.
		rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := p.w.Write(a.out)
		if err == nil && flush {
			err = rc.Flush()
		}
		if out.first == 0 {
			out.first = time.Since(c.begin).Microseconds()
			c.update(func(r *history.Request) {
				r.First = out.first
				r.Attempts[a.index].First = out.first
			})
		}
		if lead != nil {
			copied = append(copied, a.out...)
			if int64(len(copied)) > c.team.Cache.MaxMB<<20 {
				lead.Finish(nil)
				lead, copied = nil, nil
			}
		}
		a.out = a.out[:0]
		return err
	}
	gone := func() sent {
		a.end(history.Canceled, errClient.Error())
		out.outcome, out.status, out.message = history.Canceled, 499, errClient.Error()
		return out
	}

	if !c.info.Stream {
		h.Set("Content-Length", strconv.Itoa(len(a.out)))
		out.whole = bytes.Clone(a.out)
		if err := write(false); err != nil {
			// The answer was complete, so its cost is known.
			return gone()
		}
		a.end(history.OK, "")
		c.store(lead, a, copied)
		return out
	}

	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // nginx would hold the stream back
	for done := a.dec.Complete(); ; {
		if done || !a.reader.Buffered() {
			if err := write(true); err != nil {
				return gone()
			}
		}
		if done {
			break
		}
		var f *failure
		a.clock.Reset(c.route.IdleTimeout.D())
		_, done, f = a.step()
		a.clock.Stop()
		if f == nil {
			continue
		}
		if f.outcome == history.Canceled || r.Context().Err() != nil {
			return gone()
		}
		// It is too late for another attempt: the client has half of this answer.
		// The error says so, in the way that the SDKs understand.
		a.fail = f
		a.end(history.Failed, f.fault.Message)
		a.out, _ = codec.NewStreamEncoder(c.format, 0, false).Encode(a.out, chat.Event{Kind: chat.EventFault, Fault: f.fault})
		write(true)
		out.outcome, out.message = history.Failed, f.fault.Message
		return out
	}
	a.end(history.OK, "")
	c.store(lead, a, copied)
	return out
}

func (c *call) store(lead *cache.Lead, a *attempt, body []byte) {
	if lead != nil {
		lead.Finish(&cache.Entry{ContentType: a.kind, Body: body, Usage: a.usage, Model: a.model.Name})
	}
}

// countTokens passes the question on to the first Anthropic model of the route.
// It is free, so it needs no budget.
func (g *Gateway) countTokens(w http.ResponseWriter, r *http.Request) {
	c, ok := g.admit(w, r, chat.Anthropic)
	if !ok {
		return
	}
	p := reply{w: w, format: chat.Anthropic, id: c.rec.ID}
	ticket, refused := g.limiter.Admit(time.Now(), 0, "key "+c.key.Name, "team "+c.team.Name)
	if refused != nil {
		f := chat.Faultf(chat.RateLimit, "%s may send %s", refused.User, refused.Limit)
		f.RetryAfter = refused.Wait
		p.fault(f)
		return
	}
	defer ticket.Done(0)
	var model *config.Model
	for _, name := range c.route.Try {
		if m := c.st.conf.Models[name]; c.st.conf.Upstreams[m.Upstream].Format == chat.Anthropic {
			model = m
			break
		}
	}
	if model == nil {
		p.fault(chat.Faultf(chat.NotFound, "no model of the route %s can count tokens", c.route.Name))
		return
	}
	conf := c.st.conf.Upstreams[model.Upstream]
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	name, _ := json.Marshal(model.Model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, conf.URL+"/count_tokens", bytes.NewReader(c.info.Rewrite(inspect.Edit{Name: "model", Value: name})))
	if err != nil {
		p.fault(chat.Faultf(chat.Internal, "%v", err))
		return
	}
	g.dress(req, conf, c.header, true)
	resp, err := g.client.Do(req)
	if err != nil {
		p.fault(chat.Faultf(chat.Internal, "%s: %v", conf.Name, err))
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxError))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		p.fault(chat.Faultf(chat.Internal, "%s did not count the tokens (status %d)", conf.Name, resp.StatusCode))
		return
	}
	p.raw(resp.StatusCode, body, &chat.Fault{RetryAfter: retryAfter(resp.Header, time.Now())})
}

// models lists the routes in the format of the client.
func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	p := reply{w: w, format: formatOf(r)}
	st := g.state.Load()
	key, team := st.authenticate(r)
	if key == nil {
		g.m.rejected.Add(1, "key")
		p.fault(chat.Faultf(chat.Auth, "this key is not known to Switchyard"))
		return
	}
	names := []string{}
	for name := range st.conf.Routes {
		if len(team.Routes) == 0 || slices.Contains(team.Routes, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var body []byte
	if p.format == chat.Anthropic {
		type model struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Display string `json:"display_name"`
			Created string `json:"created_at"`
		}
		list := struct {
			Data    []model `json:"data"`
			HasMore bool    `json:"has_more"`
			First   *string `json:"first_id"`
			Last    *string `json:"last_id"`
		}{Data: []model{}}
		for _, n := range names {
			list.Data = append(list.Data, model{"model", n, n, "1970-01-01T00:00:00Z"})
		}
		if len(names) > 0 {
			list.First, list.Last = &names[0], &names[len(names)-1]
		}
		body, _ = json.Marshal(list)
	} else {
		type model struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Created int64  `json:"created"`
			Owner   string `json:"owned_by"`
		}
		list := struct {
			Object string  `json:"object"`
			Data   []model `json:"data"`
		}{"list", []model{}}
		for _, n := range names {
			list.Data = append(list.Data, model{n, "model", 0, "switchyard"})
		}
		body, _ = json.Marshal(list)
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, "%s", body)
}
