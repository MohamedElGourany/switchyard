// Package openai reads and writes the Chat Completions API as documented at
// https://developers.openai.com/api/reference/resources/chat/subresources/completions
// in December 2026.
package openai

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/strict"
)

// DecodeRequest reads a request that is going to be sent through the other API.
// The reader decides what may be left out, and keeps the notes.
func DecodeRequest(r *strict.Reader, body []byte) (*chat.Request, error) {
	o := r.Object("", body)
	req := &chat.Request{
		Model:       o.String("model"),
		Stream:      o.Bool("stream"),
		MaxTokens:   o.Int("max_completion_tokens"),
		Temperature: o.Number("temperature"),
		TopP:        o.Number("top_p"),
		User:        o.String("safety_identifier"),
	}
	if old := o.Int("max_tokens"); old != 0 {
		if req.MaxTokens != 0 && req.MaxTokens != old {
			r.Malformed("max_tokens", "differs from max_completion_tokens")
		}
		req.MaxTokens = old
	}
	if user := o.String("user"); user != "" {
		if req.User != "" && req.User != user {
			r.Refuse("user", "differs from safety_identifier, and only one of them can be passed on")
		}
		req.User = user
	}
	if opts := o.Object("stream_options"); opts != nil {
		req.IncludeUsage = opts.Bool("include_usage")
		opts.Neutral("include_obfuscation", "false")
		opts.Rest()
	}
	decodeStop(r, o, req)
	decodeFormat(r, o, req)
	if effort := o.String("reasoning_effort"); effort != "" {
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
			req.Effort = effort
		default:
			r.Refuse("reasoning_effort", "%q has no equivalent", effort)
		}
	}

	for i, m := range o.Array("messages") {
		decodeMessage(r, r.Object(o.Item("messages", i), m), req)
	}
	for i, t := range o.Array("tools") {
		decodeTool(r, r.Object(o.Item("tools", i), t), req)
	}
	decodeChoice(r, o, req)

	// These change nothing at their default.
	o.Neutral("n", "1")
	o.Neutral("frequency_penalty", "0", "0.0")
	o.Neutral("presence_penalty", "0", "0.0")
	o.Neutral("logprobs", "false")
	o.Neutral("logit_bias", "{}")
	o.Neutral("modalities", `["text"]`)
	o.Neutral("service_tier", `"auto"`, `"default"`)
	o.Neutral("store", "false")
	o.Neutral("metadata", "{}")
	o.Neutral("verbosity", `"medium"`)
	o.Rest()
	return req, r.Err()
}

func decodeStop(r *strict.Reader, o *strict.Object, req *chat.Request) {
	v := o.Take("stop")
	if v == nil {
		return
	}
	var one string
	if v.Kind() == '"' && json.Unmarshal(v, &one) == nil {
		req.Stop = []string{one}
	} else if json.Unmarshal(v, &req.Stop) != nil {
		r.Malformed("stop", "expected a string or a list of strings")
	}
}

func decodeFormat(r *strict.Reader, o *strict.Object, req *chat.Request) {
	f := o.Object("response_format")
	if f == nil {
		return
	}
	switch kind := f.String("type"); kind {
	case "text":
	case "json_schema":
		js := f.Object("json_schema")
		if js == nil {
			r.Malformed("response_format.json_schema", "is missing")
			return
		}
		req.SchemaName = js.String("name")
		req.Schema = js.Take("schema")
		js.Bool("strict") // a schema is always enforced on the other side
		js.Rest()
		if req.Schema == nil {
			r.Malformed("response_format.json_schema.schema", "is missing")
		}
	default:
		r.Refuse("response_format", "type %q has no equivalent. Use json_schema", kind)
	}
	f.Rest()
}

func decodeTool(r *strict.Reader, o *strict.Object, req *chat.Request) {
	if kind := o.String("type"); kind != "function" {
		r.Refuse(o.Path, "a tool of type %q cannot be translated", kind)
		return
	}
	f := o.Object("function")
	if f == nil {
		r.Malformed(o.Path+".function", "is missing")
		return
	}
	t := chat.Tool{Name: f.Name("name"), Description: f.String("description"), Schema: f.Take("parameters")}
	if f.Bool("strict") {
		yes := true
		t.Strict = &yes
	}
	if t.Schema == nil {
		t.Schema = jsontext.Value(`{"type":"object","properties":{}}`)
	}
	f.Rest()
	o.Rest()
	req.Tools = append(req.Tools, t)
}

func decodeChoice(r *strict.Reader, o *strict.Object, req *chat.Request) {
	if v := o.Take("parallel_tool_calls"); v != nil {
		req.OneTool = v.Kind() == 'f'
	}
	v := o.Take("tool_choice")
	if v == nil {
		return
	}
	if v.Kind() == '"' {
		switch string(v) {
		case `"auto"`:
			req.Choice.Mode = chat.ChoiceAuto
		case `"none"`:
			req.Choice.Mode = chat.ChoiceNone
		case `"required"`:
			req.Choice.Mode = chat.ChoiceAny
		default:
			r.Malformed("tool_choice", "unknown value %s", v)
		}
		return
	}
	c := r.Object("tool_choice", v)
	if kind := c.String("type"); kind != "function" {
		r.Refuse("tool_choice", "type %q cannot be translated", kind)
		return
	}
	if f := c.Object("function"); f != nil {
		req.Choice = chat.Choice{Mode: chat.ChoiceOne, Name: f.String("name")}
		f.Rest()
	}
	if req.Choice.Name == "" {
		r.Malformed("tool_choice.function.name", "is missing")
	}
	c.Rest()
}

func decodeMessage(r *strict.Reader, o *strict.Object, req *chat.Request) {
	role := o.String("role")
	switch role {
	case "system", "developer":
		parts := decodeParts(r, o, false)
		if len(parts) > 0 && len(req.Turns) > 0 {
			req.Turns = append(req.Turns, chat.Turn{Role: chat.System, Parts: parts})
		} else {
			for _, p := range parts {
				req.System = append(req.System, p.Text)
			}
		}
	case "user":
		parts := decodeParts(r, o, true)
		if len(parts) == 0 {
			r.Malformed(o.Path+".content", "is empty")
			return
		}
		if last := lastTurn(req); last != nil && last.Role == chat.User && last.Parts[len(last.Parts)-1].Kind == chat.ToolResult {
			// The other API wants tool results and what the user adds in one message.
			last.Parts = append(last.Parts, parts...)
		} else {
			req.Turns = append(req.Turns, chat.Turn{Role: chat.User, Parts: parts})
		}
	case "assistant":
		parts := decodeParts(r, o, false)
		if refusal := o.String("refusal"); refusal != "" {
			parts = append(parts, chat.Part{Text: refusal})
		}
		for i, c := range o.Array("tool_calls") {
			parts = append(parts, decodeCall(r, r.Object(o.Item("tool_calls", i), c)))
		}
		// Clients send back what they received, and that includes empty lists.
		o.Neutral("annotations", "[]")
		if len(parts) == 0 {
			r.Malformed(o.Path, "an assistant message needs content or tool calls")
			return
		}
		req.Turns = append(req.Turns, chat.Turn{Role: chat.Assistant, Parts: parts})
	case "tool":
		res := chat.Part{Kind: chat.ToolResult, ID: o.Name("tool_call_id"), Result: decodeParts(r, o, false)}
		if last := lastTurn(req); last != nil && last.Role == chat.User && last.Parts[len(last.Parts)-1].Kind == chat.ToolResult {
			last.Parts = append(last.Parts, res)
		} else {
			req.Turns = append(req.Turns, chat.Turn{Role: chat.User, Parts: []chat.Part{res}})
		}
	default:
		r.Refuse(o.Path, "role %q cannot be translated", role)
	}
	o.Rest()
}

func lastTurn(req *chat.Request) *chat.Turn {
	if len(req.Turns) == 0 {
		return nil
	}
	return &req.Turns[len(req.Turns)-1]
}

func decodeCall(r *strict.Reader, o *strict.Object) chat.Part {
	p := chat.Part{Kind: chat.ToolCall, ID: o.Name("id")}
	if kind := o.String("type"); kind != "function" {
		r.Refuse(o.Path, "a tool call of type %q cannot be translated", kind)
		return p
	}
	f := o.Object("function")
	if f == nil {
		r.Malformed(o.Path+".function", "is missing")
		return p
	}
	p.Name = f.Name("name")
	args := f.String("arguments")
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	p.Args = jsontext.Value(args)
	if !p.Args.IsValid() || p.Args.Kind() != '{' {
		r.Refuse(o.Path+".function.arguments", "are not a JSON object, which the other API requires")
	}
	f.Rest()
	o.Rest()
	return p
}

// decodeParts reads the content of a message, which is a string or a list.
func decodeParts(r *strict.Reader, o *strict.Object, media bool) []chat.Part {
	v := o.Take("content")
	if v == nil {
		return nil
	}
	if v.Kind() == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			r.Malformed(o.Path+".content", "%v", err)
		}
		if s == "" {
			return nil // Some clients write "" where others write null.
		}
		return []chat.Part{{Text: s}}
	}
	var parts []chat.Part
	for i, item := range r.Array(o.Path+".content", v) {
		p := r.Object(o.Item("content", i), item)
		kind := p.String("type")
		switch {
		case kind == "text" || kind == "refusal":
			if s := p.String(kind); s != "" {
				parts = append(parts, chat.Part{Text: s})
			}
		case kind == "image_url" && media:
			parts = append(parts, decodeImage(r, p))
		case kind == "file" && media:
			parts = append(parts, decodeFile(r, p))
		default:
			r.Refuse(p.Path, "content of type %q cannot be translated", kind)
		}
		p.Rest()
	}
	return parts
}

func decodeImage(r *strict.Reader, p *strict.Object) chat.Part {
	out := chat.Part{Kind: chat.Image}
	o := p.Object("image_url")
	if o == nil {
		r.Malformed(p.Path+".image_url", "is missing")
		return out
	}
	o.Neutral("detail", `"auto"`)
	url := o.String("url")
	o.Rest()
	if !strings.HasPrefix(url, "data:") {
		out.URL = url
		return out
	}
	media, data, ok := dataURL(url)
	switch media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		ok = false
	}
	if !ok {
		r.Refuse(o.Path+".url", "is not a PNG, JPEG, GIF or WebP image in base64")
	}
	out.MediaType, out.Data = media, data
	return out
}

func decodeFile(r *strict.Reader, p *strict.Object) chat.Part {
	out := chat.Part{Kind: chat.PDF}
	o := p.Object("file")
	if o == nil {
		r.Malformed(p.Path+".file", "is missing")
		return out
	}
	out.Name = o.String("filename")
	media, data, ok := dataURL(o.String("file_data"))
	o.Rest()
	if !ok || media != "application/pdf" {
		r.Refuse(o.Path, "only PDF files sent as base64 data can be translated")
	}
	out.Data = data
	return out
}

func dataURL(s string) (media, data string, ok bool) {
	head, data, ok := strings.Cut(strings.TrimPrefix(s, "data:"), ",")
	media, base64ed := strings.CutSuffix(head, ";base64")
	if !ok || !base64ed || !strings.HasPrefix(s, "data:") {
		return "", "", false
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return "", "", false
	}
	return media, data, true
}

type wireRequest struct {
	Model       string          `json:"model"`
	Messages    []wireMessage   `json:"messages"`
	Tools       []wireTool      `json:"tools,omitempty"`
	ToolChoice  any             `json:"tool_choice,omitzero"`
	Parallel    *bool           `json:"parallel_tool_calls,omitzero"`
	MaxNew      int64           `json:"max_completion_tokens,omitzero"`
	MaxOld      int64           `json:"max_tokens,omitzero"`
	Temperature jsontext.Value  `json:"temperature,omitzero"`
	TopP        jsontext.Value  `json:"top_p,omitzero"`
	Stop        []string        `json:"stop,omitempty"`
	Format      *wireFormat     `json:"response_format,omitzero"`
	Effort      string          `json:"reasoning_effort,omitzero"`
	User        string          `json:"safety_identifier,omitzero"`
	Stream      bool            `json:"stream,omitzero"`
	StreamOpts  *wireStreamOpts `json:"stream_options,omitzero"`
}

type wireStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireMessage struct {
	Role    string     `json:"role"`
	Content any        `json:"content"` // a string, a list of parts, or null
	Refusal *string    `json:"refusal,omitzero"`
	Calls   []wireCall `json:"tool_calls,omitempty"`
	CallID  string     `json:"tool_call_id,omitzero"`
}

type wirePart struct {
	Type  string     `json:"type"`
	Text  *string    `json:"text,omitzero"`
	Image *wireImage `json:"image_url,omitzero"`
	File  *wireFile  `json:"file,omitzero"`
}

type wireImage struct {
	URL string `json:"url"`
}

type wireFile struct {
	Name string `json:"filename"`
	Data string `json:"file_data"`
}

type wireCall struct {
	Index    *int         `json:"index,omitzero"` // in streams only
	ID       string       `json:"id,omitzero"`
	Type     string       `json:"type,omitzero"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name string `json:"name,omitzero"`
	Args string `json:"arguments"`
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireToolSpec `json:"function"`
}

type wireToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Schema      jsontext.Value `json:"parameters,omitzero"`
	Strict      *bool          `json:"strict,omitzero"`
}

type wireFormat struct {
	Type   string     `json:"type"`
	Schema wireSchema `json:"json_schema"`
}

type wireSchema struct {
	Name   string         `json:"name"`
	Schema jsontext.Value `json:"schema"`
	Strict bool           `json:"strict"`
}

// EncodeRequest writes a request that came in through the other API. Servers
// that imitate an older version of this one know only max_tokens.
func EncodeRequest(r *strict.Reader, req *chat.Request, oldMaxTokens bool) ([]byte, error) {
	out := wireRequest{
		Model: req.Model, Temperature: req.Temperature, TopP: req.TopP, Stop: req.Stop,
		Effort: req.Effort, User: req.User, Stream: req.Stream,
	}
	if oldMaxTokens {
		out.MaxOld = req.MaxTokens
	} else {
		out.MaxNew = req.MaxTokens
	}
	if req.Stream {
		out.StreamOpts = &wireStreamOpts{IncludeUsage: true}
	}
	if len(req.Stop) > 4 {
		r.Refuse("stop_sequences", "the other API takes at most 4")
	}
	if len(req.Stop) > 0 {
		r.Note("stop_reason will be end_turn also when a stop sequence matched, because the other API does not tell them apart")
	}
	if len(req.User) > 128 {
		r.Refuse("metadata.user_id", "the other API takes at most 128 characters")
	}
	if req.Schema != nil {
		name := req.SchemaName
		if name == "" {
			name = "response"
		}
		out.Format = &wireFormat{Type: "json_schema", Schema: wireSchema{Name: name, Schema: req.Schema, Strict: true}}
	}
	if len(req.System) > 0 {
		out.Messages = append(out.Messages, wireMessage{Role: "system", Content: texts(req.System)})
	}
	for i, turn := range req.Turns {
		out.Messages = encodeTurn(r, fmt.Sprintf("messages[%d]", i), turn, out.Messages)
	}
	if n := len(req.Turns); n > 0 && req.Turns[n-1].Role == chat.Assistant {
		r.Refuse("messages", "the last message is from the assistant. The other API cannot continue an answer that has begun")
	}
	for i, t := range req.Tools {
		if len(t.Name) > 64 {
			r.Refuse(fmt.Sprintf("tools[%d].name", i), "the other API takes at most 64 characters")
		}
		out.Tools = append(out.Tools, wireTool{Type: "function", Function: wireToolSpec(t)})
	}
	switch req.Choice.Mode {
	case chat.ChoiceAuto:
		out.ToolChoice = "auto"
	case chat.ChoiceNone:
		out.ToolChoice = "none"
	case chat.ChoiceAny:
		out.ToolChoice = "required"
	case chat.ChoiceOne:
		out.ToolChoice = map[string]any{"type": "function", "function": map[string]string{"name": req.Choice.Name}}
	}
	if req.OneTool {
		no := false
		out.Parallel = &no
	}
	if r.Err() != nil {
		return nil, r.Err()
	}
	return json.Marshal(out, json.Deterministic(true))
}

func texts(list []string) any {
	if len(list) == 1 {
		return list[0]
	}
	parts := make([]wirePart, len(list))
	for i := range list {
		parts[i] = wirePart{Type: "text", Text: &list[i]}
	}
	return parts
}

func encodeTurn(r *strict.Reader, path string, turn chat.Turn, out []wireMessage) []wireMessage {
	if turn.Role == chat.Assistant {
		var said []string
		var calls []wireCall
		for _, p := range turn.Parts {
			if p.Kind == chat.ToolCall {
				calls = append(calls, wireCall{ID: p.ID, Type: "function", Function: wireFunction{p.Name, string(p.Args)}})
				continue
			}
			if len(calls) > 0 {
				r.Refuse(path, "text after a tool call has no place in the other API")
			}
			said = append(said, p.Text)
		}
		m := wireMessage{Role: "assistant", Calls: calls}
		if len(said) > 0 {
			m.Content = texts(said)
		}
		return append(out, m)
	}

	var parts []wirePart
	textOnly := true
	for _, p := range turn.Parts {
		switch p.Kind {
		case chat.ToolResult:
			if len(parts) > 0 {
				r.Refuse(path, "tool results have to come before other content")
			}
			out = append(out, encodeResult(r, path, p))
		case chat.Text:
			parts = append(parts, wirePart{Type: "text", Text: &p.Text})
		case chat.Image:
			textOnly = false
			url := p.URL
			if url == "" {
				url = "data:" + p.MediaType + ";base64," + p.Data
			}
			parts = append(parts, wirePart{Type: "image_url", Image: &wireImage{url}})
		case chat.PDF:
			textOnly = false
			name := p.Name
			if name == "" {
				name = "document.pdf"
			}
			parts = append(parts, wirePart{Type: "file", File: &wireFile{name, "data:application/pdf;base64," + p.Data}})
		}
	}
	if len(parts) == 0 {
		return out
	}
	m := wireMessage{Role: string(turn.Role), Content: parts}
	if len(parts) == 1 && textOnly {
		m.Content = *parts[0].Text
	}
	return append(out, m)
}

func encodeResult(r *strict.Reader, path string, p chat.Part) wireMessage {
	said := []string{}
	for _, c := range p.Result {
		if c.Kind != chat.Text {
			r.Refuse(path, "the result of tool call %s holds more than text, which the other API does not take", p.ID)
		}
		said = append(said, c.Text)
	}
	if p.Failed {
		r.Note(`a failed tool result starts with "Error: ", because the other API has no field for it`)
		if len(said) == 0 {
			said = []string{""}
		}
		said[0] = "Error: " + said[0]
	}
	m := wireMessage{Role: "tool", CallID: p.ID, Content: ""}
	if len(said) > 0 {
		m.Content = texts(said)
	}
	return m
}
