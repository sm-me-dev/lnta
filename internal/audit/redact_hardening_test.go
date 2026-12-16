package audit

import (
	"strings"
	"testing"
)

func TestRedactStringCoversProviderTokensAndJSON(t *testing.T) {
	cases := []string{
		"token ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		`{"password": "hunter2hunter2"}`,
		`{"api_key":"abcdef123456"}`,
		"AKIAABCDEFGHIJKLMNOP",
	}
	for _, in := range cases {
		out := redactString(in)
		for _, secret := range []string{"ghp_abcdef", "hunter2", "abcdef123456", "AKIAABCDEFGH"} {
			if strings.Contains(out, secret) {
				t.Errorf("redactString(%q) = %q still contains %q", in, out, secret)
			}
		}
	}
}
