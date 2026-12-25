package sse

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

type flat struct {
	name, data, raw string
	has             bool
}

func readAll(t testing.TB, src io.Reader, max int) ([]flat, error) {
	t.Helper()
	r := NewReader(src, max)
	var out []flat
	for {
		ev, err := r.Next()
		if err != nil {
			return out, err
		}
		out = append(out, flat{ev.Name, string(ev.Data), string(ev.Raw), ev.HasData})
		if r.Buffered() && r.scan > len(r.buf) {
			t.Fatal("scanned past the buffer")
		}
	}
}

func TestReader(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []flat
		err      error
	}{
		{"one event", "event: a\ndata: 1\n\n", []flat{{"a", "1", "event: a\ndata: 1\n\n", true}}, io.EOF},
		{"carriage returns", "data: 1\r\rdata: 2\r\r", []flat{{"", "1", "data: 1\r\r", true}, {"", "2", "data: 2\r\r", true}}, io.EOF},
		{"CRLF", "data: 1\r\n\r\ndata: 2\r\n\r\n", []flat{{"", "1", "data: 1\r\n\r", true}, {"", "2", "\ndata: 2\r\n\r", true}}, io.EOF},
		{"data on several lines", "data: a\ndata\ndata: b\n\n", []flat{{"", "a\n\nb", "data: a\ndata\ndata: b\n\n", true}}, io.EOF},
		{"only one space is cut", "data:  x\n\n", []flat{{"", " x", "data:  x\n\n", true}}, io.EOF},
		{"no space", "data:x\n\n", []flat{{"", "x", "data:x\n\n", true}}, io.EOF},
		{"comment", ": hold on\n\ndata: 1\n\n", []flat{{"", "", ": hold on\n\n", false}, {"", "1", "data: 1\n\n", true}}, io.EOF},
		{"empty lines", "\n\n\ndata: 1\n\n\n\n", []flat{{"", "1", "\n\n\ndata: 1\n\n", true}}, io.EOF},
		{"byte order mark", "\xef\xbb\xbfdata: 1\n\n", []flat{{"", "1", "\xef\xbb\xbfdata: 1\n\n", true}}, io.EOF},
		{"mark in the middle is content", "data: 1\n\n\xef\xbb\xbfdata: 2\n\n", []flat{{"", "1", "data: 1\n\n", true}, {"", "", "\xef\xbb\xbfdata: 2\n\n", false}}, io.EOF},
		{"cut in an event", "data: 1\n\ndata: 2\n", []flat{{"", "1", "data: 1\n\n", true}}, io.ErrUnexpectedEOF},
		{"nothing", "", nil, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, src := range map[string]io.Reader{
				"whole":        strings.NewReader(tc.in),
				"byte by byte": iotest.OneByteReader(strings.NewReader(tc.in)),
				"data and end": iotest.DataErrReader(strings.NewReader(tc.in)),
			} {
				got, err := readAll(t, src, 1<<20)
				if err != tc.err {
					t.Errorf("%s: error %v, want %v", name, err, tc.err)
				}
				if len(got) != len(tc.want) {
					t.Fatalf("%s: got %+v, want %+v", name, got, tc.want)
				}
				for i := range got {
					if got[i] != tc.want[i] {
						t.Errorf("%s: event %d is %#v, want %#v", name, i, got[i], tc.want[i])
					}
				}
			}
		})
	}
}

func TestReaderLimit(t *testing.T) {
	_, err := readAll(t, strings.NewReader("data: "+strings.Repeat("x", 5000)), 4096)
	if !errors.Is(err, ErrTooLong) {
		t.Fatalf("got %v", err)
	}
	// The limit is for one event, not for the stream.
	many := strings.Repeat("data: 1234567890\n\n", 10_000)
	got, err := readAll(t, strings.NewReader(many), 4096)
	if err != io.EOF || len(got) != 10_000 {
		t.Fatalf("%d events, %v", len(got), err)
	}
}

func TestReaderPassesErrorsOn(t *testing.T) {
	broken := errors.New("connection reset")
	got, err := readAll(t, io.MultiReader(strings.NewReader("data: 1\n\ndata: 2"), iotest.ErrReader(broken)), 1<<20)
	if err != broken || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
}

// Buffered decides when to flush. If it promised an event that is not there,
// the last bytes would sit in a buffer until the model says something else.
func TestBufferedNeverPromisesTooMuch(t *testing.T) {
	pr, pw := io.Pipe()
	r := NewReader(pr, 1<<20)
	go pw.Write([]byte("data: 1\n\ndata: 2\n\n\n\n\r\n"))
	for i, more := range []bool{true, false} {
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
		if r.Buffered() != more {
			t.Errorf("after event %d: Buffered is %v", i+1, !more)
		}
	}
}

func TestAppend(t *testing.T) {
	b := Append(nil, "ping", []byte(`{"type":"ping"}`))
	b = Append(b, "", []byte("[DONE]"))
	if want := "event: ping\ndata: {\"type\":\"ping\"}\n\ndata: [DONE]\n\n"; string(b) != want {
		t.Fatalf("got %q", b)
	}
}

// pieces returns the input cut at places that the fuzzer chose.
type pieces struct {
	rest []byte
	cuts []byte
	i    int
}

func (p *pieces) Read(b []byte) (int, error) {
	if len(p.rest) == 0 {
		return 0, io.EOF
	}
	n := 1
	if len(p.cuts) > 0 {
		n += int(p.cuts[p.i%len(p.cuts)])
		p.i++
	}
	n = copy(b, p.rest[:min(n, len(p.rest))])
	p.rest = p.rest[n:]
	return n, nil
}

func FuzzReader(f *testing.F) {
	f.Add([]byte("event: a\r\ndata: x\r\n\r\n: c\n\ndata: y\rdata: z\r\r"), []byte{0, 3})
	f.Add([]byte("\xef\xbb\xbfdata: é\n\n\n\ndata"), []byte{1})
	f.Fuzz(func(t *testing.T, in, cuts []byte) {
		whole, err1 := readAll(t, bytes.NewReader(in), 1<<20)
		split, err2 := readAll(t, &pieces{rest: in, cuts: cuts}, 1<<20)
		if err1 != err2 {
			t.Fatalf("whole ends with %v, split with %v", err1, err2)
		}
		if len(whole) != len(split) {
			t.Fatalf("%d events, split %d", len(whole), len(split))
		}
		var raw strings.Builder
		for i := range whole {
			if whole[i] != split[i] {
				t.Fatalf("event %d: %#v, split %#v", i, whole[i], split[i])
			}
			raw.WriteString(whole[i].raw)
		}
		if !strings.HasPrefix(string(in), raw.String()) {
			t.Fatalf("raw %q does not start %q", raw.String(), in)
		}
	})
}
