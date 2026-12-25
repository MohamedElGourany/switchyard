// Package fake imitates the two APIs for tests, for the demo and for the
// benchmark. No model is involved.
//
// It is strict where the real ones are documented to be strict, so that a wrong
// translation is an error here, too. And it can fail in every way that a test
// wants to see.
package fake

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/codec"
	"github.com/MohamedElGourany/switchyard/internal/sse"
)

// Plan says how one request is answered. The zero value is a normal answer.
type Plan struct {
	Status     int // an error status, with these headers and this body
	Header     map[string]string
	Body       string
	Delay      time.Duration // before the first byte
	Hang       bool          // never answer
	Pace       time.Duration // between the events of a stream
	CutAfter   int           // break the connection after this many events, -1 at once
	ErrorAfter int           // send an error event after this many events, -1 at once
	Reset      bool          // break the connection without any answer
	Piece      int           // write in pieces of this many bytes
	Words      int           // length of the answer, if not 12
	Text       string        // the answer itself
	Usage      *chat.Usage   // what to report instead of the count
}

// Server is one pretended provider.
type Server struct {
	Name   string
	Format chat.Format
	Key    string // that callers have to send. Empty accepts all
	// Plan decides about each request. The body is what arrived.
	Plan func(n int64, body map[string]any) Plan

	Calls    atomic.Int64 // requests that arrived
	Open     atomic.Int64 // answers under way
	Most     atomic.Int64 // the highest value of Open
	Dropped  atomic.Int64 // answers that the caller did not wait for
	Input    atomic.Int64 // tokens reported
	Output   atomic.Int64
	LastBody atomic.Pointer[[]byte]
	LastHead atomic.Pointer[http.Header]
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := s.Calls.Add(1)
	open := s.Open.Add(1)
	defer s.Open.Add(-1)
	for m := s.Most.Load(); open > m && !s.Most.CompareAndSwap(m, open); m = s.Most.Load() {
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	head := r.Header.Clone()
	s.LastBody.Store(&raw)
	s.LastHead.Store(&head)

	fail := func(kind chat.FaultKind, format string, args ...any) {
		status, body := codec.EncodeFault(s.Format, chat.Faultf(kind, format, args...), fmt.Sprint("req_", n))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}
	path := "/v1/messages"
	key := r.Header.Get("X-Api-Key")
	if s.Format == chat.OpenAI || key == "" {
		key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if s.Format == chat.OpenAI {
		path = "/v1/chat/completions"
	}
	if s.Key != "" && key != s.Key {
		fail(chat.Auth, "invalid key %s", key)
		return
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		fail(chat.Invalid, "%v", err)
		return
	}
	if s.Format == chat.Anthropic && r.URL.Path == path+"/count_tokens" {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"input_tokens":%d}`, len(raw)/4)
		return
	}
	if r.URL.Path != path || r.Method != http.MethodPost {
		fail(chat.NotFound, "no %s %s", r.Method, r.URL.Path)
		return
	}
	if s.Format == chat.Anthropic && r.Header.Get("Anthropic-Version") == "" {
		fail(chat.Invalid, "anthropic-version: header is required")
		return
	}
	var plan Plan
	if s.Plan != nil {
		plan = s.Plan(n, body)
	}
	if plan.Delay > 0 || plan.Hang {
		wait := time.After(plan.Delay)
		if plan.Hang {
			wait = nil
		}
		select {
		case <-wait:
		case <-r.Context().Done():
			s.Dropped.Add(1)
			return
		}
	}
	if plan.Reset {
		panic(http.ErrAbortHandler)
	}
	if plan.Status != 0 {
		for k, v := range plan.Header {
			w.Header().Set(k, v)
		}
		if plan.Body == "" {
			kind := map[int]chat.FaultKind{429: chat.RateLimit, 503: chat.Overloaded, 529: chat.Overloaded, 401: chat.Auth, 404: chat.NotFound, 400: chat.Invalid, 504: chat.Timeout}[plan.Status]
			if kind == "" {
				kind = chat.Internal
			}
			_, b := codec.EncodeFault(s.Format, chat.Faultf(kind, "%s says %d", s.Name, plan.Status), "")
			plan.Body = string(b)
		}
		w.WriteHeader(plan.Status)
		io.WriteString(w, plan.Body)
		return
	}
	if why := check(s.Format, body); why != "" {
		fail(chat.Invalid, "%s", why)
		return
	}
	res := s.answer(n, body, plan, int64(len(raw)))
	s.Input.Add(res.Usage.AllInput())
	s.Output.Add(res.Usage.Output)
	if body["stream"] == true {
		s.stream(w, r, body, res, plan)
		return
	}
	out, err := codec.EncodeResponse(s.Format, res)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	if plan.CutAfter != 0 {
		w.Header().Set("Content-Length", fmt.Sprint(len(out)))
		w.Write(out[:len(out)/2])
		http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
	w.Write(out)
}

// answer makes up what the model says.
func (s *Server) answer(n int64, body map[string]any, plan Plan, size int64) *chat.Response {
	model, _ := body["model"].(string)
	res := &chat.Response{ID: fmt.Sprintf("%s-%d", s.Name, n), Model: model, Created: time.Now().Unix(), Reason: chat.ReasonEnd}
	res.Usage.Input = size / 4
	switch tool, schema := s.wants(body); {
	case tool != "":
		args, _ := json.Marshal(example(schema), json.Deterministic(true))
		res.Parts = []chat.Part{{Text: "Let me check."}, {Kind: chat.ToolCall, ID: fmt.Sprintf("call_%s_%d", s.Name, n), Name: tool, Args: args}}
		res.Reason = chat.ReasonTools
		res.Usage.Output = int64(5 + len(args)/3)
	case schema != nil:
		text, _ := json.Marshal(example(schema), json.Deterministic(true))
		res.Parts = []chat.Part{{Text: string(text)}}
		res.Usage.Output = int64(1 + len(text)/3)
	default:
		words := plan.Words
		if words == 0 {
			words = 12
		}
		limit := words
		for _, name := range []string{"max_tokens", "max_completion_tokens"} {
			if v, ok := body[name].(float64); ok && int(v) < limit {
				limit = int(v)
				res.Reason = chat.ReasonLength
			}
		}
		text := plan.Text
		if text == "" {
			var b strings.Builder
			for i := range limit {
				// Every word says where it is from, so a mixture would show.
				fmt.Fprintf(&b, "%s-%d.%d ", s.Name, n, i)
			}
			text = b.String()
		}
		res.Parts = []chat.Part{{Text: text}}
		res.Usage.Output = int64(limit)
	}
	if plan.Usage != nil {
		res.Usage = *plan.Usage
	}
	return res
}

// wants returns the tool to call, or the schema that the answer has to follow.
func (s *Server) wants(body map[string]any) (tool string, schema map[string]any) {
	messages, _ := body["messages"].([]any)
	last, _ := messages[len(messages)-1].(map[string]any)
	answered := last["role"] == "tool"
	if parts, ok := last["content"].([]any); ok {
		for _, p := range parts {
			if m, _ := p.(map[string]any); m["type"] == "tool_result" {
				answered = true
			}
		}
	}
	tools, _ := body["tools"].([]any)
	if len(tools) > 0 && !answered {
		t := tools[0].(map[string]any)
		if f, ok := t["function"].(map[string]any); ok {
			schema, _ = f["parameters"].(map[string]any)
			return f["name"].(string), schema
		}
		schema, _ = t["input_schema"].(map[string]any)
		return t["name"].(string), schema
	}
	if f, ok := body["response_format"].(map[string]any); ok {
		js, _ := f["json_schema"].(map[string]any)
		schema, _ = js["schema"].(map[string]any)
	}
	if c, ok := body["output_config"].(map[string]any); ok {
		f, _ := c["format"].(map[string]any)
		schema, _ = f["schema"].(map[string]any)
	}
	return "", schema
}

// example makes a value that fits a simple schema.
func example(schema map[string]any) any {
	if list, ok := schema["enum"].([]any); ok && len(list) > 0 {
		return list[0]
	}
	switch schema["type"] {
	case "string":
		return "Zürich"
	case "integer":
		return 7
	case "number":
		return 7.5
	case "boolean":
		return true
	case "array":
		item, _ := schema["items"].(map[string]any)
		return []any{example(item)}
	}
	out := map[string]any{}
	props, _ := schema["properties"].(map[string]any)
	for name, p := range props {
		if m, ok := p.(map[string]any); ok {
			out[name] = example(m)
		}
	}
	return out
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, body map[string]any, res *chat.Response, plan Plan) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	rc := http.NewResponseController(w)
	opts, _ := body["stream_options"].(map[string]any)
	enc := codec.NewStreamEncoder(s.Format, res.Created, opts["include_usage"] == true)

	events := []chat.Event{{Kind: chat.EventStart, ID: res.ID, Model: res.Model}}
	tool := 0
	for _, p := range res.Parts {
		if p.Kind == chat.Text {
			for _, word := range strings.SplitAfter(p.Text, " ") {
				if word != "" {
					events = append(events, chat.Event{Kind: chat.EventText, Text: word})
				}
			}
			continue
		}
		events = append(events, chat.Event{Kind: chat.EventToolStart, Tool: tool, ID: p.ID, Name: p.Name})
		for args := string(p.Args); args != ""; {
			n := min(5, len(args))
			for n < len(args) && args[n]&0xC0 == 0x80 {
				n++
			}
			events = append(events, chat.Event{Kind: chat.EventToolArgs, Tool: tool, Text: args[:n]})
			args = args[n:]
		}
		events = append(events, chat.Event{Kind: chat.EventToolEnd, Tool: tool})
		tool++
	}
	events = append(events, chat.Event{Kind: chat.EventFinish, Reason: res.Reason}, chat.Event{Kind: chat.EventUsage, Usage: res.Usage}, chat.Event{Kind: chat.EventEnd})

	write := func(b []byte) bool {
		piece := plan.Piece
		if piece == 0 {
			piece = len(b)
		}
		for len(b) > 0 {
			n := min(piece, len(b))
			if _, err := w.Write(b[:n]); err != nil {
				return false
			}
			b = b[n:]
			if rc.Flush() != nil {
				return false
			}
		}
		return true
	}
	if plan.CutAfter < 0 {
		rc.Flush()
		panic(http.ErrAbortHandler)
	}
	for i, ev := range events {
		if plan.ErrorAfter < 0 || plan.ErrorAfter > 0 && i == plan.ErrorAfter {
			b, _ := enc.Encode(nil, chat.Event{Kind: chat.EventFault, Fault: chat.Faultf(chat.Overloaded, "%s is overloaded", s.Name)})
			write(b)
			return
		}
		b, err := enc.Encode(nil, ev)
		if err != nil {
			panic(err)
		}
		if ev.Kind == chat.EventStart && s.Format == chat.Anthropic {
			// The real API tells the size of the prompt at the start.
			b = startWithUsage(b, res.Usage)
		}
		if !write(b) || r.Context().Err() != nil {
			s.Dropped.Add(1)
			return
		}
		if plan.CutAfter > 0 && i+1 == plan.CutAfter {
			panic(http.ErrAbortHandler)
		}
		if plan.Pace > 0 && i+1 < len(events) {
			select {
			case <-time.After(plan.Pace):
			case <-r.Context().Done():
				s.Dropped.Add(1)
				return
			}
		}
	}
}

func startWithUsage(b []byte, u chat.Usage) []byte {
	ev, err := sse.NewReader(strings.NewReader(string(b)), 1<<20).Next()
	if err != nil {
		return b
	}
	var m map[string]any
	if json.Unmarshal(ev.Data, &m) != nil {
		return b
	}
	usage := m["message"].(map[string]any)["usage"].(map[string]any)
	usage["input_tokens"], usage["cache_read_input_tokens"], usage["cache_creation_input_tokens"], usage["output_tokens"] = u.Input, u.CacheRead, u.WriteShort+u.WriteLong, 1
	data, _ := json.Marshal(m, json.Deterministic(true))
	return sse.Append(nil, ev.Name, data)
}

var known = map[chat.Format][]string{
	chat.Anthropic: {"model", "messages", "max_tokens", "system", "stream", "temperature", "top_p", "top_k", "stop_sequences", "thinking",
		"tools", "tool_choice", "output_config", "metadata", "service_tier", "cache_control"},
	chat.OpenAI: {"model", "messages", "max_tokens", "max_completion_tokens", "stream", "stream_options", "temperature", "top_p", "stop", "n",
		"tools", "tool_choice", "parallel_tool_calls", "response_format", "reasoning_effort", "safety_identifier", "user", "seed", "metadata"},
}

// check says what the real API would complain about.
func check(f chat.Format, body map[string]any) string {
	for _, name := range slices.Sorted(maps.Keys(body)) {
		if !slices.Contains(known[f], name) {
			return name + ": Extra inputs are not permitted"
		}
	}
	messages, _ := body["messages"].([]any)
	if len(messages) == 0 {
		return "messages: at least one message is required"
	}
	if f == chat.Anthropic {
		if v, ok := body["max_tokens"].(float64); !ok || v < 1 {
			return "max_tokens: Field required"
		}
	}
	calls := map[string]bool{} // that wait for a result
	for i, m := range messages {
		msg, _ := m.(map[string]any)
		role, _ := msg["role"].(string)
		at := fmt.Sprintf("messages[%d]", i)
		parts, isList := msg["content"].([]any)
		if _, isText := msg["content"].(string); !isText && !isList && !(f == chat.OpenAI && role == "assistant") {
			return at + ".content: is required"
		}
		var results []string
		if role == "tool" {
			if f == chat.Anthropic {
				return at + ".role: unexpected value"
			}
			id, _ := msg["tool_call_id"].(string)
			results = append(results, id)
		}
		for _, p := range parts {
			part, _ := p.(map[string]any)
			switch part["type"] {
			case "text":
				if part["text"] == "" && f == chat.Anthropic {
					return at + ": text content blocks must be non-empty"
				}
			case "tool_result":
				id, _ := part["tool_use_id"].(string)
				results = append(results, id)
			}
		}
		for _, id := range results {
			if !calls[id] {
				return at + ": the result of " + id + " does not belong to a call in the message before"
			}
			delete(calls, id)
		}
		if len(calls) > 0 && role != "tool" {
			return at + ": tool calls without a result"
		}
		for _, p := range parts {
			if part, _ := p.(map[string]any); part["type"] == "tool_use" {
				calls[part["id"].(string)] = true
				if _, ok := part["input"].(map[string]any); !ok {
					return at + ": input must be an object"
				}
			}
		}
		list, _ := msg["tool_calls"].([]any)
		for _, c := range list {
			calls[c.(map[string]any)["id"].(string)] = true
		}
	}
	if len(calls) > 0 {
		return "the last tool calls have no result"
	}
	return ""
}
