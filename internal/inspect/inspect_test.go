package inspect

import (
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

func look(t *testing.T, f chat.Format, body string) *Info {
	t.Helper()
	in, err := Request(f, []byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return in
}

func TestRewriteTouchesNothingElse(t *testing.T) {
	body := `{ "unknown" : [1.0, 1e3,  "\u00e9"], "model":"a" ,"stream_options": {"x":1},
	"big": 12345678901234567890 }  `
	in := look(t, chat.OpenAI, body)
	got := string(in.Rewrite(Edit{"model", []byte(`"b"`)}, Edit{"stream_options", []byte(`{}`)}, Edit{"new", []byte(`true`)}))
	want := `{ "unknown" : [1.0, 1e3,  "\u00e9"], "model":"b" ,"stream_options": {},
	"big": 12345678901234567890,"new":true }  `
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if got := string(in.Rewrite()); got != body {
		t.Errorf("without edits: %s", got)
	}
}

func TestRefusesAmbiguousBodies(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"m","max_tokens":1,"max_tokens":99999}`:      "duplicate",
		`{"model":"m","max_tokens":1,"max\u005ftokens":99999}`: "duplicate",
		`{"model":"m","max_tokens":"9"}`:                       "whole number",
		`{"model":"m","max_tokens":1.5}`:                       "whole number",
		`{"model":"m","max_tokens":-1}`:                        "positive",
		`{"model":"m","n":0}`:                                  "positive",
		`{"model":"m"}{"model":"n"}`:                           "goes on",
		`["model"]`:                                            "not a JSON object",
		`{"max_tokens":1}`:                                     "model: is missing",
		`{"model":"m"`:                                         "not valid",
		"{\"model\":\"m\xff\"}":                                "not valid",
	} {
		if _, err := Request(chat.OpenAI, []byte(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", body, err, want)
		}
	}
	// Another spelling is another member. It must not shadow the real one.
	if in := look(t, chat.OpenAI, `{"model":"m","max_tokens":5000,"MAX_TOKENS":1}`); in.MaxTokens != 5000 {
		t.Errorf("read %d", in.MaxTokens)
	}
}

func TestBound(t *testing.T) {
	const context, maxOut, defOut, image = 100_000, 8000, 2000, 1500
	pic := strings.Repeat("A", 200_000)
	for _, tc := range []struct {
		name, body string
		f          chat.Format
		in, out    int64
	}{
		{"text", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"` + strings.Repeat("x", 5000) + `"}]}`, chat.Anthropic, 6100, 10},
		{"no limit set", `{"model":"m","messages":[]}`, chat.OpenAI, 1100, 2000},
		{"more than the model can do", `{"model":"m","max_tokens":1000000,"messages":[]}`, chat.Anthropic, 1100, 8000},
		{"the larger of two limits", `{"model":"m","max_tokens":10,"max_completion_tokens":500,"messages":[]}`, chat.OpenAI, 1200, 500},
		{"three answers", `{"model":"m","n":3,"max_tokens":10,"messages":[]}`, chat.OpenAI, 1100, 30},
		{"an image counts by its size on screen", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pic + `"}}]}]}`, chat.Anthropic, 2800, 10},
		{"an image in a tool result", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"url","url":"https://e"}}]}]}]}`, chat.Anthropic, 2800, 10},
		{"an image for the other API", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pic + `"}}]}]}`, chat.OpenAI, 2800, 10},
		{"a file by its number", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}]}`, chat.OpenAI, context, 10},
		{"a document", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"url","url":"https://e"}}]}]}`, chat.Anthropic, context, 10},
		{"never more than the context", `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"` + pic + `"}]}`, chat.Anthropic, context, 10},
	} {
		in, out := look(t, tc.f, tc.body).Bound(context, maxOut, defOut, image)
		if out != tc.out || in > tc.in || in < tc.in-200 {
			t.Errorf("%s: %d in and %d out, want about %d and %d", tc.name, in, out, tc.in, tc.out)
		}
	}
}

func TestUnpriced(t *testing.T) {
	for _, tc := range []struct {
		f    chat.Format
		more string
		want []string
	}{
		{chat.Anthropic, `"tools":[{"name":"f"},{"type":"custom","name":"g"},{"type":"bash_20250124"}],"thinking":{},"speed":"standard","service_tier":"auto"`, nil},
		{chat.Anthropic, `"tools":[{"type":"web_search_20260318"}],"speed":"fast","mcp_servers":[{}],"container":null`, []string{"tools: web_search_20260318", "speed", "mcp_servers"}},
		{chat.OpenAI, `"seed":1,"service_tier":"flex","modalities":["text"]`, nil},
		{chat.OpenAI, `"service_tier":"priority","web_search_options":{},"modalities":["text","audio"],"audio":{},"prediction":{}`, []string{"service_tier", "web_search_options", "modalities", "audio", "prediction"}},
	} {
		in := look(t, tc.f, `{"model":"m",`+tc.more+`}`)
		if !slices.Equal(in.Unpriced, tc.want) {
			t.Errorf("%s: %q, want %q", tc.more, in.Unpriced, tc.want)
		}
	}
	if in := look(t, chat.Anthropic, `{"model":"m","system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`); !in.LongCache {
		t.Error("the more expensive cache was not noticed")
	}
}

func FuzzRewrite(f *testing.F) {
	f.Add([]byte(`{"a":[{"b":1}],"model":"m","stream":true}`))
	f.Add([]byte(` {"model" : "x" , "stream_options":null }`))
	f.Fuzz(func(t *testing.T, body []byte) {
		in, err := Request(chat.OpenAI, body)
		if err != nil {
			return
		}
		out := in.Rewrite(Edit{"model", []byte(`"new"`)}, Edit{"stream_options", []byte(`{"include_usage":true}`)})
		var before, after map[string]any
		if err := json.Unmarshal(body, &before); err != nil {
			t.Fatalf("%q was accepted: %v", body, err)
		}
		if err := json.Unmarshal(out, &after); err != nil {
			t.Fatalf("%q became %q: %v", body, out, err)
		}
		before["model"], before["stream_options"] = "new", map[string]any{"include_usage": true}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("%s became %s", fmt.Sprintf("%q", body), out)
		}
	})
}
