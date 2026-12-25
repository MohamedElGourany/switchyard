package codec

import (
	"github.com/MohamedElGourany/switchyard/internal/anthropic"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/openai"
)

func encodeWhole(f chat.Format, res *chat.Response) ([]byte, error) {
	if f == chat.Anthropic {
		return anthropic.EncodeResponse(res)
	}
	return openai.EncodeResponse(res)
}

func decodeWhole(f chat.Format, body []byte) (*chat.Response, error) {
	if f == chat.Anthropic {
		return anthropic.DecodeResponse(body, 1700000000)
	}
	return openai.DecodeResponse(body)
}
