package anthropic

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

// usage has pointers because an event in a stream only repeats what changed.
type usage struct {
	Input     *int64         `json:"input_tokens"`
	CacheRead *int64         `json:"cache_read_input_tokens"`
	Written   *int64         `json:"cache_creation_input_tokens"`
	Creation  *cacheCreation `json:"cache_creation"`
	Output    *int64         `json:"output_tokens"`
	Details   *outputDetails `json:"output_tokens_details"`
}

type cacheCreation struct {
	Short int64 `json:"ephemeral_5m_input_tokens"`
	Long  int64 `json:"ephemeral_1h_input_tokens"`
}

type outputDetails struct {
	Thinking int64 `json:"thinking_tokens"`
}

// merge applies newer numbers. All of them are totals, not increments.
func (u *usage) merge(old chat.Usage) chat.Usage {
	set := func(to *int64, from *int64) {
		if from != nil {
			*to = max(*from, 0)
		}
	}
	set(&old.Input, u.Input)
	set(&old.CacheRead, u.CacheRead)
	set(&old.Output, u.Output)
	written := old.WriteShort + old.WriteLong
	set(&written, u.Written)
	if u.Creation != nil {
		old.WriteLong = max(u.Creation.Long, 0)
		written = max(written, old.WriteLong+max(u.Creation.Short, 0))
	}
	old.WriteLong = min(old.WriteLong, written)
	old.WriteShort = written - old.WriteLong
	if u.Details != nil {
		old.Reasoning = max(u.Details.Thinking, 0)
	}
	return old
}

// wireUsage has every member of the documented object, as the SDKs promise them
// to their users.
type wireUsage struct {
	Creation   *cacheCreation `json:"cache_creation"`
	Written    int64          `json:"cache_creation_input_tokens"`
	CacheRead  int64          `json:"cache_read_input_tokens"`
	Geo        *string        `json:"inference_geo"`
	Input      int64          `json:"input_tokens"`
	Output     int64          `json:"output_tokens"`
	Details    *outputDetails `json:"output_tokens_details"`
	ServerTool *string        `json:"server_tool_use"`
	Tier       *string        `json:"service_tier"`
	Speed      *string        `json:"speed"`
}

func encodeUsage(u chat.Usage) wireUsage {
	return wireUsage{
		Input: u.Input, CacheRead: u.CacheRead, Written: u.WriteShort + u.WriteLong,
		Output: u.Output, Details: &outputDetails{u.Reasoning},
	}
}

type wireResponse struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	Content      []responseBlock `json:"content"`
	StopReason   *string         `json:"stop_reason"`
	StopSequence *string         `json:"stop_sequence"`
	StopDetails  *stopDetails    `json:"stop_details"`
	Container    *string         `json:"container"`
	Diagnostics  *string         `json:"diagnostics"`
	Usage        wireUsage       `json:"usage"`
}

type responseBlock struct {
	Type  string         `json:"type"`
	Text  *string        `json:"text,omitzero"`
	Cites jsontext.Value `json:"citations,omitzero"`
	ID    string         `json:"id,omitzero"`
	Name  string         `json:"name,omitzero"`
	Input jsontext.Value `json:"input,omitzero"`
}

type stopDetails struct {
	Type        string  `json:"type"`
	Category    *string `json:"category"`
	Explanation *string `json:"explanation"`
}

type response struct {
	ID          string           `json:"id"`
	Model       string           `json:"model"`
	Content     []jsontext.Value `json:"content"`
	StopReason  string           `json:"stop_reason"`
	Stop        *string          `json:"stop_sequence"`
	StopDetails *stopDetails     `json:"stop_details"`
	Usage       *usage           `json:"usage"`
}

// lenient is for data that is passed on as it is. Reading it only serves the
// books, and that is no reason to refuse an answer the client could use.
var lenient = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// DecodeUsage reads only what an answer cost.
func DecodeUsage(body []byte) (chat.Usage, error) {
	var m response
	if err := json.Unmarshal(body, &m, lenient); err != nil {
		return chat.Usage{}, &chat.Malformed{Why: "the answer is not valid: " + err.Error()}
	}
	if m.Usage == nil || m.Usage.Input == nil || m.Usage.Output == nil {
		return chat.Usage{}, &chat.Malformed{Why: "the answer has no usage"}
	}
	return m.Usage.merge(chat.Usage{}), nil
}

// DecodeResponse reads an answer that is going to be sent through the other API.
func DecodeResponse(body []byte, now int64) (*chat.Response, error) {
	var m response
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, &chat.Malformed{Why: "the answer is not valid: " + err.Error()}
	}
	if m.Usage == nil || m.Usage.Input == nil || m.Usage.Output == nil {
		return nil, &chat.Malformed{Why: "the answer has no usage"}
	}
	out := &chat.Response{ID: m.ID, Model: m.Model, Created: now, Usage: m.Usage.merge(chat.Usage{})}
	for _, c := range m.Content {
		var b struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input jsontext.Value `json:"input"`
		}
		if err := json.Unmarshal(c, &b); err != nil {
			return nil, &chat.Malformed{Why: "a content block is not valid: " + err.Error()}
		}
		switch b.Type {
		case "text":
			out.Parts = append(out.Parts, chat.Part{Text: b.Text})
		case "tool_use":
			if err := b.Input.Compact(); err != nil {
				return nil, &chat.Malformed{Why: "the input of a tool call is not valid: " + err.Error()}
			}
			out.Parts = append(out.Parts, chat.Part{Kind: chat.ToolCall, ID: b.ID, Name: b.Name, Args: b.Input})
		case "thinking", "redacted_thinking":
			// Chat Completions reports the number of reasoning tokens and nothing else.
		default:
			return nil, &chat.Unsupported{Why: "the answer contains a block of type " + b.Type + ", which has no equivalent"}
		}
	}
	if m.StopDetails != nil && m.StopDetails.Explanation != nil {
		out.Refusal = *m.StopDetails.Explanation
	}
	if m.Stop != nil {
		out.Stop = *m.Stop
	}
	var err error
	out.Reason, err = decodeReason(m.StopReason)
	return out, err
}

func decodeReason(s string) (chat.Reason, error) {
	switch s {
	case "end_turn":
		return chat.ReasonEnd, nil
	case "stop_sequence":
		return chat.ReasonStopSequence, nil
	case "max_tokens":
		return chat.ReasonLength, nil
	case "model_context_window_exceeded":
		return chat.ReasonContextFull, nil
	case "tool_use":
		return chat.ReasonTools, nil
	case "refusal":
		return chat.ReasonRefusal, nil
	case "schema_enforcement_failed":
		return 0, &chat.Unsupported{Why: "the answer does not match the requested schema (schema_enforcement_failed)"}
	}
	return 0, &chat.Unsupported{Why: "the answer ended with the reason " + s + ", which has no equivalent"}
}

func encodeReason(r chat.Reason) string {
	switch r {
	case chat.ReasonStopSequence:
		return "stop_sequence"
	case chat.ReasonLength:
		return "max_tokens"
	case chat.ReasonContextFull:
		return "model_context_window_exceeded"
	case chat.ReasonTools:
		return "tool_use"
	case chat.ReasonRefusal:
		return "refusal"
	}
	return "end_turn"
}

// EncodeResponse writes an answer that came through the other API.
func EncodeResponse(res *chat.Response) ([]byte, error) {
	reason := encodeReason(res.Reason)
	m := newResponse(res.ID, res.Model)
	m.StopReason, m.Usage = &reason, encodeUsage(res.Usage)
	if res.Reason == chat.ReasonStopSequence {
		m.StopSequence = &res.Stop
	}
	if res.Reason == chat.ReasonRefusal {
		m.StopDetails = refusal(res.Refusal)
	}
	for _, p := range res.Parts {
		if p.Kind == chat.ToolCall {
			m.Content = append(m.Content, responseBlock{Type: "tool_use", ID: p.ID, Name: p.Name, Input: p.Args})
		} else {
			m.Content = append(m.Content, responseBlock{Type: "text", Text: &p.Text, Cites: jsontext.Value("null")})
		}
	}
	return json.Marshal(m)
}

func newResponse(id, model string) wireResponse {
	return wireResponse{ID: id, Type: "message", Role: "assistant", Model: model, Content: []responseBlock{}, Usage: encodeUsage(chat.Usage{})}
}

func refusal(text string) *stopDetails {
	d := &stopDetails{Type: "refusal"}
	if text != "" {
		d.Explanation = &text
	}
	return d
}

type errorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Details *struct {
			Code string `json:"error_code"`
		} `json:"details,omitzero"`
	} `json:"error"`
	RequestID string `json:"request_id,omitzero"`
}

var kinds = []struct {
	kind   chat.FaultKind
	name   string
	status int
}{
	{chat.Invalid, "invalid_request_error", 400},
	{chat.Auth, "authentication_error", 401},
	{chat.Permission, "permission_error", 403},
	{chat.Permission, "billing_error", 402},
	{chat.NotFound, "not_found_error", 404},
	{chat.TooLarge, "request_too_large", 413},
	{chat.RateLimit, "rate_limit_error", 429},
	{chat.Budget, "rate_limit_error", 429},
	{chat.Internal, "api_error", 500},
	{chat.Timeout, "timeout_error", 504},
	{chat.Overloaded, "overloaded_error", 529},
}

// DecodeFault reads an error answer, or an error event if status is 0. The body
// may be anything, as it can come from a proxy in between.
func DecodeFault(status int, body []byte) *chat.Fault {
	f := &chat.Fault{Kind: chat.Internal, Message: http.StatusText(status)}
	switch {
	case status == 503:
		f.Kind = chat.Overloaded
	case status == 408:
		f.Kind = chat.Timeout
	case status >= 400 && status < 500:
		f.Kind = chat.Invalid
	}
	var e errorBody
	valid := json.Unmarshal(body, &e, lenient) == nil && e.Error.Type != ""
	for _, k := range kinds {
		if k.status == status || status == 0 && valid && k.name == e.Error.Type {
			f.Kind = k.kind
			break
		}
	}
	if valid {
		f.Message = e.Error.Message
		if e.Error.Details != nil {
			f.Code = e.Error.Details.Code
		}
	}
	// A spending limit stays reached until next month or until somebody pays.
	f.Final = f.Code == "enforced_spend_limit_reached"
	return f
}

// EncodeFault returns the status and the body for an error.
func EncodeFault(f *chat.Fault, requestID string) (int, []byte) {
	e := errorBody{Type: "error", RequestID: requestID}
	status := 500
	e.Error.Type, e.Error.Message = "api_error", f.Message
	for _, k := range kinds {
		if k.kind == f.Kind {
			status, e.Error.Type = k.status, k.name
			break
		}
	}
	body, err := json.Marshal(e)
	if err != nil { // The message is not valid UTF-8.
		e.Error.Message = "upstream error"
		body, _ = json.Marshal(e)
	}
	return status, body
}
