package redact

import (
	"net/url"
	"strings"
	"testing"
)

func FuzzRawQuery(f *testing.F) {
	seeds := []string{
		"",
		"foo=bar",
		"token=secret&page=1",
		"TOKEN=secret&Api_Key=k",
		"x-amz-signature=abc&x-amz-credential=def&x-amz-security-token=ghi",
		"a=1&b=%zz",
		";;;===",
		"password=p1&password=p2",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	const secret = "ATLAS_FUZZ_SECRET_9f8e7d6c"

	f.Fuzz(func(t *testing.T, raw string) {
		// Must never panic on arbitrary input.
		_ = RawQuery(raw)

		// Invariant: a secret value placed under a sensitive query parameter
		// must never survive RawQuery redaction (unless the attacker-supplied
		// raw suffix itself already embedded the same marker under a benign key).
		if strings.Contains(raw, secret) {
			return
		}
		combined := "token=" + url.QueryEscape(secret)
		if raw != "" {
			combined += "&" + raw
		}
		got := RawQuery(combined)
		if strings.Contains(got, secret) {
			t.Fatalf("RawQuery leaked secret: input=%q output=%q", combined, got)
		}
	})
}

func FuzzURL(f *testing.F) {
	f.Add("https", "example.com", "/v1/items", "page=1&sort=asc")
	f.Add("http", "api.internal:8080", "/callback", "code=123&state=xyz")
	f.Add("https", "s3.amazonaws.com", "/bucket/key", "X-Amz-Signature=deadbeef")
	f.Add("https", "example.com", "/%2e%2e", "bad=%zz")

	const (
		passMarker = "ATLAS_FUZZ_PASS_1a2b3c"
		keyMarker  = "ATLAS_FUZZ_APIKEY_4d5e6f"
	)

	f.Fuzz(func(t *testing.T, scheme, host, path, extraQuery string) {
		if strings.Contains(path, passMarker) || strings.Contains(path, keyMarker) ||
			strings.Contains(host, passMarker) || strings.Contains(host, keyMarker) ||
			strings.Contains(extraQuery, passMarker) || strings.Contains(extraQuery, keyMarker) ||
			strings.Contains(scheme, passMarker) || strings.Contains(scheme, keyMarker) {
			return
		}

		q := "api_key=" + url.QueryEscape(keyMarker)
		if extraQuery != "" {
			q += "&" + extraQuery
		}
		u := &url.URL{
			Scheme:   scheme,
			User:     url.UserPassword("svc", passMarker),
			Host:     host,
			Path:     path,
			RawQuery: q,
		}

		got := URL(u)
		if strings.Contains(got, passMarker) {
			t.Fatalf("URL leaked userinfo password: %q", got)
		}
		if strings.Contains(got, keyMarker) {
			t.Fatalf("URL leaked sensitive query value: %q", got)
		}
	})
}
