package codec

import (
	"github.com/MohamedElGourany/switchyard/internal/anthropic"
	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/openai"
)

func decodeWhole(f chat.Format, body []byte) (*chat.Response, error) {
	if f == chat.Anthropic {
		return anthropic.DecodeResponse(body, 1700000000)
	}
	return openai.DecodeResponse(body)
}
