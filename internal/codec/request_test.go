package codec

import (
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

// same compares JSON without regard to the order of members.
func same(t testing.TB, got, want string) {
	t.Helper()
	canon := func(s string) string {
		v := jsontext.Value(s)
		if err := v.Canonicalize(); err != nil {
			t.Fatalf("%v in %s", err, s)
		}
		return string(v)
	}
	if g, w := canon(got), canon(want); g != w {
		t.Errorf("\n got %s\nwant %s", g, w)
	}
}

const pdf = "JVBERi0="

func TestOpenAIToAnthropic(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`},
		{"settings", `{"model":"m","messages":[{"role":"developer","content":"be brief"},{"role":"system","content":[{"type":"text","text":"be kind"}]},{"role":"user","content":"hi"}],
			"max_completion_tokens":10,"temperature":0.20,"top_p":0.9,"stop":"END","user":"u1","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"high",
			"n":1,"logprobs":false,"frequency_penalty":0,"service_tier":"auto","store":null,"modalities":["text"]}`,
			`{"model":"real","max_tokens":10,"temperature":0.20,"top_p":0.9,"stop_sequences":["END"],"stream":true,"metadata":{"user_id":"u1"},"output_config":{"effort":"high"},
			"system":[{"type":"text","text":"be brief"},{"type":"text","text":"be kind"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`},
		{"images and files", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},
			{"type":"image_url","image_url":{"url":"https://example.com/a.jpg","detail":"auto"}},{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,` + pdf + `"}}]}]}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},
			{"type":"image","source":{"type":"url","url":"https://example.com/a.jpg"}},{"type":"document","title":"a.pdf","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}}]}]}`},
		// Results of parallel calls and what the user says next become one message.
		{"tools", `{"model":"m","messages":[{"role":"user","content":"weather?"},
			{"role":"assistant","content":"","refusal":null,"annotations":[],"tool_calls":[{"id":"c1","type":"function","function":{"name":"w","arguments":"{\"city\": \"Bern\"}"}},{"id":"c2","type":"function","function":{"name":"now","arguments":""}}]},
			{"role":"tool","tool_call_id":"c1","content":"rain"},{"role":"tool","tool_call_id":"c2","content":[{"type":"text","text":"noon"}]},{"role":"user","content":"and?"}],
			"tools":[{"type":"function","function":{"name":"w","description":"d","parameters":{"type":"object"},"strict":true}},{"type":"function","function":{"name":"now"}}],"tool_choice":"required","parallel_tool_calls":false}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"weather?"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"w","input":{"city":"Bern"}},{"type":"tool_use","id":"c2","name":"now","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"rain"}]},{"type":"tool_result","tool_use_id":"c2","content":[{"type":"text","text":"noon"}]},{"type":"text","text":"and?"}]}],
			"tools":[{"name":"w","description":"d","input_schema":{"type":"object"},"strict":true},{"name":"now","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`},
		{"one tool without a choice", `{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"w"}}],"parallel_tool_calls":false}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"tools":[{"name":"w","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`},
		{"named tool", `{"model":"m","messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"function","function":{"name":"w"}}}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"tool_choice":{"type":"tool","name":"w"}}`},
		{"structured output", `{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_schema","json_schema":{"name":"n","strict":true,"schema":{"type":"object","additionalProperties":false}}}}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false}}}}`},
		{"system message on the way", `{"model":"m","messages":[{"role":"user","content":"x"},{"role":"system","content":"now in French"}]}`,
			`{"model":"real","max_tokens":4096,"messages":[{"role":"user","content":[{"type":"text","text":"x"}]},{"role":"system","content":[{"type":"text","text":"now in French"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := Request(chat.OpenAI, chat.Anthropic, []byte(tc.in), Options{Model: "real", MaxTokens: 4096})
			if err != nil {
				t.Fatal(err)
			}
			same(t, string(got), tc.want)
		})
	}
}

func TestAnthropicToOpenAI(t *testing.T) {
	for _, tc := range []struct{ name, in, want, note string }{
		{"plain", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"real","max_completion_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, ""},
		{"settings", `{"model":"m","max_tokens":5,"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],
			"temperature":0,"top_p":0.5,"stop_sequences":["X"],"metadata":{"user_id":"u"},"stream":true,"thinking":{"type":"adaptive"},"output_config":{"effort":"low","format":{"type":"json_schema","schema":{"type":"object"}}}}`,
			`{"model":"real","max_completion_tokens":5,"messages":[{"role":"system","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},{"role":"user","content":"hi"}],
			"temperature":0,"top_p":0.5,"stop":["X"],"safety_identifier":"u","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"low",
			"response_format":{"type":"json_schema","json_schema":{"name":"response","strict":true,"schema":{"type":"object"}}}}`, "stop_reason will be end_turn"},
		{"media", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"image","source":{"type":"url","url":"https://e/x"}},
			{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}},{"type":"text","text":"?"}]}]}`,
			`{"model":"real","max_completion_tokens":5,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"https://e/x"}},
			{"type":"file","file":{"filename":"document.pdf","file_data":"data:application/pdf;base64,` + pdf + `"}},{"type":"text","text":"?"}]}]}`, ""},
		{"tools", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"w?"},{"role":"assistant","content":[{"type":"text","text":"let me see"},{"type":"tool_use","id":"t1","name":"w","input":{"city": "Bern"}},{"type":"tool_use","id":"t2","name":"w","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"rain"},{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"no city"}]},{"type":"text","text":"so?"}]}],
			"tools":[{"name":"w","description":"d","input_schema":{"type":"object"},"strict":true}],"tool_choice":{"type":"tool","name":"w","disable_parallel_tool_use":true}}`,
			`{"model":"real","max_completion_tokens":5,"messages":[{"role":"user","content":"w?"},{"role":"assistant","content":"let me see","tool_calls":[{"id":"t1","type":"function","function":{"name":"w","arguments":"{\"city\":\"Bern\"}"}},{"id":"t2","type":"function","function":{"name":"w","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"t1","content":"rain"},{"role":"tool","tool_call_id":"t2","content":"Error: no city"},{"role":"user","content":"so?"}],
			"tools":[{"type":"function","function":{"name":"w","description":"d","parameters":{"type":"object"},"strict":true}}],"tool_choice":{"type":"function","function":{"name":"w"}},"parallel_tool_calls":false}`, "Error: "},
		{"tool without a result", `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1"}]}]}`,
			`{"model":"real","max_completion_tokens":5,"messages":[{"role":"tool","tool_call_id":"t1","content":""}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, notes, err := Request(chat.Anthropic, chat.OpenAI, []byte(tc.in), Options{Model: "real"})
			if err != nil {
				t.Fatal(err)
			}
			same(t, string(got), tc.want)
			if !strings.Contains(strings.Join(notes, "\n"), tc.note) || tc.note == "" && len(notes) > 0 {
				t.Errorf("notes are %q, want %q", notes, tc.note)
			}
		})
	}
}

// What has no equivalent must be refused by name.
func TestRefusals(t *testing.T) {
	const oai = `{"model":"m","messages":[{"role":"user","content":"x"}],`
	const ant = `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"}],`
	for _, tc := range []struct {
		from     chat.Format
		in, want string
	}{
		{chat.OpenAI, oai + `"seed":1}`, "seed: has no equivalent"},
		{chat.OpenAI, oai + `"n":2}`, "n: has no equivalent"},
		{chat.OpenAI, oai + `"logprobs":true}`, "logprobs"},
		{chat.OpenAI, oai + `"frequency_penalty":0.1}`, "frequency_penalty"},
		{chat.OpenAI, oai + `"something_new":{}}`, "something_new"},
		{chat.OpenAI, oai + `"response_format":{"type":"json_object"}}`, `type "json_object"`},
		{chat.OpenAI, oai + `"reasoning_effort":"minimal"}`, `"minimal"`},
		{chat.OpenAI, oai + `"temperature":1.5}`, "above 1"},
		{chat.OpenAI, oai + `"tools":[{"type":"custom","custom":{"name":"x"}}]}`, `type "custom"`},
		{chat.OpenAI, oai + `"tool_choice":{"type":"allowed_tools"}}`, "tool_choice"},
		{chat.OpenAI, oai + `"stream_options":{"include_obfuscation":true}}`, "stream_options.include_obfuscation"},
		{chat.OpenAI, oai + `"max_tokens":1,"max_completion_tokens":2}`, "differs"},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`, `messages[0].content[0]: content of type "input_audio"`},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://e/x","detail":"low"}}]}]}`, "messages[0].content[0].image_url.detail"},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/bmp;base64,AAAA"}}]}]}`, "PNG"},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"user","content":"x","name":"Ann"}]}`, "messages[0].name"},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{oops"}}]}]}`, "not a JSON object"},
		{chat.OpenAI, `{"model":"m","messages":[{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"system","content":"z"},{"role":"user","content":"x"}]}`, "between a user and an assistant"},
		{chat.OpenAI, `{"model":"m","model":"n","messages":[]}`, "duplicate"},

		{chat.Anthropic, ant + `"top_k":5}`, "top_k"},
		{chat.Anthropic, ant + `"mcp_servers":[{}]}`, "mcp_servers"},
		{chat.Anthropic, ant + `"thinking":{"type":"enabled","budget_tokens":2000}}`, `type "enabled"`},
		{chat.Anthropic, ant + `"stop_sequences":["1","2","3","4","5"]}`, "at most 4"},
		{chat.Anthropic, ant + `"tools":[{"type":"web_search_20260318","name":"web_search"}]}`, "web_search_20260318"},
		{chat.Anthropic, `{"model":"m","messages":[]}`, "max_tokens"},
		{chat.Anthropic, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`, "messages[0].content[0].cache_control"},
		{chat.Anthropic, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"{"}]}`, "last message is from the assistant"},
		{chat.Anthropic, `{"model":"m","max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s"}]}]}`, "may_drop"},
		{chat.Anthropic, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"url","url":"https://e"}}]}]}]}`, "more than text"},
		{chat.Anthropic, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://e"}}]}]}`, "only PDF"},
	} {
		to := chat.Anthropic
		if tc.from == to {
			to = chat.OpenAI
		}
		out, _, err := Request(tc.from, to, []byte(tc.in), Options{Model: "real", MaxTokens: 5})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s\n got error %v, want %q (%s)", tc.in, err, tc.want, out)
		}
		var u *chat.Unsupported
		var m *chat.Malformed
		if err != nil && !errors.As(err, &u) && !errors.As(err, &m) {
			t.Errorf("%s: unexpected kind of error %T", tc.in, err)
		}
	}
}

func TestMayDrop(t *testing.T) {
	in := `{"model":"m","max_tokens":5,"top_k":3,"thinking":{"type":"enabled","budget_tokens":2000},
		"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"s"},{"type":"text","text":"y"}]},{"role":"user","content":"z"}]}`
	got, notes, err := Request(chat.Anthropic, chat.OpenAI, []byte(in), Options{Model: "real", MayDrop: []string{"cache_control", "thinking", "top_k", "seed"}})
	if err != nil {
		t.Fatal(err)
	}
	same(t, string(got), `{"model":"real","max_completion_tokens":5,"messages":[{"role":"system","content":"s"},{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":"z"}]}`)
	if want := []string{"left out: cache_control", "left out: thinking", "left out: top_k"}; !slices.Equal(notes, want) {
		t.Errorf("notes are %q", notes)
	}
}

// The words "cache_control" in a tool's input belong to the user.
func TestDropsNothingInUserData(t *testing.T) {
	in := `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"cache_control":1}}]},{"role":"user","content":"z"}],
		"tools":[{"name":"f","input_schema":{"type":"object","properties":{"cache_control":{}}}}]}`
	got, _, err := Request(chat.Anthropic, chat.OpenAI, []byte(in), Options{MayDrop: []string{"cache_control"}})
	if err != nil || strings.Count(string(got), "cache_control") != 2 {
		t.Fatalf("%s, %v", got, err)
	}
}

func FuzzRequest(f *testing.F) {
	f.Add(true, []byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"é"}]},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"c","content":"1"}],"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`))
	f.Add(false, []byte(`{"model":"m","max_tokens":9,"system":"s","messages":[{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"r"}]}],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`))
	f.Fuzz(func(t *testing.T, fromOpenAI bool, body []byte) {
		from, to := chat.Anthropic, chat.OpenAI
		if fromOpenAI {
			from, to = to, from
		}
		opt := Options{Model: "m", MaxTokens: 7}
		once, _, err := Request(from, to, body, opt)
		if err != nil {
			return
		}
		// What was translated is a request that the other side reads back without
		// objection, and from then on nothing changes any more.
		back, _, err := Request(to, from, once, opt)
		if err != nil {
			var u *chat.Unsupported
			if errors.As(err, &u) {
				return // For example a tool name that is too long for one side.
			}
			t.Fatalf("%s\nbecame %s\nwhich does not parse: %v", body, once, err)
		}
		again, _, err := Request(from, to, back, opt)
		if err != nil {
			t.Fatalf("%s\nbecame %s\nthen %s\nwhich is refused: %v", body, once, back, err)
		}
		same(t, string(again), string(once))
	})
}
