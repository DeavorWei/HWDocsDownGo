package api

import (
	"errors"
	"strings"
	"testing"
)

func TestSanitizeQueryForLogRedactsSensitiveKeys(t *testing.T) {
	got := sanitizeQueryForLog("token=secret-token&page=2&mtoken=abc&keyword=switch")
	if strings.Contains(got, "secret-token") || strings.Contains(got, "mtoken=abc") {
		t.Fatalf("sensitive query values leaked: %q", got)
	}
	if !strings.Contains(got, "page=2") || !strings.Contains(got, "keyword=switch") {
		t.Fatalf("non-sensitive query values should be preserved: %q", got)
	}
	if got := sanitizeQueryForLog("%zz"); got != "<unparsable-query>" {
		t.Fatalf("expected unparsable marker, got %q", got)
	}
}

func TestSanitizeURLsInTextRemovesCredentialsAndQuery(t *testing.T) {
	text := `proxy test failed: Post "https://user:pass@proxy.example.com:8443/test?token=abc&sig=xyz#frag": dial tcp 1.2.3.4:443: timeout`
	got := sanitizeURLsInText(text)
	for _, secret := range []string{"pass", "user:", "token=abc", "sig=xyz", "frag"} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitized text still contains %q: %q", secret, got)
		}
	}
	for _, keep := range []string{"https://proxy.example.com:8443/test", "timeout"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("sanitized text missing %q: %q", keep, got)
		}
	}
	if got := sanitizeURLsInText("plain message"); got != "plain message" {
		t.Fatalf("plain text changed: %q", got)
	}
}

func TestErrorFieldNilAndSanitizesURL(t *testing.T) {
	if f := errorField(nil); f.String != "" {
		t.Fatalf("expected empty error field for nil, got %q", f.String)
	}
	f := errorField(errors.New("Get \"https://host.example/a?sign=secret\": timeout"))
	if strings.Contains(f.String, "secret") || !strings.Contains(f.String, "https://host.example/a") {
		t.Fatalf("unexpected sanitized error field: %q", f.String)
	}
}
