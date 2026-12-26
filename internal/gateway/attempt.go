package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/anthropic"
	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/codec"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/inspect"
	"github.com/MohamedElGourany/switchyard/internal/limit"
	"github.com/MohamedElGourany/switchyard/internal/money"
	"github.com/MohamedElGourany/switchyard/internal/openai"
	"github.com/MohamedElGourany/switchyard/internal/sse"
)

const (
	maxEvent  = 32 << 20 // one event of a stream
	maxAnswer = 64 << 20 // an answer in one piece
	maxError  = 1 << 20
)

func encodeSecret(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// failure says why an attempt did not work, and what follows from it.
type failure struct {
	fault   *chat.Fault
	next    bool          // another attempt may do better
	again   bool          // also at the same model
	cool    time.Duration // the model asked for this much rest
	outcome history.Outcome
	detail  string // for the operator only

	// The answer of the upstream, for clients that speak the same format.
	status int
	body   []byte
	format chat.Format
}

func (f *failure) explain() string {
	if f.detail != "" {
		return f.fault.Message + ": " + f.detail
	}
	return f.fault.Message
}

func failed(kind chat.FaultKind, format string, args ...any) *failure {
	return &failure{fault: chat.Faultf(kind, format, args...), next: true, again: true, outcome: history.Failed}
}

// attempt is one try to get an answer from one model.
type attempt struct {
	c     *call
	index int // in the record
	model *config.Model
	up    *upstream

	ctx    context.Context
	cancel context.CancelCauseFunc
	clock  *time.Timer // cancels the attempt when it takes too long
	leave  func()
	tell   func(time.Time, limit.Result) // the breaker
	hold   *budget.Hold
	sent   atomic.Bool
	begun  atomic.Bool // the client has a part of the answer

	fail  *failure
	resp  *http.Response
	notes []string

	// out holds what the client has to get next.
	out      []byte
	kind     string // content type
	reader   *sse.Reader
	dec      codec.StreamDecoder
	enc      codec.StreamEncoder // nil if the stream is passed on as it is
	usage    chat.Usage
	complete bool  // the usage is that of the whole answer
	seen     int64 // bytes of text that arrived
}

// start does everything up to the point where the answer begins. The attempt
// then either has a failure and is over, or it is ready to be committed.
func (a *attempt) start() {
	if a.fail = a.begin(); a.fail != nil {
		a.end(a.fail.outcome, a.fail.explain())
	}
}

func (a *attempt) begin() *failure {
	c, conf := a.c, a.up.conf
	if cause := context.Cause(a.ctx); cause != nil {
		return interrupted(a.up.conf.Name, cause)
	}
	body, err := a.translate()
	if err != nil {
		f := failed(chat.Invalid, "%v", err)
		f.again, f.outcome = false, history.Refused
		return f
	}

	leave, err := a.up.gate.Enter(a.ctx, c.team.Name, c.team.Weight, conf.QueueTimeout.D())
	if errors.Is(err, limit.ErrQueueTimeout) {
		f := failed(chat.Overloaded, "no free place at %s within %v", conf.Name, conf.QueueTimeout.D())
		f.outcome, f.cool = history.Refused, time.Second
		return f
	}
	if err != nil {
		return interrupted(conf.Name, err)
	}
	a.leave = leave

	tell, retry := a.up.breaker.Allow(time.Now())
	if tell == nil {
		f := failed(chat.Overloaded, "%s keeps failing and is left alone for %v", conf.Name, retry.Round(100*time.Millisecond))
		f.outcome = history.Refused
		return f
	}
	a.tell = tell

	if f := a.reserve(); f != nil {
		return f
	}
	if f := a.send(body); f != nil {
		return f
	}
	if c.info.Stream {
		return a.openStream()
	}
	return a.readWhole()
}

// translate returns the body for the upstream.
func (a *attempt) translate() ([]byte, error) {
	c, to := a.c, a.up.conf.Format
	if to == c.format {
		name, _ := jsontext.AppendQuote(nil, a.model.Model)
		edits := []inspect.Edit{{Name: "model", Value: name}}
		if to == chat.OpenAI && c.info.Stream && !c.info.IncludeUsage {
			// Without it, the provider would not say what the answer cost. The extra
			// chunk is taken out again on the way back.
			edits = append(edits, inspect.Edit{Name: "stream_options", Value: c.info.WithUsage()})
		}
		if to == chat.OpenAI && c.info.MaxTokens == 0 && a.model.DefaultOutput < a.model.MaxOutput {
			limit := "max_completion_tokens"
			if a.up.conf.OldMaxTokens {
				limit = "max_tokens"
			}
			edits = append(edits, inspect.Edit{Name: limit, Value: strconv.AppendInt(nil, a.model.DefaultOutput, 10)})
			a.notes = append(a.notes, fmt.Sprintf("%s set to %d", limit, a.model.DefaultOutput))
		}
		return c.info.Rewrite(edits...), nil
	}
	if len(c.header.Values("Anthropic-Beta")) > 0 && !slices.Contains(c.route.MayDrop, "anthropic-beta") {
		return nil, &chat.Unsupported{Path: "anthropic-beta", Why: "beta features cannot be translated for an " + to.Title() + " model"}
	}
	body, notes, err := codec.Request(c.format, to, c.body, codec.Options{
		Model: a.model.Model, MaxTokens: a.model.DefaultOutput, MayDrop: c.route.MayDrop, OldMaxTokens: a.up.conf.OldMaxTokens,
	})
	a.notes = notes
	return body, err
}

// bound returns the most that this attempt can use.
func (a *attempt) bound() (input, output int64) {
	m := a.model
	return a.c.info.Bound(m.ContextTokens, m.MaxOutput, m.DefaultOutput, m.MaxImageTokens)
}

func (a *attempt) reserve() *failure {
	c := a.c
	input, output := a.bound()
	var worst money.Sum
	worst.Add(input, a.model.MostExpensiveInput())
	worst.Add(output, money.Price(*a.model.Price.Output))
	now := time.Now()
	hold, denied, soft := c.g.ledger.Reserve(now, budget.Scope{Team: c.team.Name, Key: c.key.Name, Model: a.model.Name}, worst.Total())
	if denied != nil {
		f := failed(chat.Budget, "the budget %q allows %s dollars per %s. %s are spent, %s are reserved by running requests, and this one could cost up to %s",
			denied.Budget, denied.Limit, denied.Window, denied.Spent, denied.Reserved, denied.Asked)
		f.outcome, f.again, f.fault.Final = history.Refused, false, true
		f.fault.RetryAfter = denied.Until.Sub(now)
		return f
	}
	a.hold = hold
	c.update(func(r *history.Request) { r.Attempts[a.index].Reserved = hold.Amount() })
	c.passedSoft(soft)

	rec := c.snapshot()
	if err := c.g.history.Begin(&rec, &rec.Attempts[a.index], now); err != nil {
		// Without the journal, a restart would forget this money.
		c.g.log.Error("cannot write the journal", "error", err)
		f := failed(chat.Overloaded, "Switchyard cannot write its journal and refuses to spend money that it could not account for")
		f.next = false
		return f
	}
	return nil
}

func (a *attempt) send(body []byte) *failure {
	c, conf := a.c, a.up.conf
	url := conf.URL
	same := conf.Format == c.format
	if same && c.query != "" {
		url += "?" + c.query
	}
	trace := &httptrace.ClientTrace{WroteHeaders: func() { a.sent.Store(true) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(a.ctx, trace), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return failed(chat.Internal, "%v", err)
	}
	c.g.dress(req, conf, c.header, same)
	if c.info.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	limit := c.route.AnswerTimeout
	if c.info.Stream {
		limit = c.route.StartTimeout
	}
	a.clock = time.AfterFunc(limit.D(), func() {
		if a.begun.Load() {
			a.cancel(errIdle)
		} else {
			a.cancel(errStart)
		}
	})
	now := time.Now()
	c.update(func(r *history.Request) { r.Attempts[a.index].Sent = now.Sub(c.begin).Microseconds() })

	resp, err := c.g.client.Do(req)
	if err != nil {
		return a.broken(err)
	}
	a.resp = resp
	c.update(func(r *history.Request) {
		rec := &r.Attempts[a.index]
		rec.Status = resp.StatusCode
		if rec.RequestID = resp.Header.Get("Request-Id"); rec.RequestID == "" {
			rec.RequestID = resp.Header.Get("X-Request-Id")
		}
		rec.RequestID = trim(rec.RequestID, 200)
	})
	if resp.StatusCode != http.StatusOK {
		return a.refused()
	}
	return nil
}

// dress sets the headers of a request to an upstream. Nothing is copied from the
// client but what belongs to the API: a client's cookies and addresses are none
// of the provider's business.
func (g *Gateway) dress(req *http.Request, conf *config.Upstream, client http.Header, same bool) {
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	h.Set("User-Agent", "switchyard")
	if conf.Format != chat.Anthropic {
		if conf.Key != "" {
			h.Set("Authorization", "Bearer "+conf.Key)
		}
		return
	}
	if conf.Key != "" {
		h.Set("X-Api-Key", conf.Key)
	}
	h.Set("Anthropic-Version", anthropic.Version)
	if same {
		if v := client.Get("Anthropic-Version"); v != "" {
			h.Set("Anthropic-Version", v)
		}
		for _, v := range client.Values("Anthropic-Beta") {
			h.Add("Anthropic-Beta", v)
		}
	}
}

// broken turns an error of the connection into a failure.
func (a *attempt) broken(err error) *failure {
	if cause := context.Cause(a.ctx); cause != nil {
		return interrupted(a.up.conf.Name, cause)
	}
	what := "could not be reached"
	if a.resp != nil {
		what = "broke the connection"
	}
	f := failed(chat.Internal, "%s %s", a.up.conf.Name, what)
	f.detail = err.Error() // It names addresses, which clients need not know.
	return f
}

// interrupted is for attempts that were ended from this side.
func interrupted(name string, cause error) *failure {
	switch {
	case errors.Is(cause, errStart):
		return failed(chat.Timeout, "%s did not answer in time", name)
	case errors.Is(cause, errIdle):
		return failed(chat.Timeout, "%s went silent in the middle of the answer", name)
	case errors.Is(cause, errSuperseded):
		return &failure{fault: chat.Faultf(chat.Internal, "%v", cause), outcome: history.Superseded}
	case errors.Is(cause, errDeadline):
		return &failure{fault: chat.Faultf(chat.Timeout, "no answer before the deadline of the route"), outcome: history.Failed}
	}
	return &failure{fault: chat.Faultf(chat.Internal, "%v", errClient), outcome: history.Canceled}
}

// refused reads an error answer.
func (a *attempt) refused() *failure {
	conf := a.up.conf
	status, h := a.resp.StatusCode, a.resp.Header
	body, _ := io.ReadAll(io.LimitReader(a.resp.Body, maxError))
	if conf.Key != "" {
		// Some servers repeat the key that they do not like.
		body = bytes.ReplaceAll(body, []byte(conf.Key), []byte("[key removed]"))
	}
	f := &failure{fault: codec.DecodeFault(conf.Format, status, body), outcome: history.Failed, status: status, body: body, format: conf.Format}
	f.cool = retryAfter(h, time.Now())
	switch {
	case status == 401 || status == 403:
		// This is about the key of Switchyard. The client must not think it is his.
		f.fault = chat.Faultf(chat.Internal, "%s refused the key of Switchyard: %s", conf.Name, f.fault.Message)
		f.next, f.body = true, nil
	case status == 402 || f.fault.Final:
		f.next, f.cool = true, max(f.cool, time.Minute)
	case status == 404:
		f.next, f.cool = true, max(f.cool, 10*time.Second)
	case status == 408 || status == 409 || status == 429 || status >= 500:
		f.next, f.again = true, h.Get("X-Should-Retry") != "false"
	case status < 400:
		f.next, f.body = true, nil
		f.fault = chat.Faultf(chat.Internal, "%s answered with status %d, which is not followed", conf.Name, status)
	}
	return f
}

// retryAfter reads how long to wait. The first header is an extension that both
// official SDKs know.
func retryAfter(h http.Header, now time.Time) time.Duration {
	var d time.Duration
	if ms, err := strconv.ParseFloat(h.Get("Retry-After-Ms"), 64); err == nil {
		d = time.Duration(ms * float64(time.Millisecond))
	} else if s, err := strconv.ParseFloat(h.Get("Retry-After"), 64); err == nil {
		d = time.Duration(s * float64(time.Second))
	} else if t, err := http.ParseTime(h.Get("Retry-After")); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), time.Hour)
}

func (a *attempt) contentType() string {
	kind, _, _ := mime.ParseMediaType(a.resp.Header.Get("Content-Type"))
	return kind
}

// readWhole gets an answer in one piece.
func (a *attempt) readWhole() *failure {
	c, from := a.c, a.up.conf.Format
	body, err := io.ReadAll(io.LimitReader(a.resp.Body, maxAnswer+1))
	if err != nil {
		return a.broken(err)
	}
	if len(body) > maxAnswer {
		return failed(chat.Internal, "the answer of %s is larger than %d MB", a.up.conf.Name, maxAnswer>>20)
	}
	a.kind = "application/json"
	if from == c.format {
		if a.usage, err = codec.Usage(from, body); err != nil {
			return failed(chat.Internal, "%s: %v", a.up.conf.Name, err)
		}
		a.complete, a.out = true, body
		return nil
	}
	a.out, a.usage, err = codec.Response(from, c.format, body, time.Now().Unix())
	a.complete = a.usage != chat.Usage{}
	if err != nil {
		return a.untranslatable(err)
	}
	return nil
}

func (a *attempt) untranslatable(err error) *failure {
	f := failed(chat.Internal, "the answer of %s cannot be translated: %v", a.up.conf.Name, err)
	f.again = false
	return f
}

// openStream reads until the answer begins. Before that point an upstream may
// still fail without the client noticing.
func (a *attempt) openStream() *failure {
	c, from := a.c, a.up.conf.Format
	if a.contentType() != "text/event-stream" {
		return failed(chat.Internal, "%s did not answer with a stream", a.up.conf.Name)
	}
	a.kind = "text/event-stream"
	a.reader = sse.NewReader(a.resp.Body, maxEvent)
	a.dec = codec.NewStreamDecoder(from, from != c.format)
	if from != c.format {
		a.enc = codec.NewStreamEncoder(c.format, time.Now().Unix(), c.info.IncludeUsage)
	}
	for {
		began, done, f := a.step()
		if f != nil {
			return f
		}
		if began || done {
			return nil
		}
	}
}

// step reads one event and adds what the client has to see to out.
func (a *attempt) step() (began, done bool, f *failure) {
	ev, err := a.reader.Next()
	var events []chat.Event
	switch {
	case err == io.EOF || err == io.ErrUnexpectedEOF && a.dec.Complete():
		events = a.dec.End()
		if !a.dec.Complete() {
			return false, false, failed(chat.Internal, "%s ended the stream too early", a.up.conf.Name)
		}
		done = true
	case err == io.ErrUnexpectedEOF:
		return false, false, failed(chat.Internal, "%s ended the stream too early", a.up.conf.Name)
	case err != nil:
		return false, false, a.broken(err)
	default:
		if events, err = a.dec.Decode(ev); err != nil {
			return false, false, a.untranslatable(err)
		}
	}
	for _, e := range events {
		began = began || e.Begins()
		switch e.Kind {
		case chat.EventUsage:
			a.usage = e.Usage
		case chat.EventText, chat.EventToolArgs, chat.EventThinking, chat.EventRefusal:
			a.seen += int64(len(e.Text))
			a.c.keepText(a, e)
		case chat.EventFault:
			f = failed(e.Fault.Kind, "%s: %s", a.up.conf.Name, e.Fault.Message)
			f.fault.Code = e.Fault.Code
			return began, false, f
		}
		if a.enc != nil {
			if a.out, err = a.enc.Encode(a.out, e); err != nil {
				return began, false, a.untranslatable(err)
			}
		}
	}
	a.complete = a.dec.HasUsage()
	if a.enc == nil && !done {
		hide := a.c.format == chat.OpenAI && !a.c.info.IncludeUsage && a.dec.HasUsage() && openai.UsageOnly(ev)
		if !hide {
			a.out = append(a.out, ev.Raw...)
		}
	}
	if a.dec.Complete() && a.up.conf.Format == chat.Anthropic {
		done = true // Nothing comes after message_stop.
	}
	return began, done, nil
}

// end closes the books on an attempt. It has to be called once.
func (a *attempt) end(outcome history.Outcome, message string) {
	now := time.Now()
	if a.clock != nil {
		a.clock.Stop()
	}
	if outcome == history.OK {
		a.cancel(nil)
	} else {
		a.cancel(errSuperseded)
	}
	if a.resp != nil {
		a.resp.Body.Close()
	}
	if a.leave != nil {
		a.leave()
	}
	if a.tell != nil {
		a.tell(now, a.verdict(outcome))
	} else if a.clock != nil {
		a.up.breaker.Report(now, a.verdict(outcome))
	}
	cost, estimated := a.cost()
	if a.hold != nil {
		if cost > a.hold.Amount() {
			a.c.g.m.overshoot.Add(1, a.model.Name)
			a.c.g.log.Warn("an answer cost more than was reserved", "model", a.model.Name, "reserved", a.hold.Amount(), "cost", cost)
		}
		a.hold.Settle(cost)
	}
	if a.fail != nil && a.fail.cool > 0 {
		a.c.g.cool(a.model.Name, now.Add(a.fail.cool))
	}
	a.c.update(func(r *history.Request) {
		rec := &r.Attempts[a.index]
		rec.End = max(now.Sub(a.c.begin).Microseconds(), rec.Start)
		rec.Outcome, rec.Message = outcome, message
		if outcome == history.OK {
			rec.Message = ""
		}
		rec.Usage, rec.Cost, rec.Estimated = a.usage, cost, estimated
	})
}

// commit is called when the answer of this attempt goes to the client.
func (a *attempt) commit() {
	a.clock.Stop()
	a.begun.Store(true)
	if state, _, _ := a.up.breaker.Look(time.Now()); state == limit.HalfOpen {
		// The upstream is back. A long answer must not keep the others waiting.
		a.tell(time.Now(), limit.Success)
		a.tell = nil
	}
}

// verdict is what the breaker learns.
func (a *attempt) verdict(outcome history.Outcome) limit.Result {
	switch {
	case outcome == history.OK:
		return limit.Success
	case outcome != history.Failed || a.fail == nil || !a.sentOrDialed():
		return limit.Unknown
	case a.fail.status == 401 || a.fail.status == 403 || a.fail.status == 0 || a.fail.status >= 500 || a.fail.status < 400:
		return limit.Failure
	}
	return limit.Success // It answered. That the answer was no is another matter.
}

func (a *attempt) sentOrDialed() bool { return a.clock != nil }

// cost returns what the attempt has to be booked with.
//
// A provider that answers with an error status charges nothing, and neither does
// one that never got the request. If an answer was cut off, nobody says what it
// cost. Then every part that is known counts as it is, and every part that is
// not known counts with its bound, or with an estimate if so configured.
func (a *attempt) cost() (cost money.Amount, estimated bool) {
	switch {
	case a.hold == nil || !a.sent.Load() || a.resp != nil && a.resp.StatusCode != http.StatusOK:
		return 0, false
	case a.complete:
		if a.c.info.LongCache && a.usage.WriteShort > 0 && a.up.conf.Format == chat.OpenAI {
			// This API does not say which of the two prices for writing applies.
			u := a.usage
			u.WriteLong, u.WriteShort = u.WriteLong+u.WriteShort, 0
			return a.model.Cost(u), false
		}
		return a.model.Cost(a.usage), false
	}
	input, output := a.bound()
	if a.c.st.conf.UnknownCost == "estimate" {
		input, output = min(a.c.info.Estimate(), input), min(max(a.usage.Output, (a.seen+2)/3), output)
	}
	var s money.Sum
	s.Add(output, money.Price(*a.model.Price.Output))
	if a.usage.AllInput() > 0 {
		known := a.usage
		known.Output = 0
		return money.Add(a.model.Cost(known), s.Total()), true
	}
	s.Add(input, a.model.MostExpensiveInput())
	return s.Total(), true
}

func trim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
