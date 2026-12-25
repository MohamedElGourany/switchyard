// Package sse reads and writes server-sent events.
//
// The reader works on whatever pieces the network delivers. A piece may end in
// the middle of a line, of a character or of a CRLF pair, and the events that
// come out are the same.
package sse

import (
	"bytes"
	"errors"
	"io"
)

// ErrTooLong means that one event is larger than the reader allows.
var ErrTooLong = errors.New("sse: event is too large")

// Event is one block of the stream. Its slices are valid until the next call of
// Next.
type Event struct {
	Name string
	// Data is the content of all data lines, joined with line feeds.
	Data []byte
	// HasData is false for blocks that carry nothing, such as comments that keep
	// a connection open. The standard says not to dispatch them.
	HasData bool
	// Raw is the block exactly as it arrived, including the empty line at its end.
	// The Raw of all events in a row is the stream itself.
	Raw []byte
}

// Reader splits a stream into events.
type Reader struct {
	src io.Reader
	max int

	buf   []byte
	start int // first byte that no event has claimed
	scan  int // first byte that has not been looked at
	line  int // start of the line that scan is in
	err   error

	next  Event // parsed early by Buffered
	ahead bool

	first bool // nothing has been parsed yet, so a byte order mark may follow
	cr    bool // the last line ended in CR, so a LF at scan belongs to it
	name  string
	data  []byte
	has   bool
}

// NewReader returns a reader that refuses events larger than max bytes.
func NewReader(src io.Reader, max int) *Reader {
	return &Reader{src: src, max: max, first: true}
}

// Next returns the next block. At the end of the stream it returns io.EOF, or
// io.ErrUnexpectedEOF if the stream stopped inside a block. Such a block is not
// dispatched, as the standard demands: half an event must not look like one.
func (r *Reader) Next() (Event, error) {
	for {
		if r.ahead {
			r.ahead = false
			return r.next, nil
		}
		if ev, ok := r.take(); ok {
			return ev, nil
		}
		if len(r.buf)-r.start > r.max {
			return Event{}, ErrTooLong
		}
		if r.err != nil {
			if r.err == io.EOF && len(bytes.Trim(r.buf[r.start:], "\r\n")) > 0 {
				return Event{}, io.ErrUnexpectedEOF
			}
			return Event{}, r.err
		}
		r.fill()
	}
}

// Buffered reports whether Next can answer without waiting for the network. A
// caller that passes events on flushes when it is false.
func (r *Reader) Buffered() bool {
	if !r.ahead {
		r.next, r.ahead = r.take()
	}
	return r.ahead
}

func (r *Reader) fill() {
	if r.start > 0 {
		n := copy(r.buf, r.buf[r.start:])
		r.buf = r.buf[:n]
		r.scan -= r.start
		r.line -= r.start
		r.start = 0
	}
	const chunk = 4096
	if cap(r.buf)-len(r.buf) < chunk {
		grown := make([]byte, len(r.buf), 2*cap(r.buf)+chunk)
		copy(grown, r.buf)
		r.buf = grown
	}
	n, err := r.src.Read(r.buf[len(r.buf):cap(r.buf)])
	r.buf = r.buf[:len(r.buf)+n]
	r.err = err
}

// take parses lines until a block is complete or the buffer runs out.
func (r *Reader) take() (Event, bool) {
	for r.scan < len(r.buf) {
		if r.cr {
			r.cr = false
			if r.buf[r.scan] == '\n' {
				r.scan++
				r.line = r.scan
				continue
			}
		}
		i := bytes.IndexAny(r.buf[r.scan:], "\r\n")
		if i < 0 {
			r.scan = len(r.buf)
			return Event{}, false
		}
		end := r.scan + i
		line := r.buf[r.line:end]
		r.cr = r.buf[end] == '\r'
		r.scan = end + 1
		r.line = r.scan
		if len(line) > 0 {
			r.field(line)
			continue
		}
		r.first = false
		raw := r.buf[r.start:r.scan]
		if !r.has && r.name == "" && len(bytes.Trim(raw, "\r\n")) == 0 {
			// An empty line between blocks. It stays in Raw of the next block.
			continue
		}
		ev := Event{Name: r.name, Data: r.data, HasData: r.has, Raw: raw}
		r.start = r.scan
		r.name, r.data, r.has = "", nil, false
		return ev, true
	}
	return Event{}, false
}

func (r *Reader) field(line []byte) {
	if r.first {
		r.first = false
		line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
	}
	name, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(name) {
	case "event":
		r.name = string(value)
	case "data":
		if r.has {
			r.data = append(r.data, '\n')
		}
		r.data = append(r.data, value...)
		r.has = true
	}
	// "id" and "retry" are for browsers that reconnect. Neither API uses them.
}

// Append adds one event to dst. The data must not contain line breaks, which
// encoded JSON never does.
func Append(dst []byte, name string, data []byte) []byte {
	if name != "" {
		dst = append(dst, "event: "...)
		dst = append(dst, name...)
		dst = append(dst, '\n')
	}
	dst = append(dst, "data: "...)
	dst = append(dst, data...)
	return append(dst, "\n\n"...)
}
