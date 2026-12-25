// Package codec joins the two APIs behind one interface.
package codec

import (
	"github.com/MohamedElGourany/switchyard/internal/anthropic"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/openai"
	"github.com/MohamedElGourany/switchyard/internal/sse"
	"github.com/MohamedElGourany/switchyard/internal/strict"
)

// Options are the parts of the configuration that a translation needs.
type Options struct {
	Model        string   // the name of the model at the provider
	MaxTokens    int64    // for a client that set no limit, if the other API demands one
	MayDrop      []string // members that may be left out
	OldMaxTokens bool     // the server knows max_tokens only
}

// Request translates the body of a request. The notes say what the client
// should know about the result.
func Request(from, to chat.Format, body []byte, opt Options) (out []byte, notes []string, err error) {
	r := strict.NewReader(to, opt.MayDrop)
	var req *chat.Request
	if from == chat.Anthropic {
		req, err = anthropic.DecodeRequest(r, body)
	} else {
		req, err = openai.DecodeRequest(r, body)
	}
	if err != nil {
		return nil, nil, err
	}
	req.Model = opt.Model
	if to == chat.Anthropic {
		out, err = anthropic.EncodeRequest(r, req, opt.MaxTokens)
	} else {
		out, err = openai.EncodeRequest(r, req, opt.OldMaxTokens)
	}
	return out, r.Notes(), err
}

// Response translates a complete answer.
func Response(from, to chat.Format, body []byte, now int64) (out []byte, usage chat.Usage, err error) {
	var res *chat.Response
	if from == chat.Anthropic {
		res, err = anthropic.DecodeResponse(body, now)
	} else {
		res, err = openai.DecodeResponse(body)
	}
	if err != nil {
		if res != nil {
			usage = res.Usage
		}
		return nil, usage, err
	}
	if to == chat.Anthropic {
		out, err = anthropic.EncodeResponse(res)
	} else {
		out, err = openai.EncodeResponse(res)
	}
	return out, res.Usage, err
}

// Usage reads what an answer cost without looking at the rest.
func Usage(f chat.Format, body []byte) (chat.Usage, error) {
	if f == chat.Anthropic {
		return anthropic.DecodeUsage(body)
	}
	return openai.DecodeUsage(body)
}

// StreamDecoder follows a streamed answer.
type StreamDecoder interface {
	Decode(sse.Event) ([]chat.Event, error)
	// End is called when the stream has ended, and returns what was left to say.
	End() []chat.Event
	Complete() bool
	HasUsage() bool
}

// NewStreamDecoder returns a decoder. It must be exact if the events are used
// to write a new stream.
func NewStreamDecoder(f chat.Format, exact bool) StreamDecoder {
	if f == chat.Anthropic {
		return anthropic.NewStreamDecoder(exact)
	}
	return openai.NewStreamDecoder(exact)
}

// StreamEncoder writes a stream for a client.
type StreamEncoder interface {
	Encode(dst []byte, ev chat.Event) ([]byte, error)
}

func NewStreamEncoder(f chat.Format, created int64, includeUsage bool) StreamEncoder {
	if f == chat.Anthropic {
		return anthropic.NewStreamEncoder()
	}
	return openai.NewStreamEncoder(created, includeUsage)
}

// DecodeFault reads an error answer of a provider.
func DecodeFault(f chat.Format, status int, body []byte) *chat.Fault {
	if f == chat.Anthropic {
		return anthropic.DecodeFault(status, body)
	}
	return openai.DecodeFault(status, body)
}

// EncodeFault writes an error answer for a client.
func EncodeFault(f chat.Format, fault *chat.Fault, requestID string) (int, []byte) {
	if f == chat.Anthropic {
		return anthropic.EncodeFault(fault, requestID)
	}
	return openai.EncodeFault(fault)
}

// EncodeResponse writes a complete answer.
func EncodeResponse(f chat.Format, res *chat.Response) ([]byte, error) {
	if f == chat.Anthropic {
		return anthropic.EncodeResponse(res)
	}
	return openai.EncodeResponse(res)
}
