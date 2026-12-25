package codec

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/sse"
)

// convert runs a whole stream through a decoder and an encoder.
func convert(from, to chat.Format, in []byte, includeUsage bool) ([]byte, error) {
	r := sse.NewReader(bytes.NewReader(in), 1<<20)
	dec, enc := NewStreamDecoder(from, true), NewStreamEncoder(to, 1700000000, includeUsage)
	var out []byte
	write := func(events []chat.Event) (err error) {
		for _, ev := range events {
			if out, err = enc.Encode(out, ev); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		ev, err := r.Next()
		if err == io.EOF {
			if err := write(dec.End()); err != nil {
				return out, err
			}
			if !dec.Complete() {
				return out, io.ErrUnexpectedEOF
			}
			return out, nil
		}
		if err != nil {
			return out, err
		}
		events, err := dec.Decode(ev)
		if err != nil {
			return out, err
		}
		if err := write(events); err != nil {
			return out, err
		}
	}
}

func lines(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), "\t", "") + "\n\n" }

func TestStreamAnthropicToOpenAI(t *testing.T) {
	in := lines(`event: message_start
	data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":25,"cache_read_input_tokens":100,"output_tokens":1}}}

	event: content_block_start
	data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

	event: content_block_delta
	data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"abc"}}

	event: content_block_stop
	data: {"type":"content_block_stop","index":0}

	event: ping
	data: {"type":"ping"}

	event: content_block_start
	data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

	event: content_block_delta
	data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Let me look."}}

	event: content_block_stop
	data: {"type":"content_block_stop","index":1}

	event: content_block_start
	data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"weather","input":{}}}

	event: content_block_delta
	data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":""}}

	event: content_block_delta
	data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\": \"Be"}}

	event: content_block_delta
	data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"rn\"}"}}

	event: content_block_stop
	data: {"type":"content_block_stop","index":2}

	event: content_block_start
	data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"now","input":{}}}

	event: content_block_stop
	data: {"type":"content_block_stop","index":3}

	event: message_delta
	data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":40,"output_tokens_details":{"thinking_tokens":12}}}

	event: message_stop
	data: {"type":"message_stop"}`)
	head := `data: {"id":"msg_1","object":"chat.completion.chunk","created":1700000000,"model":"claude","choices":[{"index":0,"delta":`
	want := head + `{"role":"assistant","content":""},"finish_reason":null}],"usage":null}

: still working

: still working

: still working

` + head + `{"content":"Let me look."},"finish_reason":null}],"usage":null}

` + head + `{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"weather","arguments":""}}]},"finish_reason":null}],"usage":null}

` + head + `{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\": \"Be"}}]},"finish_reason":null}],"usage":null}

` + head + `{"tool_calls":[{"index":0,"function":{"arguments":"rn\"}"}}]},"finish_reason":null}],"usage":null}

` + head + `{"tool_calls":[{"index":1,"id":"toolu_2","type":"function","function":{"name":"now","arguments":""}}]},"finish_reason":null}],"usage":null}

` + head + `{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]},"finish_reason":null}],"usage":null}

` + head + `{},"finish_reason":"tool_calls"}],"usage":null}

data: {"id":"msg_1","object":"chat.completion.chunk","created":1700000000,"model":"claude","choices":[],"usage":{"prompt_tokens":125,"completion_tokens":40,"total_tokens":165,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":12}}}

data: [DONE]

`
	got, err := convert(chat.Anthropic, chat.OpenAI, []byte(in), true)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	got, err = convert(chat.Anthropic, chat.OpenAI, []byte(in), false)
	if err != nil || bytes.Contains(got, []byte("usage")) {
		t.Errorf("usage nobody asked for, or %v:\n%s", err, got)
	}
}

func TestStreamOpenAIToAnthropic(t *testing.T) {
	in := lines(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"role":"assistant","content":"","refusal":null},"finish_reason":null}],"usage":null,"obfuscation":"xx"}

	data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}],"usage":null}

	data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"f","arguments":""}}]},"finish_reason":null}],"usage":null}

	data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":null}],"usage":null}

	data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":null}

	data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107,"prompt_tokens_details":{"cached_tokens":60,"cache_write_tokens":10}}}

	data: [DONE]`)
	const none = `"cache_creation":null,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"inference_geo":null,"input_tokens":0,"output_tokens":0,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":null,"service_tier":null,"speed":null`
	want := `event: message_start
data: {"type":"message_start","message":{"id":"c1","type":"message","role":"assistant","model":"gpt","content":[],"stop_reason":null,"stop_sequence":null,"stop_details":null,"container":null,"diagnostics":null,"usage":{` + none + `}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","citations":null}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_a","name":"f","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null,"stop_details":null,"container":null},"usage":{"cache_creation":null,"cache_creation_input_tokens":10,"cache_read_input_tokens":60,"inference_geo":null,"input_tokens":30,"output_tokens":7,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":null,"service_tier":null,"speed":null}}

event: message_stop
data: {"type":"message_stop"}

`
	got, err := convert(chat.OpenAI, chat.Anthropic, []byte(in), false)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func oaiChunk(choice string) string {
	return `data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"g","choices":[` + choice + `]}` + "\n\n"
}

// What cannot be said in the other API must end the stream, not vanish from it.
func TestStreamRefusals(t *testing.T) {
	start := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"c\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	for name, tc := range map[string]struct {
		from chat.Format
		in   string
		want string
	}{
		"mixed calls": {chat.OpenAI, oaiChunk(`{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{"}},{"index":1,"id":"b","function":{"name":"g","arguments":"{"}}]}}`) +
			oaiChunk(`{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}`), "arrived mixed"},
		"two choices":       {chat.OpenAI, oaiChunk(`{"index":1,"delta":{"content":"x"}}`), "more than one choice"},
		"audio":             {chat.OpenAI, oaiChunk(`{"index":0,"delta":{"audio":{"id":"x"}}}`), "contains audio"},
		"unknown finish":    {chat.OpenAI, oaiChunk(`{"index":0,"delta":{},"finish_reason":"tired"}`), "tired"},
		"done too early":    {chat.OpenAI, oaiChunk(`{"index":0,"delta":{"content":"x"}}`) + "data: [DONE]\n\n", "without a finish_reason"},
		"not JSON":          {chat.OpenAI, "data: {\n\n", "not valid"},
		"half a character":  {chat.OpenAI, oaiChunk(`{"index":0,"delta":{"content":"\ud83d"}}`), "not valid"},
		"cut":               {chat.OpenAI, oaiChunk(`{"index":0,"delta":{"content":"x"}}`), "EOF"},
		"server tool":       {chat.Anthropic, start + "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"server_tool_use\"}}\n\n", "server_tool_use"},
		"paused turn":       {chat.Anthropic, start + "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"pause_turn\"},\"usage\":{\"output_tokens\":1}}\n\n", "pause_turn"},
		"no stop reason":    {chat.Anthropic, start + "data: {\"type\":\"message_stop\"}\n\n", "without a stop_reason"},
		"no start":          {chat.Anthropic, "data: {\"type\":\"message_stop\"}\n\n", "message_start"},
		"cut, other format": {chat.Anthropic, start, "EOF"},
		"citations": {chat.Anthropic, start + "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\"}}\n\n", "citations_delta"},
	} {
		to := chat.Anthropic
		if tc.from == to {
			to = chat.OpenAI
		}
		out, err := convert(tc.from, to, []byte(tc.in), false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q. Output:\n%s", name, err, tc.want, out)
		}
	}
}

// assemble puts an answer together the way a client does.
func assemble(events []chat.Event) *chat.Response {
	res := &chat.Response{}
	for _, ev := range events {
		switch ev.Kind {
		case chat.EventStart:
			res.ID, res.Model = ev.ID, ev.Model
		case chat.EventText:
			if n := len(res.Parts); n > 0 && res.Parts[n-1].Kind == chat.Text {
				res.Parts[n-1].Text += ev.Text
			} else {
				res.Parts = append(res.Parts, chat.Part{Text: ev.Text})
			}
		case chat.EventToolStart:
			res.Parts = append(res.Parts, chat.Part{Kind: chat.ToolCall, ID: ev.ID, Name: ev.Name})
		case chat.EventToolArgs:
			p := &res.Parts[len(res.Parts)-1]
			p.Args = append(p.Args, ev.Text...)
		case chat.EventRefusal:
			res.Refusal += ev.Text
		case chat.EventFinish:
			res.Reason, res.Stop = ev.Reason, ev.Stop
		case chat.EventUsage:
			res.Usage = ev.Usage
		}
	}
	for i := range res.Parts {
		if res.Parts[i].Kind == chat.ToolCall && len(res.Parts[i].Args) == 0 {
			res.Parts[i].Args = jsontext.Value("{}")
		}
	}
	return res
}

func read(t testing.TB, f chat.Format, in []byte) *chat.Response {
	t.Helper()
	r, dec := sse.NewReader(bytes.NewReader(in), 1<<20), NewStreamDecoder(f, true)
	var all []chat.Event
	for {
		ev, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		events, err := dec.Decode(ev)
		if err != nil {
			t.Fatalf("%v in\n%s", err, in)
		}
		all = append(all, events...)
	}
	if !dec.Complete() {
		t.Fatalf("not complete:\n%s", in)
	}
	return assemble(all)
}

// A random answer, streamed in random pieces, must be the same answer after it
// was translated, and the same as the translation of the answer in one piece.
func TestStreamKeepsTheAnswer(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))
	words := []string{"a", "é", "🚂 ", "\n\n", "data: ", "\"", "\\", "\x00", "</script>", "\u2028", "event: x\r"}
	for i := range 3000 {
		res := &chat.Response{ID: fmt.Sprint("id", i), Model: "m", Created: 1700000000}
		text := func() string {
			var b strings.Builder
			for range 1 + rng.IntN(5) {
				b.WriteString(words[rng.IntN(len(words))])
			}
			return b.String()
		}
		if rng.IntN(3) > 0 {
			res.Parts = append(res.Parts, chat.Part{Text: text()})
		}
		for c := range rng.IntN(3) {
			args, _ := jsontext.AppendQuote([]byte(`{"x":`), text())
			res.Parts = append(res.Parts, chat.Part{Kind: chat.ToolCall, ID: fmt.Sprint("c", c), Name: "f", Args: append(args, '}')})
		}
		if n := len(res.Parts); n == 0 || res.Parts[n-1].Kind == chat.Text {
			res.Reason = []chat.Reason{chat.ReasonEnd, chat.ReasonLength, chat.ReasonRefusal}[rng.IntN(3)]
		} else {
			res.Reason = chat.ReasonTools
		}
		if res.Reason == chat.ReasonRefusal {
			res.Refusal = text()
		}
		res.Usage = chat.Usage{Input: rng.Int64N(1000), CacheRead: rng.Int64N(1000), WriteShort: rng.Int64N(1000), Output: rng.Int64N(1000), Reasoning: rng.Int64N(9)}

		for _, from := range []chat.Format{chat.OpenAI, chat.Anthropic} {
			to := chat.OpenAI
			if from == to {
				to = chat.Anthropic
			}
			var in []byte
			enc := NewStreamEncoder(from, res.Created, true)
			emit := func(ev chat.Event) { in, _ = enc.Encode(in, ev) }
			pieces := func(kind chat.EventKind, tool int, s string) {
				for len(s) > 0 {
					n := 1 + rng.IntN(len(s))
					for n < len(s) && s[n]&0xC0 == 0x80 {
						n++
					}
					emit(chat.Event{Kind: kind, Tool: tool, Text: s[:n]})
					s = s[n:]
				}
			}
			emit(chat.Event{Kind: chat.EventStart, ID: res.ID, Model: res.Model})
			tool := 0
			for _, p := range res.Parts {
				if p.Kind == chat.Text {
					pieces(chat.EventText, 0, p.Text)
					continue
				}
				emit(chat.Event{Kind: chat.EventToolStart, Tool: tool, ID: p.ID, Name: p.Name})
				pieces(chat.EventToolArgs, tool, string(p.Args))
				emit(chat.Event{Kind: chat.EventToolEnd, Tool: tool})
				tool++
			}
			if res.Refusal != "" {
				pieces(chat.EventRefusal, 0, res.Refusal)
			}
			emit(chat.Event{Kind: chat.EventFinish, Reason: res.Reason})
			emit(chat.Event{Kind: chat.EventUsage, Usage: res.Usage})
			emit(chat.Event{Kind: chat.EventEnd})

			out, err := convert(from, to, in, true)
			if err != nil {
				t.Fatalf("%v\n%s", err, in)
			}
			got := read(t, to, out)
			got.Created = res.Created
			if !reflect.DeepEqual(got, res) {
				t.Fatalf("%s to %s\n got %+v\nwant %+v\n%s", from, to, got, res, out)
			}

			whole, err := EncodeResponse(from, res)
			if err != nil {
				t.Fatal(err)
			}
			body, usage, err := Response(from, to, whole, res.Created)
			if err != nil {
				t.Fatal(err)
			}
			if usage != res.Usage {
				t.Fatalf("usage %+v, want %+v", usage, res.Usage)
			}
			again, err := decodeWhole(to, body)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again, res) {
				t.Fatalf("in one piece, %s to %s\n got %+v\nwant %+v\n%s", from, to, again, res, body)
			}
		}
	}
}

func TestFaultsBetweenFormats(t *testing.T) {
	for _, tc := range []struct {
		from   chat.Format
		status int
		body   string
		kind   chat.FaultKind
		final  bool
		oai    int // status for clients of each API
		ant    int
	}{
		{chat.Anthropic, 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, chat.Overloaded, false, 503, 529},
		{chat.Anthropic, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"cap","details":{"error_code":"enforced_spend_limit_reached"}}}`, chat.RateLimit, true, 429, 429},
		{chat.Anthropic, 0, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, chat.Overloaded, false, 503, 529},
		{chat.OpenAI, 429, `{"error":{"message":"You exceeded your quota","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`, chat.RateLimit, true, 429, 429},
		{chat.OpenAI, 503, `<html>bad gateway</html>`, chat.Overloaded, false, 503, 529},
		{chat.OpenAI, 400, `{"error":{"message":"no","type":"invalid_request_error","param":"x","code":17}}`, chat.Invalid, false, 400, 400},
	} {
		f := DecodeFault(tc.from, tc.status, []byte(tc.body))
		if f.Kind != tc.kind || f.Final != tc.final || f.Message == "" {
			t.Errorf("%s became %+v", tc.body, f)
		}
		if status, _ := EncodeFault(chat.OpenAI, f, "r"); status != tc.oai {
			t.Errorf("%s: status %d for OpenAI clients", tc.body, status)
		}
		if status, body := EncodeFault(chat.Anthropic, f, "r"); status != tc.ant || !bytes.Contains(body, []byte(`"request_id":"r"`)) {
			t.Errorf("%s: status %d for Anthropic clients: %s", tc.body, status, body)
		}
	}
}

func FuzzStream(f *testing.F) {
	f.Add(true, []byte(oaiChunk(`{"index":0,"delta":{"content":"x","tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}`)+"data: [DONE]\n\n"))
	f.Add(false, []byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"c\",\"usage\":{\"input_tokens\":1}}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Fuzz(func(t *testing.T, fromOpenAI bool, in []byte) {
		from, to := chat.Anthropic, chat.OpenAI
		if fromOpenAI {
			from, to = to, from
		}
		// The decoder for streams that are passed on must cope with anything, too.
		r, loose := sse.NewReader(bytes.NewReader(in), 1<<20), NewStreamDecoder(from, false)
		for {
			ev, err := r.Next()
			if err != nil {
				break
			}
			loose.Decode(ev)
		}
		out, err := convert(from, to, in, true)
		if err != nil || bytes.Contains(out, []byte(`"error":{`)) {
			return
		}
		// Whatever was accepted must be a stream that the other side can read.
		if _, err := convert(to, from, out, true); err != nil {
			var u *chat.Unsupported
			if errors.As(err, &u) {
				return
			}
			t.Fatalf("%v\nin:\n%s\nout:\n%s", err, in, out)
		}
	})
}
