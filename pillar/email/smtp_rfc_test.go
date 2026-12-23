package email

import (
	"strings"
	"testing"
)

func TestSMTP_RFC5322Base64LineWrapAndRFC2231Filename(t *testing.T) {
	c := &smtpClient{cfg: SMTPConfig{Host: "mail.example.com", From: "Atlas <noreply@example.com>"}}

	// Body > 1 KiB ensures base64 output exceeds 998 octets if unwrapped.
	longBody := strings.Repeat("<p>Hello Atlas!</p>", 80)
	msg := string(c.buildMessage("Atlas <noreply@example.com>", &SendRequest{
		To:      []string{"User <alice@example.com>"},
		Subject: "Test",
		Body:    longBody,
		Attachments: []Attachment{
			{
				Filename: "年度报告.pdf",
				Content:  []byte(strings.Repeat("ABCD", 300)),
				MIMEType: "application/pdf",
			},
		},
	}))

	for i, line := range strings.Split(msg, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line %d exceeds RFC 5322 998-octet limit (len=%d)", i, len(line))
		}
	}
	if !strings.Contains(msg, "filename*=utf-8''") {
		t.Fatalf("expected RFC 2231 encoded non-ASCII attachment filename, got:\n%s", msg)
	}
}

func TestSMTP_ExtractEnvelopeAddress(t *testing.T) {
	got, err := extractEnvelopeAddress("Atlas Support <noreply@example.com>")
	if err != nil || got != "noreply@example.com" {
		t.Fatalf("extractEnvelopeAddress display-name = %q, %v", got, err)
	}
	got, err = extractEnvelopeAddress("plain@example.com")
	if err != nil || got != "plain@example.com" {
		t.Fatalf("extractEnvelopeAddress bare = %q, %v", got, err)
	}
}
