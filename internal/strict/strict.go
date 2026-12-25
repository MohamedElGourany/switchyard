// Package strict reads JSON objects and accounts for every member.
//
// A translator takes the members it understands. Rest then refuses what is left,
// so a field that a provider adds next year is refused by name and not lost.
package strict

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

// Reader walks one document. It keeps the first error, and after that every
// method returns zero values, so callers check once at the end.
type Reader struct {
	// Target is the API that the document is translated for.
	Target chat.Format
	drop   map[string]bool

	err     error
	dropped map[string]bool
	notes   []string
}

// NewReader returns a reader that may leave out the members named in drop,
// wherever they are.
func NewReader(target chat.Format, drop []string) *Reader {
	r := &Reader{Target: target, drop: map[string]bool{}, dropped: map[string]bool{}}
	for _, name := range drop {
		r.drop[name] = true
	}
	return r
}

func (r *Reader) Err() error { return r.err }

// Notes lists what the translation changed, for the operator to see.
func (r *Reader) Notes() []string {
	var names []string
	for name := range r.dropped {
		names = append(names, "left out: "+name)
	}
	slices.Sort(names)
	return append(names, r.notes...)
}

// Note records a change of form that the client should know about.
func (r *Reader) Note(note string) {
	if !slices.Contains(r.notes, note) {
		r.notes = append(r.notes, note)
	}
}

// MayDrop reports whether the operator allowed to leave this out, and records
// that it happened.
func (r *Reader) MayDrop(name string) bool {
	if r.drop[name] {
		r.dropped[name] = true
	}
	return r.drop[name]
}

// Refuse records that something cannot be translated.
func (r *Reader) Refuse(path, format string, args ...any) {
	if r.err == nil {
		r.err = &chat.Unsupported{Path: path, Why: fmt.Sprintf(format, args...)}
	}
}

// Malformed records that the document is wrong in itself.
func (r *Reader) Malformed(path, format string, args ...any) {
	if r.err == nil {
		r.err = &chat.Malformed{Path: path, Why: fmt.Sprintf(format, args...)}
	}
}

// Object is a JSON object whose members are taken one after the other.
type Object struct {
	r       *Reader
	Path    string
	members map[string]jsontext.Value
}

func isNull(v jsontext.Value) bool { return len(v) == 0 || v.Kind() == 'n' }

// Object reads v as an object. Members that may be dropped are gone already.
func (r *Reader) Object(path string, v jsontext.Value) *Object {
	o := &Object{r: r, Path: path}
	if r.err != nil {
		return o
	}
	if len(v) == 0 || v.Kind() != '{' {
		r.Malformed(path, "expected an object")
		return o
	}
	if err := json.Unmarshal(v, &o.members); err != nil {
		r.Malformed(path, "%v", err)
		return o
	}
	for name := range o.members {
		if r.MayDrop(name) {
			delete(o.members, name)
		}
	}
	return o
}

// Array reads v as an array. Absent and null are empty.
func (r *Reader) Array(path string, v jsontext.Value) []jsontext.Value {
	if r.err != nil || isNull(v) {
		return nil
	}
	var list []jsontext.Value
	if v.Kind() != '[' {
		r.Malformed(path, "expected an array")
	} else if err := json.Unmarshal(v, &list); err != nil {
		r.Malformed(path, "%v", err)
	}
	return list
}

func (o *Object) path(name string) string {
	if o.Path == "" {
		return name
	}
	return o.Path + "." + name
}

// Item is the path of an element in an array member.
func (o *Object) Item(name string, i int) string {
	return o.path(name) + "[" + strconv.Itoa(i) + "]"
}

// Take removes a member and returns it, or nil if it is absent or null.
func (o *Object) Take(name string) jsontext.Value {
	v := o.members[name]
	delete(o.members, name)
	if isNull(v) {
		return nil
	}
	return v
}

func (o *Object) into(name, want string, to any) bool {
	v := o.Take(name)
	if v == nil || o.r.err != nil {
		return false
	}
	if err := json.Unmarshal(v, to); err != nil {
		o.r.Malformed(o.path(name), "expected %s", want)
		return false
	}
	return true
}

func (o *Object) String(name string) (s string) {
	o.into(name, "a string", &s)
	return s
}

// Name returns a string that must be there and not be empty.
func (o *Object) Name(name string) string {
	s := o.String(name)
	if s == "" {
		o.r.Malformed(o.path(name), "is missing")
	}
	return s
}

func (o *Object) Bool(name string) (b bool) {
	o.into(name, "true or false", &b)
	return b
}

func (o *Object) Int(name string) (n int64) {
	if o.into(name, "a whole number", &n) && n < 0 {
		o.r.Malformed(o.path(name), "must not be negative")
	}
	return n
}

// Number returns a number as it was written.
func (o *Object) Number(name string) jsontext.Value {
	v := o.Take(name)
	if v != nil && v.Kind() != '0' {
		o.r.Malformed(o.path(name), "expected a number")
		return nil
	}
	return v
}

func (o *Object) Array(name string) []jsontext.Value {
	return o.r.Array(o.path(name), o.Take(name))
}

// Object returns a member as an object, or nil if it is absent.
func (o *Object) Object(name string) *Object {
	v := o.Take(name)
	if v == nil {
		return nil
	}
	return o.r.Object(o.path(name), v)
}

// Neutral takes members that change nothing when they have one of these values.
// Any other value is refused.
func (o *Object) Neutral(name string, values ...string) {
	v := o.Take(name)
	if v == nil {
		return
	}
	v = v.Clone()
	if v.Compact() != nil || !slices.Contains(values, string(v)) {
		o.refuse(name)
	}
}

func (o *Object) refuse(name string) {
	o.r.Refuse(o.path(name), "has no equivalent in the %s API. Remove it, or allow the route to leave it out with \"may_drop\"", o.r.Target.Title())
}

// Rest refuses every member that nobody took.
func (o *Object) Rest() {
	names := make([]string, 0, len(o.members))
	for name, v := range o.members {
		if !isNull(v) {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		o.refuse(names[0])
	}
}
