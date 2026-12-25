// Package redact removes what looks like a secret or like personal data from
// text before it is stored. It works with patterns, so it misses things. It is a
// safety net and no reason to store more than needed.
package redact

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var patterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"private key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`)},
	{"token", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`)},
	{"key", regexp.MustCompile(`\b(sk|pk|rk|sy|ghp|gho|ghs|github_pat|xox[abposr]|glpat|npm|hf)[-_][A-Za-z0-9_-]{16,}`)},
	{"key", regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b|\bAIza[A-Za-z0-9_-]{30,}`)},
	{"credentials", regexp.MustCompile(`(?i)\b(bearer|basic) +[A-Za-z0-9._~+/=-]{16,}`)},
	{"email", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)},
	{"IBAN", regexp.MustCompile(`\b[A-Z]{2}\d{2}( ?[A-Z0-9]{4}){2,7}( ?[A-Z0-9]{1,3})?\b`)},
}

var digits = regexp.MustCompile(`\b\d([ -]?\d){12,18}\b`)

// Text replaces everything suspicious by a note of what was there.
func Text(s string, more []*regexp.Regexp) string {
	for _, p := range patterns {
		s = p.re.ReplaceAllLiteralString(s, "["+p.name+" removed]")
	}
	s = digits.ReplaceAllStringFunc(s, func(m string) string {
		if luhn(m) {
			return "[card number removed]"
		}
		return m
	})
	for _, re := range more {
		s = re.ReplaceAllLiteralString(s, "[removed]")
	}
	return s
}

// luhn checks the sum that card numbers carry, so that other long numbers stay.
func luhn(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] < '0' || s[i] > '9' {
			continue
		}
		d := int(s[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// JSON redacts all strings in a document. It looks at the decoded strings, since
// a pattern could be hidden behind escapes in the raw text. Images and files are
// replaced by their size.
func JSON(b []byte, more []*regexp.Regexp) (string, error) {
	v, err := walk(b, more)
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(v, json.Deterministic(true))
	return string(out), err
}

func walk(v jsontext.Value, more []*regexp.Regexp) (any, error) {
	switch v.Kind() {
	case '"':
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, err
		}
		if len(s) > 1000 && (strings.HasPrefix(s, "data:") || !strings.ContainsAny(s, " \n")) {
			return fmt.Sprintf("[%d bytes of data removed]", len(s)), nil
		}
		return Text(s, more), nil
	case '[':
		var list []jsontext.Value
		if err := json.Unmarshal(v, &list); err != nil {
			return nil, err
		}
		out := make([]any, len(list))
		for i := range list {
			var err error
			if out[i], err = walk(list[i], more); err != nil {
				return nil, err
			}
		}
		return out, nil
	case '{':
		var members map[string]jsontext.Value
		if err := json.Unmarshal(v, &members); err != nil {
			return nil, err
		}
		out := make(map[string]any, len(members))
		for name, member := range members {
			w, err := walk(member, more)
			if err != nil {
				return nil, err
			}
			out[Text(name, more)] = w
		}
		return out, nil
	}
	if !v.IsValid() {
		return nil, errors.New("redact: not valid JSON")
	}
	return v, nil // Numbers stay as they were written.
}
