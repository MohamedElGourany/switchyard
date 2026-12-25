// Package chat describes a conversation in terms that belong to neither API.
//
// Requests, answers and streams are read into these types by one codec and
// written by the other. The types hold only what both sides can express. What
// one side cannot express is refused where it is read or written, so that
// nothing gets lost in the middle.
package chat

import (
	"encoding/json/jsontext"
	"fmt"
	"time"
)

// Format names one of the two APIs.
type Format string

const (
	Anthropic Format = "anthropic" // POST /v1/messages
	OpenAI    Format = "openai"    // POST /v1/chat/completions
)

// Title is the name for people.
func (f Format) Title() string {
	if f == Anthropic {
		return "Anthropic Messages"
	}
	return "OpenAI Chat Completions"
}

type Role string

const (
	User      Role = "user"
	Assistant Role = "assistant"
	System    Role = "system"
)

type Request struct {
	Model  string
	System []string
	Turns  []Turn

	Tools      []Tool
	Choice     Choice
	OneTool    bool // at most one tool call per answer
	Schema     jsontext.Value
	SchemaName string
	Effort     string

	MaxTokens   int64          // 0 if the client did not say
	Temperature jsontext.Value // nil if the client did not say, else the number as written
	TopP        jsontext.Value
	Stop        []string
	User        string

	Stream       bool
	IncludeUsage bool // the client of a Chat Completions stream wants the usage
}

type Turn struct {
	Role  Role
	Parts []Part
}

type PartKind int

const (
	Text PartKind = iota
	Image
	PDF
	ToolCall
	ToolResult
	Thinking // never in a turn: it can be left out, but not translated
)

// Part is one piece of a turn. Which fields count depends on the kind.
type Part struct {
	Kind PartKind
	Text string

	MediaType string // Image
	Data      string // Image or PDF in base64
	URL       string // Image, instead of Data
	Name      string // name of a file or of a called tool

	ID     string         // of the tool call, also in its result
	Args   jsontext.Value // ToolCall: a JSON object
	Result []Part         // ToolResult
	Failed bool           // ToolResult: the tool reported an error
}

type Tool struct {
	Name        string
	Description string
	Schema      jsontext.Value
	Strict      *bool
}

// Choice says whether the model may, must or must not call a tool.
type Choice struct {
	Mode ChoiceMode
	Name string // for ChoiceOne
}

type ChoiceMode int

const (
	ChoiceUnset ChoiceMode = iota
	ChoiceAuto
	ChoiceAny
	ChoiceOne
	ChoiceNone
)

// Reason says why an answer ended.
type Reason int

const (
	ReasonNone Reason = iota
	ReasonEnd
	ReasonStopSequence
	ReasonLength
	ReasonContextFull
	ReasonTools
	ReasonRefusal
)

// Usage counts tokens. The four kinds of input do not overlap, and Reasoning is
// a part of Output.
type Usage struct {
	Input      int64 `json:"input"`
	CacheRead  int64 `json:"cache_read,omitzero"`
	WriteShort int64 `json:"cache_write_short,omitzero"`
	WriteLong  int64 `json:"cache_write_long,omitzero"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning,omitzero"`
}

// AllInput is the size of the prompt.
func (u Usage) AllInput() int64 { return u.Input + u.CacheRead + u.WriteShort + u.WriteLong }

// Response is a complete answer.
type Response struct {
	ID      string
	Model   string
	Created int64
	Parts   []Part // Text and ToolCall
	Refusal string
	Reason  Reason
	Stop    string // the sequence, for ReasonStopSequence
	Usage   Usage
}

// EventKind says what an Event of a stream is.
type EventKind int

const (
	EventStart     EventKind = iota // ID, Model
	EventText                       // Text
	EventToolStart                  // Tool, ID, Name
	EventToolArgs                   // Tool, Text
	EventToolEnd                    // Tool
	EventThinking                   // Text, which may be empty
	EventRefusal                    // Text
	EventFinish                     // Reason, Stop
	EventUsage                      // Usage so far. It replaces what came before
	EventEnd                        // the answer is complete
	EventFault                      // Fault. Nothing follows
	EventPing                       // nothing yet, but still there
	EventOther                      // content this program does not know. Only in streams passed on as they are
)

// Event is one step of a streamed answer.
type Event struct {
	Kind   EventKind
	ID     string
	Model  string
	Name   string
	Text   string
	Tool   int // position among the tool calls of this answer, from 0
	Reason Reason
	Stop   string
	Usage  Usage
	Fault  *Fault
}

// Begins reports whether an event is a part of the answer. Until the first of
// these, an attempt can be thrown away without anybody noticing.
func (e Event) Begins() bool {
	switch e.Kind {
	case EventStart, EventUsage, EventPing, EventFault:
		return false
	}
	return true
}

// FaultKind is a class of errors that both APIs know.
type FaultKind string

const (
	Invalid    FaultKind = "invalid_request"
	Auth       FaultKind = "authentication"
	Permission FaultKind = "permission"
	NotFound   FaultKind = "not_found"
	TooLarge   FaultKind = "too_large"
	RateLimit  FaultKind = "rate_limit"
	Budget     FaultKind = "budget"
	Overloaded FaultKind = "overloaded"
	Timeout    FaultKind = "timeout"
	Internal   FaultKind = "api_error"
)

// Fault is an error on its way to a client.
type Fault struct {
	Kind       FaultKind
	Message    string
	Code       string        // the provider's own code, if it sent one
	RetryAfter time.Duration // 0 if unknown
	Final      bool          // trying again will not help
}

func (f *Fault) Error() string { return string(f.Kind) + ": " + f.Message }

// Faultf builds a Fault.
func Faultf(kind FaultKind, format string, args ...any) *Fault {
	return &Fault{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// Unsupported means that a request or an answer contains something that the
// other API cannot express.
type Unsupported struct {
	Path string
	Why  string
}

func (u *Unsupported) Error() string {
	if u.Path == "" {
		return u.Why
	}
	return u.Path + ": " + u.Why
}

// Malformed means that the JSON is not what its API describes.
type Malformed struct {
	Path string
	Why  string
}

func (m *Malformed) Error() string {
	if m.Path == "" {
		return m.Why
	}
	return m.Path + ": " + m.Why
}
