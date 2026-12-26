package downloader

import (
	"errors"
	"strings"
	"testing"
)

func TestSafeURLForLogRedactsQueryAndCredentials(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"query", "https://download.houp.huawei.com/dl?sign=abc&token=xyz", "https://download.houp.huawei.com/dl?<redacted>"},
		{"userinfo", "https://user:secret@example.com/path?token=abc", "https://example.com/path?<redacted>"},
		{"noQuery", "https://example.com/path", "https://example.com/path"},
		{"empty", "", ""},
	}
	for _, c := range cases {
		if got := safeURLForLog(c.in); got != c.want {
			t.Errorf("%s: safeURLForLog(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestSafeErrForLogRedactsURLs(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		mustHidden []string
		mustHave   []string
	}{
		{
			name:       "signed query",
			err:        errors.New("Get \"https://example.com/dl?sig=secret&token=abc\": dial tcp 1.2.3.4:443: timeout"),
			mustHidden: []string{"sig=", "secret", "token="},
			mustHave:   []string{"https://example.com/dl?<redacted>", "timeout"},
		},
		{
			name:       "userinfo",
			err:        errors.New("request failed: https://user:pass@example.com/a?token=1 failed"),
			mustHidden: []string{"pass", "user:", "token=1"},
			mustHave:   []string{"https://example.com/a?<redacted>", "request failed"},
		},
	}
	for _, c := range cases {
		got := safeErrForLog(c.err)
		for _, h := range c.mustHidden {
			if strings.Contains(got, h) {
				t.Errorf("%s: sanitized error %q still contains %q", c.name, got, h)
			}
		}
		for _, h := range c.mustHave {
			if !strings.Contains(got, h) {
				t.Errorf("%s: sanitized error %q missing %q", c.name, got, h)
			}
		}
	}
}
