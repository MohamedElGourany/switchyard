package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

type usage struct {
	Prompt     int64            `json:"prompt_tokens"`
	Completion int64            `json:"completion_tokens"`
	Total      int64            `json:"total_tokens"`
	PromptMore *promptDetails   `json:"prompt_tokens_details,omitzero"`
	OutputMore *completeDetails `json:"completion_tokens_details,omitzero"`
}

type promptDetails struct {
	Cached  int64 `json:"cached_tokens"`
	Written int64 `json:"cache_write_tokens,omitzero"`
}

type completeDetails struct {
	Reasoning int64 `json:"reasoning_tokens"`
}

// decode splits the prompt into its parts. Tokens read from and written to the
// provider's cache are included in prompt_tokens, and each has its own price.
func (u *usage) decode() chat.Usage {
	out := chat.Usage{Input: max(u.Prompt, 0), Output: max(u.Completion, 0)}
	if d := u.PromptMore; d != nil {
		out.CacheRead = min(max(d.Cached, 0), out.Input)
		out.Input -= out.CacheRead
		out.WriteShort = min(max(d.Written, 0), out.Input)
		out.Input -= out.WriteShort
	}
	if d := u.OutputMore; d != nil {
		out.Reasoning = max(d.Reasoning, 0)
	}
	return out
}

func encodeUsage(u chat.Usage) *usage {
	return &usage{
		Prompt: u.AllInput(), Completion: u.Output, Total: u.AllInput() + u.Output,
		PromptMore: &promptDetails{Cached: u.CacheRead, Written: u.WriteShort + u.WriteLong},
		OutputMore: &completeDetails{Reasoning: u.Reasoning},
	}
}

type completion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   *usage   `json:"usage"`
}

type choice struct {
	Index    int            `json:"index"`
	Message  message        `json:"message"`
	Logprobs jsontext.Value `json:"logprobs"`
	Finish   string         `json:"finish_reason"`
}

type message struct {
	Role    string     `json:"role"`
	Content *string    `json:"content"`
	Refusal *string    `json:"refusal"`
	Calls   []wireCall `json:"tool_calls,omitempty"`

	More map[string]jsontext.Value `json:",embed"`
}

// unknown refuses members of an answer that carry something this program does
// not translate. Reasoning text, which some servers add on their own, is left
// out: clients of the other API could not use it without its signature.
func unknown(more map[string]jsontext.Value) error {
	for name, v := range more {
		switch name {
		case "reasoning_content", "reasoning", "reasoning_details":
			continue
		}
		if s := string(v); s == "null" || s == "[]" || s == "{}" || s == `""` {
			continue
		}
		return &chat.Unsupported{Why: "the answer contains " + name + ", which has no equivalent"}
	}
	return nil
}

// lenient is for data that is passed on as it is. Reading it only serves the
// books, and that is no reason to refuse an answer the client could use.
var lenient = json.JoinOptions(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

// DecodeUsage reads only what an answer cost, from an answer that is passed on
// as it is.
func DecodeUsage(body []byte) (chat.Usage, error) {
	var c struct {
		Choices []jsontext.Value `json:"choices"`
		Usage   *usage           `json:"usage"`
	}
	if err := json.Unmarshal(body, &c, lenient); err != nil {
		return chat.Usage{}, &chat.Malformed{Why: "the answer is not valid: " + err.Error()}
	}
	if len(c.Choices) == 0 || c.Usage == nil {
		return chat.Usage{}, &chat.Malformed{Why: "the answer has no choices or no usage"}
	}
	return c.Usage.decode(), nil
}

// DecodeResponse reads an answer that is going to be sent through the other API.
func DecodeResponse(body []byte) (*chat.Response, error) {
	var c completion
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, &chat.Malformed{Why: "the answer is not valid: " + err.Error()}
	}
	if len(c.Choices) != 1 || c.Usage == nil {
		return nil, &chat.Malformed{Why: "the answer must have one choice and its usage"}
	}
	msg := c.Choices[0].Message
	if err := unknown(msg.More); err != nil {
		return nil, err
	}
	out := &chat.Response{ID: c.ID, Model: c.Model, Created: c.Created, Usage: c.Usage.decode()}
	if msg.Content != nil && *msg.Content != "" {
		out.Parts = append(out.Parts, chat.Part{Text: *msg.Content})
	}
	for _, call := range msg.Calls {
		p, err := callPart(call)
		if err != nil {
			return nil, err
		}
		out.Parts = append(out.Parts, p)
	}
	if msg.Refusal != nil {
		out.Refusal = *msg.Refusal
	}
	var err error
	out.Reason, err = decodeReason(c.Choices[0].Finish, len(msg.Calls) > 0, out.Refusal != "")
	return out, err
}

func callPart(call wireCall) (chat.Part, error) {
	if call.Type != "" && call.Type != "function" {
		return chat.Part{}, &chat.Unsupported{Why: "the model made a tool call of type " + call.Type}
	}
	args := jsontext.Value(call.Function.Args)
	if strings.TrimSpace(call.Function.Args) == "" {
		args = jsontext.Value("{}")
	}
	if !args.IsValid() || args.Kind() != '{' {
		return chat.Part{}, &chat.Unsupported{Why: "the model called " + call.Function.Name + " with arguments that are not a JSON object"}
	}
	return chat.Part{Kind: chat.ToolCall, ID: call.ID, Name: call.Function.Name, Args: args}, nil
}

func decodeReason(finish string, calls, refused bool) (chat.Reason, error) {
	switch finish {
	case "stop":
		if refused {
			return chat.ReasonRefusal, nil
		}
		if calls {
			// This is what the API says when the client forced a tool.
			return chat.ReasonTools, nil
		}
		return chat.ReasonEnd, nil
	case "length":
		return chat.ReasonLength, nil
	case "tool_calls":
		return chat.ReasonTools, nil
	case "content_filter":
		return chat.ReasonRefusal, nil
	}
	return 0, &chat.Unsupported{Why: "the answer ended with the unknown reason " + finish}
}

func encodeReason(r chat.Reason) string {
	switch r {
	case chat.ReasonLength, chat.ReasonContextFull:
		return "length"
	case chat.ReasonTools:
		return "tool_calls"
	case chat.ReasonRefusal:
		return "content_filter"
	}
	return "stop"
}

// EncodeResponse writes an answer that came through the other API.
func EncodeResponse(res *chat.Response) ([]byte, error) {
	msg := message{Role: "assistant"}
	var said strings.Builder
	for _, p := range res.Parts {
		if p.Kind == chat.ToolCall {
			msg.Calls = append(msg.Calls, wireCall{ID: p.ID, Type: "function", Function: wireFunction{p.Name, string(p.Args)}})
		} else {
			said.WriteString(p.Text)
		}
	}
	if said.Len() > 0 || len(msg.Calls) == 0 && res.Reason != chat.ReasonRefusal {
		s := said.String()
		msg.Content = &s
	}
	if res.Refusal != "" {
		msg.Refusal = &res.Refusal
	}
	return json.Marshal(completion{
		ID: res.ID, Object: "chat.completion", Created: res.Created, Model: res.Model,
		Choices: []choice{{Message: msg, Finish: encodeReason(res.Reason)}},
		Usage:   encodeUsage(res.Usage),
	})
}

type errorBody struct {
	Error struct {
		Message string         `json:"message"`
		Type    string         `json:"type"`
		Param   jsontext.Value `json:"param"`
		Code    jsontext.Value `json:"code"`
	} `json:"error"`
}

// DecodeFault reads an error answer. The body may be anything, as it can come
// from a proxy in between.
func DecodeFault(status int, body []byte) *chat.Fault {
	var e errorBody
	f := &chat.Fault{Kind: kindOf(status), Message: http.StatusText(status)}
	if json.Unmarshal(body, &e, lenient) == nil && e.Error.Message != "" {
		f.Message = e.Error.Message
		_ = json.Unmarshal(e.Error.Code, &f.Code) // A number stays unread.
		if status == 0 {
			f.Kind = kindOfType(e.Error.Type)
		}
	}
	switch f.Code {
	case "insufficient_quota", "organization_spend_limit_exceeded", "project_spend_limit_exceeded",
		"api_key_spend_limit_exceeded", "organization_usage_limit_exceeded", "credit_balance_exhausted":
		f.Final = true
	}
	return f
}

func kindOf(status int) chat.FaultKind {
	switch status {
	case 400, 422:
		return chat.Invalid
	case 401:
		return chat.Auth
	case 402, 403:
		return chat.Permission
	case 404:
		return chat.NotFound
	case 413:
		return chat.TooLarge
	case 429:
		return chat.RateLimit
	case 503, 529:
		return chat.Overloaded
	case 408, 504:
		return chat.Timeout
	}
	if status >= 400 && status < 500 {
		return chat.Invalid
	}
	return chat.Internal
}

// kindOfType is for errors in a stream, which have no status.
func kindOfType(t string) chat.FaultKind {
	switch t {
	case "invalid_request_error":
		return chat.Invalid
	case "rate_limit_error", "insufficient_quota":
		return chat.RateLimit
	case "service_unavailable_error":
		return chat.Overloaded
	}
	return chat.Internal
}

// EncodeFault returns the status and the body for an error.
func EncodeFault(f *chat.Fault) (int, []byte) {
	status, kind, code := 500, "server_error", ""
	switch f.Kind {
	case chat.Invalid:
		status, kind = 400, "invalid_request_error"
	case chat.Auth:
		status, kind, code = 401, "invalid_request_error", "invalid_api_key"
	case chat.Permission:
		status, kind = 403, "invalid_request_error"
	case chat.NotFound:
		status, kind, code = 404, "invalid_request_error", "model_not_found"
	case chat.TooLarge:
		status, kind = 413, "invalid_request_error"
	case chat.RateLimit:
		status, kind, code = 429, "rate_limit_error", "rate_limit_exceeded"
	case chat.Budget:
		status, kind, code = 429, "insufficient_quota", "insufficient_quota"
	case chat.Overloaded:
		status, kind = 503, "service_unavailable_error"
	case chat.Timeout:
		status, kind = 504, "server_error"
	case chat.Internal:
		status = 502
	}
	if f.Code != "" {
		code = f.Code
	}
	var e errorBody
	e.Error.Message, e.Error.Type = f.Message, kind
	if code != "" {
		e.Error.Code, _ = jsontext.AppendQuote(nil, code)
	}
	body, err := json.Marshal(e)
	if err != nil { // The message is not valid UTF-8.
		e.Error.Message, e.Error.Code = "upstream error", nil
		body, _ = json.Marshal(e)
	}
	return status, body
}
