package openai

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/sse"
)

type chunk struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []chunkChoice   `json:"choices"`
	Usage   jsontext.Value  `json:"usage,omitzero"`
	Error   *jsontext.Value `json:"error,omitzero"`
}

type chunkChoice struct {
	Index  int     `json:"index"`
	Delta  delta   `json:"delta"`
	Finish *string `json:"finish_reason"`
}

type delta struct {
	Role    string     `json:"role,omitzero"`
	Content *string    `json:"content,omitzero"`
	Refusal *string    `json:"refusal,omitzero"`
	Calls   []wireCall `json:"tool_calls,omitempty"`

	More map[string]jsontext.Value `json:",embed"`
}

// StreamDecoder turns the chunks of an answer into events.
//
// With exact set, everything must be understood, because the events are all that
// the client gets to see. Without it, the chunks themselves are passed on, and
// the events only serve to follow what happens.
type StreamDecoder struct {
	exact    bool
	started  bool
	finished bool
	done     bool

	calls    int  // tool calls seen so far
	open     bool // the last of them can still get arguments
	refused  bool
	reason   string
	hasUsage bool
}

func NewStreamDecoder(exact bool) *StreamDecoder { return &StreamDecoder{exact: exact} }

// Complete reports whether the stream may end here. Some servers leave out the
// closing [DONE], so a finished choice counts, too.
func (d *StreamDecoder) Complete() bool { return d.done || d.finished }

// HasUsage reports whether the provider has said what the answer cost.
func (d *StreamDecoder) HasUsage() bool { return d.hasUsage }

// UsageOnly reports whether a block is the extra chunk that carries the usage.
// Clients that did not ask for it must not see it.
func UsageOnly(ev sse.Event) bool {
	var c struct {
		Choices []jsontext.Value `json:"choices"`
		Usage   jsontext.Value   `json:"usage"`
	}
	return json.Unmarshal(ev.Data, &c, lenient) == nil && c.Choices != nil && len(c.Choices) == 0 &&
		len(c.Usage) > 0 && c.Usage.Kind() == '{'
}

// End closes a stream that ended without [DONE].
func (d *StreamDecoder) End() []chat.Event {
	if d.done || !d.finished {
		return nil
	}
	d.done = true
	return []chat.Event{{Kind: chat.EventEnd}}
}

// Decode reads one block. An error means that the stream cannot be trusted.
func (d *StreamDecoder) Decode(ev sse.Event) ([]chat.Event, error) {
	if !ev.HasData {
		return []chat.Event{{Kind: chat.EventPing}}, nil
	}
	if string(ev.Data) == "[DONE]" {
		if d.exact && !d.finished {
			return nil, &chat.Malformed{Why: "the stream ended without a finish_reason"}
		}
		d.finished = true
		return d.End(), nil
	}
	var c chunk
	opts := lenient
	if d.exact {
		opts = json.JoinOptions()
	}
	if err := json.Unmarshal(ev.Data, &c, opts); err != nil {
		return nil, &chat.Malformed{Why: "a chunk is not valid: " + err.Error()}
	}
	if c.Error != nil || ev.Name == "error" {
		return []chat.Event{{Kind: chat.EventFault, Fault: DecodeFault(0, ev.Data)}}, nil
	}
	var out []chat.Event
	if !d.started {
		d.started = true
		out = append(out, chat.Event{Kind: chat.EventStart, ID: c.ID, Model: c.Model})
	}
	for _, ch := range c.Choices {
		events, err := d.choice(ch)
		if err != nil {
			return nil, err
		}
		out = append(out, events...)
	}
	if len(c.Usage) > 0 && c.Usage.Kind() == '{' {
		var u usage
		if err := json.Unmarshal(c.Usage, &u); err != nil {
			return nil, &chat.Malformed{Why: "the usage is not valid: " + err.Error()}
		}
		d.hasUsage = true
		out = append(out, chat.Event{Kind: chat.EventUsage, Usage: u.decode()})
	}
	return out, nil
}

func (d *StreamDecoder) choice(ch chunkChoice) ([]chat.Event, error) {
	if d.exact && ch.Index != 0 {
		return nil, &chat.Unsupported{Why: "the answer has more than one choice"}
	}
	var out []chat.Event
	if d.exact {
		if err := unknown(ch.Delta.More); err != nil {
			return nil, err
		}
	}
	if s := ch.Delta.Content; s != nil && *s != "" {
		out = append(d.closeCall(out), chat.Event{Kind: chat.EventText, Text: *s})
	}
	for name, v := range ch.Delta.More {
		if strings.HasPrefix(name, "reasoning") && v.Kind() == '"' {
			out = append(out, chat.Event{Kind: chat.EventThinking})
		}
	}
	if s := ch.Delta.Refusal; s != nil && *s != "" {
		d.refused = true
		out = append(out, chat.Event{Kind: chat.EventRefusal, Text: *s})
	}
	for i, call := range ch.Delta.Calls {
		index := i
		if call.Index != nil {
			index = *call.Index
		}
		if !d.exact {
			out = append(out, chat.Event{Kind: chat.EventToolArgs, Tool: index, Text: call.Function.Name + call.Function.Args})
			continue
		}
		switch {
		case index == d.calls:
			if call.Function.Name == "" {
				return nil, &chat.Unsupported{Why: "a tool call began without a name"}
			}
			if call.Type != "" && call.Type != "function" {
				return nil, &chat.Unsupported{Why: "the model made a tool call of type " + call.Type}
			}
			out = d.closeCall(out)
			id := call.ID
			if id == "" {
				id = fmt.Sprintf("call_%d", index)
			}
			d.calls, d.open = d.calls+1, true
			out = append(out, chat.Event{Kind: chat.EventToolStart, Tool: index, ID: id, Name: call.Function.Name})
		case index != d.calls-1 || !d.open:
			// The other API sends one block after the other. The arguments of this
			// call have been closed already, and holding back all later calls just in
			// case would undo the streaming for everybody.
			return nil, &chat.Unsupported{Why: "the arguments of several tool calls arrived mixed"}
		}
		if call.Function.Args != "" {
			out = append(out, chat.Event{Kind: chat.EventToolArgs, Tool: index, Text: call.Function.Args})
		}
	}
	if ch.Finish != nil && *ch.Finish != "" {
		out = d.closeCall(out)
		reason, err := decodeReason(*ch.Finish, d.calls > 0, d.refused)
		if err != nil && d.exact {
			return nil, err
		}
		d.finished = true
		out = append(out, chat.Event{Kind: chat.EventFinish, Reason: reason})
	}
	return out, nil
}

func (d *StreamDecoder) closeCall(out []chat.Event) []chat.Event {
	if d.open {
		d.open = false
		out = append(out, chat.Event{Kind: chat.EventToolEnd, Tool: d.calls - 1})
	}
	return out
}

// StreamEncoder writes events as chunks.
type StreamEncoder struct {
	created      int64
	includeUsage bool

	id, model string
	args      strings.Builder // of the open tool call, to notice when there are none
	reason    chat.Reason
	usage     chat.Usage
}

func NewStreamEncoder(created int64, includeUsage bool) *StreamEncoder {
	return &StreamEncoder{created: created, includeUsage: includeUsage}
}

func (e *StreamEncoder) chunk(dst []byte, choices []chunkChoice, u jsontext.Value) ([]byte, error) {
	if e.includeUsage && u == nil {
		u = jsontext.Value("null")
	}
	data, err := json.Marshal(chunk{ID: e.id, Object: "chat.completion.chunk", Created: e.created, Model: e.model, Choices: choices, Usage: u})
	if err != nil {
		return dst, err
	}
	return sse.Append(dst, "", data), nil
}

func (e *StreamEncoder) delta(dst []byte, d delta) ([]byte, error) {
	return e.chunk(dst, []chunkChoice{{Delta: d}}, nil)
}

// Encode adds what the client should see of an event.
func (e *StreamEncoder) Encode(dst []byte, ev chat.Event) ([]byte, error) {
	switch ev.Kind {
	case chat.EventStart:
		e.id, e.model = ev.ID, ev.Model
		empty := ""
		return e.delta(dst, delta{Role: "assistant", Content: &empty})
	case chat.EventText:
		return e.delta(dst, delta{Content: &ev.Text})
	case chat.EventToolStart:
		e.args.Reset()
		return e.delta(dst, delta{Calls: []wireCall{{Index: &ev.Tool, ID: ev.ID, Type: "function", Function: wireFunction{Name: ev.Name}}}})
	case chat.EventToolArgs:
		e.args.WriteString(ev.Text)
		return e.delta(dst, delta{Calls: []wireCall{{Index: &ev.Tool, Function: wireFunction{Args: ev.Text}}}})
	case chat.EventToolEnd:
		if e.args.Len() == 0 {
			// A tool without parameters. Here the arguments must still be an object.
			return e.delta(dst, delta{Calls: []wireCall{{Index: &ev.Tool, Function: wireFunction{Args: "{}"}}}})
		}
	case chat.EventRefusal:
		return e.delta(dst, delta{Refusal: &ev.Text})
	case chat.EventFinish:
		e.reason = ev.Reason
	case chat.EventUsage:
		e.usage = ev.Usage
	case chat.EventThinking, chat.EventPing:
		return append(dst, ": still working\n\n"...), nil
	case chat.EventFault:
		_, body := EncodeFault(ev.Fault)
		return sse.Append(dst, "", body), nil
	case chat.EventEnd:
		finish := encodeReason(e.reason)
		dst, err := e.chunk(dst, []chunkChoice{{Finish: &finish}}, nil)
		if err != nil {
			return dst, err
		}
		if e.includeUsage {
			u, err := json.Marshal(encodeUsage(e.usage))
			if err != nil {
				return dst, err
			}
			if dst, err = e.chunk(dst, []chunkChoice{}, u); err != nil {
				return dst, err
			}
		}
		return sse.Append(dst, "", []byte("[DONE]")), nil
	}
	return dst, nil
}
