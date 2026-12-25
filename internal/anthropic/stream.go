package anthropic

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/sse"
)

type event struct {
	Type    string    `json:"type"`
	Index   int       `json:"index"`
	Message *response `json:"message"`
	Block   *struct {
		Type  string         `json:"type"`
		Text  string         `json:"text"`
		ID    string         `json:"id"`
		Name  string         `json:"name"`
		Input jsontext.Value `json:"input"`
	} `json:"content_block"`
	Delta *struct {
		Type        string       `json:"type"`
		Text        string       `json:"text"`
		JSON        string       `json:"partial_json"`
		Thinking    string       `json:"thinking"`
		StopReason  *string      `json:"stop_reason"`
		Stop        *string      `json:"stop_sequence"`
		StopDetails *stopDetails `json:"stop_details"`
	} `json:"delta"`
	Usage *usage `json:"usage"`
}

// StreamDecoder turns the events of an answer into chat events.
//
// With exact set, everything must be understood, because the events are all that
// the client gets to see. Without it, the original events are passed on, and the
// result only serves to follow what happens.
type StreamDecoder struct {
	exact   bool
	started bool
	reason  bool // the stop reason has arrived
	done    bool
	usage   chat.Usage
	final   bool // the usage is that of the whole answer

	kind  string // type of the open block
	index int
	tool  int // tool calls begun
	args  bool
	whole string // the complete input, if the first event of the block had it
}

func NewStreamDecoder(exact bool) *StreamDecoder { return &StreamDecoder{exact: exact} }

// Complete reports whether the stream may end here.
func (d *StreamDecoder) Complete() bool { return d.done }

// HasUsage reports whether the usage covers the whole answer.
func (d *StreamDecoder) HasUsage() bool { return d.final }

// End is for formats that may end without a mark. This one may not.
func (d *StreamDecoder) End() []chat.Event { return nil }

// Decode reads one block. An error means that the stream cannot be trusted.
func (d *StreamDecoder) Decode(ev sse.Event) ([]chat.Event, error) {
	if !ev.HasData {
		return []chat.Event{{Kind: chat.EventPing}}, nil
	}
	var e event
	opts := lenient
	if d.exact {
		opts = json.JoinOptions()
	}
	if err := json.Unmarshal(ev.Data, &e, opts); err != nil {
		return nil, &chat.Malformed{Why: "an event is not valid: " + err.Error()}
	}
	switch e.Type {
	case "ping":
		return []chat.Event{{Kind: chat.EventPing}}, nil
	case "error":
		return []chat.Event{{Kind: chat.EventFault, Fault: DecodeFault(0, ev.Data)}}, nil
	case "message_start":
		if e.Message == nil || d.started {
			return nil, &chat.Malformed{Why: "unexpected message_start"}
		}
		d.started = true
		out := []chat.Event{{Kind: chat.EventStart, ID: e.Message.ID, Model: e.Message.Model}}
		return append(out, d.count(e.Message.Usage)...), nil
	}
	if !d.started {
		return nil, &chat.Malformed{Why: "the stream does not begin with message_start"}
	}
	switch e.Type {
	case "content_block_start":
		return d.blockStart(e)
	case "content_block_delta":
		return d.blockDelta(e)
	case "content_block_stop":
		return d.blockStop(), nil
	case "message_delta":
		return d.messageDelta(e)
	case "message_stop":
		if d.exact && !d.reason {
			return nil, &chat.Malformed{Why: "the stream ended without a stop_reason"}
		}
		d.done = true
		return []chat.Event{{Kind: chat.EventEnd}}, nil
	}
	if d.exact {
		// New kinds of events may appear at any time, says the documentation, and
		// clients should tolerate them. Content comes in blocks, which are checked.
		return []chat.Event{{Kind: chat.EventPing}}, nil
	}
	return []chat.Event{{Kind: chat.EventOther}}, nil
}

func (d *StreamDecoder) count(u *usage) []chat.Event {
	if u == nil {
		return nil
	}
	d.usage = u.merge(d.usage)
	return []chat.Event{{Kind: chat.EventUsage, Usage: d.usage}}
}

func (d *StreamDecoder) blockStart(e event) ([]chat.Event, error) {
	if e.Block == nil {
		return nil, &chat.Malformed{Why: "content_block_start without a block"}
	}
	d.kind, d.index, d.args, d.whole = e.Block.Type, e.Index, false, ""
	switch d.kind {
	case "text":
		if e.Block.Text != "" {
			return []chat.Event{{Kind: chat.EventText, Text: e.Block.Text}}, nil
		}
		return nil, nil
	case "tool_use":
		if in := strings.TrimSpace(string(e.Block.Input)); in != "" && in != "{}" && in != "null" {
			d.whole = in
		}
		d.tool++
		return []chat.Event{{Kind: chat.EventToolStart, Tool: d.tool - 1, ID: e.Block.ID, Name: e.Block.Name}}, nil
	case "thinking", "redacted_thinking":
		return []chat.Event{{Kind: chat.EventThinking}}, nil
	}
	if d.exact {
		return nil, &chat.Unsupported{Why: "the answer contains a block of type " + d.kind + ", which has no equivalent"}
	}
	return []chat.Event{{Kind: chat.EventOther}}, nil
}

func (d *StreamDecoder) blockDelta(e event) ([]chat.Event, error) {
	if e.Delta == nil || d.exact && (d.kind == "" || e.Index != d.index) {
		return nil, &chat.Malformed{Why: "a delta does not belong to the open block"}
	}
	switch e.Delta.Type {
	case "text_delta":
		return []chat.Event{{Kind: chat.EventText, Text: e.Delta.Text}}, nil
	case "input_json_delta":
		if e.Delta.JSON == "" {
			return nil, nil
		}
		d.args = true
		return []chat.Event{{Kind: chat.EventToolArgs, Tool: d.tool - 1, Text: e.Delta.JSON}}, nil
	case "thinking_delta", "signature_delta":
		return []chat.Event{{Kind: chat.EventThinking, Text: e.Delta.Thinking}}, nil
	}
	if d.exact {
		return nil, &chat.Unsupported{Why: "the answer contains a " + e.Delta.Type + ", which has no equivalent"}
	}
	return []chat.Event{{Kind: chat.EventOther}}, nil
}

func (d *StreamDecoder) blockStop() []chat.Event {
	kind := d.kind
	d.kind = ""
	if kind != "tool_use" {
		return nil
	}
	var out []chat.Event
	if !d.args && d.whole != "" {
		out = append(out, chat.Event{Kind: chat.EventToolArgs, Tool: d.tool - 1, Text: d.whole})
	}
	return append(out, chat.Event{Kind: chat.EventToolEnd, Tool: d.tool - 1})
}

func (d *StreamDecoder) messageDelta(e event) ([]chat.Event, error) {
	var out []chat.Event
	if e.Delta != nil && e.Delta.StopReason != nil {
		reason, err := decodeReason(*e.Delta.StopReason)
		if err != nil && d.exact {
			return nil, err
		}
		d.reason = true
		// The documentation allows a tool call to stay open until the end.
		out = d.blockStop()
		if s := e.Delta.StopDetails; s != nil && s.Explanation != nil && *s.Explanation != "" {
			out = append(out, chat.Event{Kind: chat.EventRefusal, Text: *s.Explanation})
		}
		fin := chat.Event{Kind: chat.EventFinish, Reason: reason}
		if e.Delta.Stop != nil {
			fin.Stop = *e.Delta.Stop
		}
		out = append(out, fin)
	}
	if e.Usage != nil {
		d.final = true
	}
	return append(out, d.count(e.Usage)...), nil
}

// StreamEncoder writes chat events as events of this API.
type StreamEncoder struct {
	index   int
	open    string
	reason  chat.Reason
	stop    string
	refusal strings.Builder
	usage   chat.Usage
}

func NewStreamEncoder() *StreamEncoder { return &StreamEncoder{} }

type indexed struct {
	Type  string         `json:"type"`
	Index int            `json:"index"`
	Block *responseBlock `json:"content_block,omitzero"`
	Delta any            `json:"delta,omitzero"`
}

type textDelta struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type jsonDelta struct {
	Type string `json:"type"`
	JSON string `json:"partial_json"`
}

type finalDelta struct {
	Type  string `json:"type"`
	Delta struct {
		StopReason  string       `json:"stop_reason"`
		Stop        *string      `json:"stop_sequence"`
		StopDetails *stopDetails `json:"stop_details"`
		Container   *string      `json:"container"`
	} `json:"delta"`
	Usage wireUsage `json:"usage"`
}

func add(dst []byte, name string, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return dst, err
	}
	return sse.Append(dst, name, data), nil
}

func (e *StreamEncoder) begin(dst []byte, b responseBlock) ([]byte, error) {
	dst, err := e.close(dst)
	if err != nil {
		return dst, err
	}
	e.open = b.Type
	return add(dst, "content_block_start", indexed{Type: "content_block_start", Index: e.index, Block: &b})
}

func (e *StreamEncoder) close(dst []byte) ([]byte, error) {
	if e.open == "" {
		return dst, nil
	}
	e.open = ""
	e.index++
	return add(dst, "content_block_stop", indexed{Type: "content_block_stop", Index: e.index - 1})
}

// Encode adds what the client should see of an event.
func (e *StreamEncoder) Encode(dst []byte, ev chat.Event) ([]byte, error) {
	var err error
	switch ev.Kind {
	case chat.EventStart:
		// The other API tells the size of the prompt at the end. Until then it is 0,
		// and message_delta brings all numbers.
		return add(dst, "message_start", struct {
			Type    string       `json:"type"`
			Message wireResponse `json:"message"`
		}{"message_start", newResponse(ev.ID, ev.Model)})
	case chat.EventText:
		if e.open != "text" {
			empty := ""
			if dst, err = e.begin(dst, responseBlock{Type: "text", Text: &empty, Cites: jsontext.Value("null")}); err != nil {
				return dst, err
			}
		}
		return add(dst, "content_block_delta", indexed{Type: "content_block_delta", Index: e.index, Delta: textDelta{"text_delta", ev.Text}})
	case chat.EventToolStart:
		return e.begin(dst, responseBlock{Type: "tool_use", ID: ev.ID, Name: ev.Name, Input: jsontext.Value("{}")})
	case chat.EventToolArgs:
		return add(dst, "content_block_delta", indexed{Type: "content_block_delta", Index: e.index, Delta: jsonDelta{"input_json_delta", ev.Text}})
	case chat.EventToolEnd:
		return e.close(dst)
	case chat.EventRefusal:
		e.refusal.WriteString(ev.Text)
	case chat.EventFinish:
		e.reason, e.stop = ev.Reason, ev.Stop
	case chat.EventUsage:
		e.usage = ev.Usage
	case chat.EventThinking, chat.EventPing:
		return sse.Append(dst, "ping", []byte(`{"type":"ping"}`)), nil
	case chat.EventFault:
		_, body := EncodeFault(ev.Fault, "")
		return sse.Append(dst, "error", body), nil
	case chat.EventEnd:
		if dst, err = e.close(dst); err != nil {
			return dst, err
		}
		fin := finalDelta{Type: "message_delta", Usage: encodeUsage(e.usage)}
		fin.Delta.StopReason = encodeReason(e.reason)
		if e.reason == chat.ReasonStopSequence {
			fin.Delta.Stop = &e.stop
		}
		if e.reason == chat.ReasonRefusal {
			fin.Delta.StopDetails = refusal(e.refusal.String())
		}
		if dst, err = add(dst, "message_delta", fin); err != nil {
			return dst, err
		}
		return sse.Append(dst, "message_stop", []byte(`{"type":"message_stop"}`)), nil
	}
	return dst, nil
}
