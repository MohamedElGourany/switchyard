// Package inspect finds out what a request can cost at most, and rewrites the few
// members that Switchyard has to change, without touching anything else.
package inspect

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

// Info is what Switchyard has to know about a request that it passes on.
type Info struct {
	Model        string
	Stream       bool
	MaxTokens    int64 // 0 if the client set no limit
	Choices      int64 // how many answers are asked for
	IncludeUsage bool
	Zero         bool // the temperature is 0

	// Size is an upper bound for the tokens of the prompt, without images. It is
	// the number of bytes, as no token is shorter than one byte.
	Size   int64
	Images int64
	// Opaque is set when the prompt refers to something of unknown size.
	Opaque bool
	// Unpriced names features with a price of their own, or without a bound.
	Unpriced []string
	// LongCache is set when the prompt may be cached at the higher price.
	LongCache bool

	members []member
	body    []byte
}

type member struct {
	name       string
	start, end int // of the value
}

// overhead covers what a provider adds to a prompt: the marks between messages,
// which are shorter than their JSON, and the instructions for using tools.
const overhead = 1024

// Request looks at the body of a request. The names of members are compared
// exactly and none may appear twice, as other parsers could then read another
// limit than this one did.
func Request(f chat.Format, body []byte) (*Info, error) {
	in := &Info{Choices: 1, Size: int64(len(body)) + overhead, body: body}
	if err := in.split(); err != nil {
		return nil, err
	}
	var err error
	read := func(name, want string, to any) {
		v := in.member(name)
		if v == nil || v.Kind() == 'n' || err != nil {
			return
		}
		if json.Unmarshal(v, to) != nil {
			err = &chat.Malformed{Path: name, Why: "expected " + want}
		}
	}
	read("model", "a string", &in.Model)
	read("stream", "true or false", &in.Stream)
	if f == chat.Anthropic {
		read("max_tokens", "a whole number", &in.MaxTokens)
	} else {
		var older int64
		read("max_tokens", "a whole number", &older)
		read("max_completion_tokens", "a whole number", &in.MaxTokens)
		if older < 0 {
			in.MaxTokens = older
		}
		if in.MaxTokens >= 0 {
			in.MaxTokens = max(in.MaxTokens, older)
		}
		read("n", "a whole number", &in.Choices)
		var opts struct {
			IncludeUsage *bool `json:"include_usage"`
		}
		read("stream_options", "an object", &opts)
		in.IncludeUsage = opts.IncludeUsage != nil && *opts.IncludeUsage
	}
	if err != nil {
		return nil, err
	}
	if in.Model == "" {
		return nil, &chat.Malformed{Path: "model", Why: "is missing"}
	}
	if in.MaxTokens < 0 || in.Choices < 1 || in.Choices > 128 {
		return nil, &chat.Malformed{Why: "max_tokens and n must be positive, and n at most 128"}
	}
	if v := in.member("temperature"); v != nil && v.Kind() == '0' {
		var t float64
		in.Zero = json.Unmarshal(v, &t) == nil && t == 0
	}
	// Features that run code or search the web have come as new members of the
	// request, and more will. So only members that are known to cost nothing extra
	// count as priced.
	if f == chat.Anthropic {
		in.anthropic()
	} else {
		in.openai()
	}
	return in, nil
}

// split finds the members of the outermost object.
func (in *Info) split() error {
	d := jsontext.NewDecoder(bytes.NewReader(in.body))
	bad := func(err error) error {
		var syn *jsontext.SyntacticError
		if errors.As(err, &syn) {
			return &chat.Malformed{Why: fmt.Sprintf("the body is not valid JSON at byte %d: %v", syn.ByteOffset, syn.Err)}
		}
		return &chat.Malformed{Why: "the body is not valid JSON"}
	}
	if d.PeekKind() != '{' {
		return &chat.Malformed{Why: "the body is not a JSON object"}
	}
	if _, err := d.ReadToken(); err != nil {
		return bad(err)
	}
	for d.PeekKind() == '"' {
		name, err := d.ReadToken()
		if err != nil {
			return bad(err)
		}
		m := member{name: name.String()}
		v, err := d.ReadValue()
		if err != nil {
			return bad(err)
		}
		m.end = int(d.InputOffset())
		m.start = m.end - len(v)
		in.members = append(in.members, m)
	}
	if _, err := d.ReadToken(); err != nil {
		return bad(err)
	}
	if len(bytes.TrimSpace(in.body[d.InputOffset():])) > 0 {
		return &chat.Malformed{Why: "the body goes on after the JSON object"}
	}
	return nil
}

func (in *Info) member(name string) jsontext.Value {
	for _, m := range in.members {
		if m.name == name {
			return in.body[m.start:m.end]
		}
	}
	return nil
}

func (in *Info) unpriced(name string) {
	if !slices.Contains(in.Unpriced, name) {
		in.Unpriced = append(in.Unpriced, name)
	}
}

type looseBlock struct {
	Type     string         `json:"type"`
	Source   *looseSource   `json:"source"`
	Image    *looseURL      `json:"image_url"`
	Content  jsontext.Value `json:"content"`
	CacheTTL *struct {
		TTL string `json:"ttl"`
	} `json:"cache_control"`
}

type looseSource struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type looseURL struct {
	URL string `json:"url"`
}

func (in *Info) anthropic() {
	for _, m := range in.members {
		switch m.name {
		case "model", "messages", "max_tokens", "system", "stream", "temperature", "top_p", "top_k", "stop_sequences", "thinking",
			"tool_choice", "output_config", "metadata", "user_profile_id", "workspace_id", "diagnostics", "output_format":
		case "tools":
			in.anthropicTools(in.body[m.start:m.end])
		case "cache_control":
			in.LongCache = in.LongCache || bytes.Contains(in.body[m.start:m.end], []byte(`"1h"`))
		case "service_tier":
			// "auto" can use reserved capacity, which has been paid for already.
		default:
			if v := jsontext.Value(in.body[m.start:m.end]); v.Kind() != 'n' && string(v) != `"standard"` {
				in.unpriced(m.name)
			}
		}
	}
	in.blocks(in.member("system"))
	in.messages()
}

func (in *Info) anthropicTools(v jsontext.Value) {
	var tools []struct {
		Type  string `json:"type"`
		Cache *struct {
			TTL string `json:"ttl"`
		} `json:"cache_control"`
	}
	if json.Unmarshal(v, &tools) != nil {
		return // The provider will refuse it.
	}
	for _, t := range tools {
		if t.Cache != nil && t.Cache.TTL == "1h" {
			in.LongCache = true
		}
		if t.Type == "" || t.Type == "custom" {
			continue
		}
		// These run at the client. Their descriptions are longer than their JSON.
		client := false
		for _, prefix := range []string{"bash_", "text_editor_", "memory_", "computer_"} {
			client = client || strings.HasPrefix(t.Type, prefix)
		}
		if client {
			in.Size += 4096
		} else {
			in.unpriced("tools: " + t.Type)
		}
	}
}

func (in *Info) openai() {
	for _, m := range in.members {
		v := jsontext.Value(in.body[m.start:m.end])
		switch m.name {
		case "model", "messages", "max_tokens", "max_completion_tokens", "n", "stream", "stream_options", "temperature", "top_p", "stop", "seed",
			"tools", "tool_choice", "parallel_tool_calls", "functions", "function_call", "response_format", "reasoning_effort", "verbosity",
			"frequency_penalty", "presence_penalty", "logit_bias", "logprobs", "top_logprobs", "metadata", "store", "user", "safety_identifier",
			"prompt_cache_key", "prompt_cache_retention":
		case "modalities":
			if bytes.Contains(v, []byte("audio")) {
				in.unpriced(m.name)
			}
		case "service_tier":
			switch string(v) {
			case "null", `"auto"`, `"default"`, `"flex"`:
			default:
				in.unpriced(m.name)
			}
		case "prompt_cache_options":
			in.LongCache = bytes.Contains(v, []byte(`"ttl"`)) && !bytes.Contains(v, []byte(`"30m"`))
		default:
			if v.Kind() != 'n' {
				in.unpriced(m.name)
			}
		}
	}
	in.messages()
}

func (in *Info) messages() {
	var messages []struct {
		Content jsontext.Value `json:"content"`
	}
	if v := in.member("messages"); v == nil || json.Unmarshal(v, &messages) != nil {
		return // The provider will refuse it.
	}
	for _, m := range messages {
		in.blocks(m.Content)
	}
}

func (in *Info) blocks(v jsontext.Value) {
	if len(v) == 0 || v.Kind() != '[' {
		return
	}
	var list []looseBlock
	if json.Unmarshal(v, &list) != nil {
		in.Opaque = true
		return
	}
	for _, b := range list {
		if b.CacheTTL != nil && b.CacheTTL.TTL == "1h" {
			in.LongCache = true
		}
		switch b.Type {
		case "text", "refusal", "tool_use", "thinking", "redacted_thinking":
		case "tool_result":
			in.blocks(b.Content)
		case "image":
			in.Images++
			if b.Source != nil {
				in.Size -= int64(len(b.Source.Data))
			}
		case "image_url":
			in.Images++
			if b.Image != nil && strings.HasPrefix(b.Image.URL, "data:") {
				in.Size -= int64(len(b.Image.URL))
			}
		default:
			// Documents, files, audio: a few bytes can stand for a whole book.
			in.Opaque = true
		}
	}
}

// Bound returns the most tokens that the prompt and the answers can have.
func (in *Info) Bound(context, maxOutput, defaultOutput, perImage int64) (input, output int64) {
	input = in.Size
	if in.Images > context/perImage {
		input = context
	} else {
		input += in.Images * perImage
	}
	if in.Opaque || input > context {
		input = context
	}
	each := in.MaxTokens
	if each == 0 {
		each = defaultOutput
	}
	// A provider refuses more than the model can do.
	return input, min(each, maxOutput) * in.Choices
}

// Estimate is a guess of the prompt's size for the rate limits.
func (in *Info) Estimate() int64 {
	return max((in.Size-overhead)/4, 1) + 1000*in.Images
}

// WithUsage returns the options of a stream with the request for the usage in it.
func (in *Info) WithUsage() []byte {
	opts := map[string]jsontext.Value{}
	if v := in.member("stream_options"); v != nil && v.Kind() == '{' {
		_ = json.Unmarshal(v, &opts) // It was read before.
	}
	opts["include_usage"] = jsontext.Value("true")
	b, _ := json.Marshal(opts, json.Deterministic(true))
	return b
}

// Edit sets a member of the outermost object to a new value.
type Edit struct {
	Name  string
	Value []byte
}

// Rewrite returns the body with some members replaced or added. All other bytes
// stay what they are: unknown members, the order, spaces and the way that
// numbers are written.
func (in *Info) Rewrite(edits ...Edit) []byte {
	grow := 0
	for _, e := range edits {
		grow += len(e.Name) + len(e.Value) + 8
	}
	out := make([]byte, 0, len(in.body)+grow)
	from := 0
	var added []Edit
	for _, e := range edits {
		if !slices.ContainsFunc(in.members, func(m member) bool { return m.name == e.Name }) {
			added = append(added, e)
		}
	}
	for _, m := range in.members {
		for _, e := range edits {
			if e.Name == m.name {
				out = append(out, in.body[from:m.start]...)
				out = append(out, e.Value...)
				from = m.end
			}
		}
	}
	// There is a model in every request, so there is a member to stand behind.
	last := in.members[len(in.members)-1].end
	if from <= last {
		out = append(out, in.body[from:last]...)
		from = last
	}
	for _, e := range added {
		out = append(out, ',')
		out, _ = jsontext.AppendQuote(out, e.Name)
		out = append(out, ':')
		out = append(out, e.Value...)
	}
	return append(out, in.body[from:]...)
}
