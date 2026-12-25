// Package anthropic reads and writes the Messages API as documented at
// https://platform.claude.com/docs/en/api/messages in December 2026.
package anthropic

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/strict"
)

// Version is sent with translated requests. The newer 2026-10-21 refuses
// temperature and top_p for every model, and this one leaves it to the model.
const Version = "2023-06-01"

// DecodeRequest reads a request that is going to be sent through the other API.
func DecodeRequest(r *strict.Reader, body []byte) (*chat.Request, error) {
	o := r.Object("", body)
	req := &chat.Request{
		Model:       o.String("model"),
		Stream:      o.Bool("stream"),
		MaxTokens:   o.Int("max_tokens"),
		Temperature: o.Number("temperature"),
		TopP:        o.Number("top_p"),
	}
	if req.MaxTokens == 0 && r.Err() == nil {
		r.Malformed("max_tokens", "must be at least 1")
	}
	for i, s := range o.Array("stop_sequences") {
		var one string
		if json.Unmarshal(s, &one) != nil {
			r.Malformed(o.Item("stop_sequences", i), "expected a string")
		}
		req.Stop = append(req.Stop, one)
	}
	if v := o.Take("system"); v != nil {
		for _, p := range decodeText(r, "system", v) {
			req.System = append(req.System, p.Text)
		}
	}
	if m := o.Object("metadata"); m != nil {
		req.User = m.String("user_id")
		m.Rest()
	}
	if c := o.Object("output_config"); c != nil {
		req.Effort = c.String("effort")
		if f := c.Object("format"); f != nil {
			if kind := f.String("type"); kind != "json_schema" {
				r.Refuse("output_config.format", "type %q cannot be translated", kind)
			}
			req.Schema = f.Take("schema")
			f.Rest()
		}
		c.Rest()
	}
	if t := o.Object("thinking"); t != nil {
		// "adaptive" leaves it to the model, and so does saying nothing on the other
		// side. A budget and a ban have no counterpart that every model accepts.
		if kind := t.String("type"); kind != "adaptive" {
			r.Refuse("thinking", "type %q has no equivalent. Allow the route to leave it out with \"may_drop\"", kind)
		}
		t.Neutral("display", `"omitted"`, `"summarized"`)
		t.Rest()
		r.Note("the answer carries no thinking blocks, because the other API does not send any")
	}

	for i, m := range o.Array("messages") {
		decodeMessage(r, r.Object(o.Item("messages", i), m), req)
	}
	for i, t := range o.Array("tools") {
		decodeTool(r, r.Object(o.Item("tools", i), t), req)
	}
	if c := o.Object("tool_choice"); c != nil {
		switch kind := c.String("type"); kind {
		case "auto":
			req.Choice.Mode = chat.ChoiceAuto
		case "any":
			req.Choice.Mode = chat.ChoiceAny
		case "none":
			req.Choice.Mode = chat.ChoiceNone
		case "tool":
			req.Choice = chat.Choice{Mode: chat.ChoiceOne, Name: c.Name("name")}
		default:
			r.Refuse("tool_choice", "type %q cannot be translated", kind)
		}
		req.OneTool = c.Bool("disable_parallel_tool_use")
		c.Rest()
	}
	o.Neutral("service_tier", `"auto"`)
	o.Neutral("speed", `"standard"`)
	o.Rest()
	return req, r.Err()
}

func decodeTool(r *strict.Reader, o *strict.Object, req *chat.Request) {
	if kind := o.String("type"); kind != "" && kind != "custom" {
		r.Refuse(o.Path, "the built-in tool %q exists only in the Anthropic API", kind)
		return
	}
	t := chat.Tool{Name: o.Name("name"), Description: o.String("description"), Schema: o.Take("input_schema")}
	if t.Schema == nil {
		r.Malformed(o.Path+".input_schema", "is missing")
	}
	if o.Bool("strict") {
		yes := true
		t.Strict = &yes
	}
	// This only changes in which pieces the arguments arrive.
	o.Bool("eager_input_streaming")
	o.Neutral("defer_loading", "false")
	o.Neutral("allowed_callers", `["direct"]`)
	o.Rest()
	req.Tools = append(req.Tools, t)
}

func decodeMessage(r *strict.Reader, o *strict.Object, req *chat.Request) {
	role := chat.Role(o.String("role"))
	content := o.Take("content")
	o.Rest()
	if role != chat.User && role != chat.Assistant && role != chat.System {
		r.Malformed(o.Path+".role", "unknown role %q", role)
		return
	}
	turn := chat.Turn{Role: role}
	onlyThinking := false
	switch {
	case content == nil:
		r.Malformed(o.Path+".content", "is missing")
	case role == chat.System || content.Kind() == '"':
		turn.Parts = decodeText(r, o.Path+".content", content)
	default:
		for i, item := range r.Array(o.Path+".content", content) {
			b := r.Object(o.Item("content", i), item)
			if p, ok := decodeBlock(r, b, role); ok {
				turn.Parts = append(turn.Parts, p)
			} else if p.Kind == chat.Thinking {
				onlyThinking = true
			}
			b.Rest()
		}
	}
	if len(turn.Parts) == 0 {
		if onlyThinking {
			return // The route may leave it out.
		}
		r.Malformed(o.Path+".content", "is empty")
		return
	}
	req.Turns = append(req.Turns, turn)
}

// decodeText reads content that is a string or a list of text blocks.
func decodeText(r *strict.Reader, path string, v jsontext.Value) []chat.Part {
	if v.Kind() == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			r.Malformed(path, "%v", err)
		}
		if s == "" {
			return nil
		}
		return []chat.Part{{Text: s}}
	}
	var parts []chat.Part
	for i, item := range r.Array(path, v) {
		b := r.Object(fmt.Sprintf("%s[%d]", path, i), item)
		if kind := b.String("type"); kind != "text" {
			r.Refuse(b.Path, "expected text, found %q", kind)
		}
		if p := textBlock(b); p.Text != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

func textBlock(b *strict.Object) chat.Part {
	p := chat.Part{Text: b.String("text")}
	b.Neutral("citations", "[]")
	b.Rest()
	return p
}

func decodeBlock(r *strict.Reader, b *strict.Object, role chat.Role) (chat.Part, bool) {
	kind := b.String("type")
	switch {
	case kind == "text":
		p := textBlock(b)
		return p, p.Text != ""

	case kind == "image" && role == chat.User:
		p := chat.Part{Kind: chat.Image}
		if s := b.Object("source"); s != nil {
			switch from := s.String("type"); from {
			case "base64":
				p.MediaType, p.Data = s.String("media_type"), s.String("data")
			case "url":
				p.URL = s.String("url")
			default:
				r.Refuse(s.Path, "an image from %q cannot be translated", from)
			}
			s.Rest()
		}
		return p, true

	case kind == "document" && role == chat.User:
		p := chat.Part{Kind: chat.PDF, Name: b.String("title")}
		if s := b.Object("source"); s != nil {
			if s.String("type") != "base64" || s.String("media_type") != "application/pdf" {
				r.Refuse(s.Path, "only PDF documents sent as base64 data can be translated")
				return p, true
			}
			p.Data = s.String("data")
			s.Rest()
		}
		b.Neutral("citations", `{"enabled":false}`)
		return p, true

	case kind == "tool_use" && role == chat.Assistant:
		p := chat.Part{Kind: chat.ToolCall, ID: b.Name("id"), Name: b.Name("name")}
		p.Args = b.Take("input").Clone()
		if p.Args == nil || p.Args.Kind() != '{' {
			r.Malformed(b.Path+".input", "expected an object")
			return p, true
		}
		if err := p.Args.Compact(); err != nil {
			r.Malformed(b.Path+".input", "%v", err)
		}
		b.Neutral("caller", `{"type":"direct"}`)
		return p, true

	case kind == "tool_result" && role == chat.User:
		p := chat.Part{Kind: chat.ToolResult, ID: b.Name("tool_use_id"), Failed: b.Bool("is_error")}
		content := b.Take("content")
		if content == nil {
			return p, true
		}
		if content.Kind() == '"' {
			p.Result = decodeText(r, b.Path+".content", content)
			return p, true
		}
		for i, item := range r.Array(b.Path+".content", content) {
			c := r.Object(b.Item("content", i), item)
			if part, ok := decodeBlock(r, c, chat.User); ok {
				p.Result = append(p.Result, part)
			}
			c.Rest()
		}
		return p, true

	case kind == "thinking" || kind == "redacted_thinking":
		if !r.MayDrop("thinking") {
			r.Refuse(b.Path, "thinking from an earlier turn has no equivalent in the other API. Allow the route to leave it out with \"may_drop\": [\"thinking\"]")
		}
		b.String("thinking")
		b.String("signature")
		b.String("data")
		return chat.Part{Kind: chat.Thinking}, false
	}
	r.Refuse(b.Path, "a block of type %q cannot be translated", kind)
	return chat.Part{}, false
}

type wireRequest struct {
	Model       string         `json:"model"`
	MaxTokens   int64          `json:"max_tokens"`
	System      []block        `json:"system,omitempty"`
	Messages    []wireMessage  `json:"messages"`
	Tools       []wireTool     `json:"tools,omitempty"`
	Choice      *wireChoice    `json:"tool_choice,omitzero"`
	Temperature jsontext.Value `json:"temperature,omitzero"`
	TopP        jsontext.Value `json:"top_p,omitzero"`
	Stop        []string       `json:"stop_sequences,omitempty"`
	Output      *outputConfig  `json:"output_config,omitzero"`
	Metadata    *metadata      `json:"metadata,omitzero"`
	Stream      bool           `json:"stream,omitzero"`
}

type metadata struct {
	UserID string `json:"user_id"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitzero"`
	Format *outputFormat `json:"format,omitzero"`
}

type outputFormat struct {
	Type   string         `json:"type"`
	Schema jsontext.Value `json:"schema"`
}

type wireChoice struct {
	Type    string `json:"type"`
	Name    string `json:"name,omitzero"`
	OneTool bool   `json:"disable_parallel_tool_use,omitzero"`
}

type wireTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Schema      jsontext.Value `json:"input_schema"`
	Strict      *bool          `json:"strict,omitzero"`
}

type wireMessage struct {
	Role    chat.Role `json:"role"`
	Content []block   `json:"content"`
}

type block struct {
	Type      string         `json:"type"`
	Text      *string        `json:"text,omitzero"`
	Source    *source        `json:"source,omitzero"`
	Title     string         `json:"title,omitzero"`
	ID        string         `json:"id,omitzero"`
	Name      string         `json:"name,omitzero"`
	Input     jsontext.Value `json:"input,omitzero"`
	ToolUseID string         `json:"tool_use_id,omitzero"`
	Content   []block        `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitzero"`
}

type source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitzero"`
	Data      string `json:"data,omitzero"`
	URL       string `json:"url,omitzero"`
}

// EncodeRequest writes a request that came in through the other API. This API
// demands max_tokens, so the caller says what to use if the client did not.
func EncodeRequest(r *strict.Reader, req *chat.Request, defaultMax int64) ([]byte, error) {
	out := wireRequest{
		Model: req.Model, MaxTokens: req.MaxTokens, Stop: req.Stop, Stream: req.Stream,
		Temperature: req.Temperature, TopP: req.TopP,
	}
	if out.MaxTokens == 0 {
		out.MaxTokens = defaultMax
	}
	if t := req.Temperature; t != nil {
		if f, err := strconv.ParseFloat(string(t), 64); err != nil || f > 1 {
			r.Refuse("temperature", "%s is above 1, the maximum of the other API", t)
		}
	}
	for _, s := range req.System {
		out.System = append(out.System, block{Type: "text", Text: &s})
	}
	for i, turn := range req.Turns {
		if turn.Role == chat.System {
			after := i > 0 && req.Turns[i-1].Role == chat.User
			before := i == len(req.Turns)-1 || req.Turns[i+1].Role == chat.Assistant
			if !after || !before {
				r.Refuse("messages", "a system message in the middle of the conversation has to stand between a user and an assistant message")
			}
		}
		m := wireMessage{Role: turn.Role, Content: encodeParts(turn.Parts)}
		if len(m.Content) == 0 {
			r.Malformed("messages", "a %s message is empty", turn.Role)
		}
		out.Messages = append(out.Messages, m)
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, wireTool{t.Name, t.Description, t.Schema, t.Strict})
	}
	switch req.Choice.Mode {
	case chat.ChoiceAuto:
		out.Choice = &wireChoice{Type: "auto"}
	case chat.ChoiceAny:
		out.Choice = &wireChoice{Type: "any"}
	case chat.ChoiceOne:
		out.Choice = &wireChoice{Type: "tool", Name: req.Choice.Name}
	case chat.ChoiceNone:
		out.Choice = &wireChoice{Type: "none"}
	}
	if req.OneTool && len(req.Tools) > 0 && req.Choice.Mode != chat.ChoiceNone {
		if out.Choice == nil {
			out.Choice = &wireChoice{Type: "auto"}
		}
		out.Choice.OneTool = true
	}
	if req.Schema != nil || req.Effort != "" {
		out.Output = &outputConfig{Effort: req.Effort}
		if req.Schema != nil {
			out.Output.Format = &outputFormat{"json_schema", req.Schema}
		}
	}
	if req.User != "" {
		out.Metadata = &metadata{req.User}
	}
	if r.Err() != nil {
		return nil, r.Err()
	}
	return json.Marshal(out)
}

func encodeParts(parts []chat.Part) []block {
	var out []block
	for _, p := range parts {
		switch p.Kind {
		case chat.Text:
			if p.Text != "" { // The API refuses empty text, and it says nothing.
				out = append(out, block{Type: "text", Text: &p.Text})
			}
		case chat.Image:
			s := &source{Type: "base64", MediaType: p.MediaType, Data: p.Data}
			if p.URL != "" {
				s = &source{Type: "url", URL: p.URL}
			}
			out = append(out, block{Type: "image", Source: s})
		case chat.PDF:
			out = append(out, block{Type: "document", Title: p.Name, Source: &source{Type: "base64", MediaType: "application/pdf", Data: p.Data}})
		case chat.ToolCall:
			out = append(out, block{Type: "tool_use", ID: p.ID, Name: p.Name, Input: p.Args})
		case chat.ToolResult:
			out = append(out, block{Type: "tool_result", ToolUseID: p.ID, Content: encodeParts(p.Result), IsError: p.Failed})
		}
	}
	return out
}
