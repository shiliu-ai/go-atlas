package redact

import (
	"net/url"
	"strings"
)

// sensitiveQueryParams lists query parameter names (lowercase) whose values
// must be redacted before writing URLs to logs or telemetry spans.
var sensitiveQueryParams = map[string]bool{
	"access_token":         true,
	"refresh_token":        true,
	"id_token":             true,
	"token":                true,
	"api_key":              true,
	"apikey":               true,
	"secret":               true,
	"client_secret":        true,
	"password":             true,
	"sig":                  true,
	"signature":            true,
	"code":                 true,
	"x-amz-signature":      true,
	"x-amz-security-token": true,
	"x-amz-credential":     true,
}

// RawQuery redacts values of sensitive query parameters (case-insensitively)
// from a URL raw query string. If no sensitive parameters are present, raw is
// returned unchanged. Malformed query strings return "[REDACTED_INVALID_QUERY]"
// so embedded credentials are never echoed verbatim.
func RawQuery(raw string) string {
	if raw == "" {
		return ""
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "[REDACTED_INVALID_QUERY]"
	}
	redacted := false
	for k := range q {
		if sensitiveQueryParams[strings.ToLower(k)] {
			q.Set(k, "[REDACTED]")
			redacted = true
		}
	}
	if !redacted {
		return raw
	}
	return q.Encode()
}

// URL returns a log- and span-safe string representation of u with userinfo
// passwords (via url.URL.Redacted) and sensitive query parameter values redacted.
func URL(u *url.URL) string {
	if u == nil {
		return ""
	}
	clone := *u
	if clone.RawQuery != "" {
		clone.RawQuery = RawQuery(clone.RawQuery)
	}
	return clone.Redacted()
}
