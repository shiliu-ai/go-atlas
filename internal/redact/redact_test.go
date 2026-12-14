package redact

import (
	"net/url"
	"strings"
	"testing"
)

func TestRawQuery(t *testing.T) {
	if got := RawQuery(""); got != "" {
		t.Fatalf("empty = %q, want empty", got)
	}
	if got := RawQuery("page=1&sort=asc"); got != "page=1&sort=asc" {
		t.Fatalf("clean query changed: %q", got)
	}

	got := RawQuery("page=1&API_KEY=sk-123&token=abc&client_secret=xyz")
	for _, leaked := range []string{"sk-123", "abc", "xyz"} {
		if strings.Contains(got, leaked) {
			t.Errorf("leaked secret %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "page=1") {
		t.Errorf("non-sensitive param lost in %q", got)
	}

	if got := RawQuery("token=%ZZ"); got != "[REDACTED_INVALID_QUERY]" {
		t.Fatalf("invalid query = %q, want [REDACTED_INVALID_QUERY]", got)
	}
}

func TestURL(t *testing.T) {
	if got := URL(nil); got != "" {
		t.Fatalf("nil URL = %q, want empty", got)
	}

	u, err := url.Parse("https://alice:supersecret@api.example.com/v1/items?access_token=tok_1&page=2")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := URL(u)
	if strings.Contains(got, "supersecret") || strings.Contains(got, "tok_1") {
		t.Fatalf("leaked credential in redacted URL: %q", got)
	}
	if !strings.Contains(got, "page=2") || !strings.Contains(got, "api.example.com/v1/items") {
		t.Fatalf("unexpected redacted URL: %q", got)
	}
	// Original URL must not be mutated.
	if u.RawQuery != "access_token=tok_1&page=2" {
		t.Fatalf("original URL mutated: %q", u.RawQuery)
	}
}
