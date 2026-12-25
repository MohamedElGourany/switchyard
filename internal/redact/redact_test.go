package redact

import (
	"regexp"
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"write to ann.b+c@mail.example.org now":                "write to [email removed] now",
		"key sk-ant-" + strings.Repeat("x9", 12) + "!":         "key [key removed]!",
		"AKIAABCDEFGHIJKLMNOP":                                 "[key removed]",
		"Authorization: Bearer abcdefghijklmnop1234":           "Authorization: [credentials removed]",
		"card 4111 1111 1111 1111, order 4111 1111 1111 1112":  "card [card number removed], order 4111 1111 1111 1112",
		"pay to CH93 0076 2011 6238 5295 7 today":              "pay to [IBAN removed] today",
		"-----BEGIN RSA PRIVATE KEY-----\nabc\ndef":            "[private key removed]",
		"jwt eyJhbGciOiJI.eyJzdWIiOiIx.c2lnbmF0dXJl end":       "jwt [token removed] end",
		"call me at 12 or 13, version 1.2.3, see user@machine": "call me at 12 or 13, version 1.2.3, see user@machine",
		"patient P-1234": "patient [removed]",
	} {
		if got := Text(in, []*regexp.Regexp{regexp.MustCompile(`P-\d+`)}); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestJSONLooksBehindEscapes(t *testing.T) {
	in := `{"a":["\u0061nn\u0040example.org"],"ann@example.org":1,"n":12345678901234567,"img":"` + strings.Repeat("QUJD", 1000) + `"}`
	got, err := JSON([]byte(in), nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "example.org") || !strings.Contains(got, "4000 bytes of data removed") || !strings.Contains(got, `"n":12345678901234567`) {
		t.Errorf("got %s", got)
	}
	if _, err := JSON([]byte("{"), nil); err == nil {
		t.Error("broken JSON was accepted")
	}
}
