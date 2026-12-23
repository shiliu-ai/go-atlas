package email

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shiliu-ai/go-atlas/atlas"
)

func TestNewSMTP_DefaultsAndValidation(t *testing.T) {
	e, err := NewSMTP(SMTPConfig{
		Host: "smtp.example.com",
		From: "noreply@example.com",
	})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	sc := e.(*smtpClient)
	if sc.cfg.Port != 587 {
		t.Fatalf("default Port = %d, want 587", sc.cfg.Port)
	}
	if sc.cfg.Timeout != defaultSMTPTimeout {
		t.Fatalf("default Timeout = %v, want %v", sc.cfg.Timeout, defaultSMTPTimeout)
	}

	if _, err := NewSMTP(SMTPConfig{
		Host: "smtp.example.com",
		From: "noreply@example.com\r\nBcc: evil@example.com",
	}); err == nil {
		t.Fatal("expected NewSMTP to reject CRLF in From")
	}

	if _, err := NewSMTP(SMTPConfig{
		Host: "smtp.example.com\r\nX-Evil: 1",
		From: "noreply@example.com",
	}); err == nil {
		t.Fatal("expected NewSMTP to reject CRLF in Host")
	}
}

func TestSMTP_SendNilRequestReturnsError(t *testing.T) {
	e, err := NewSMTP(SMTPConfig{
		Host: "smtp.example.com",
		From: "noreply@example.com",
	})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	if err := e.Send(context.Background(), nil); !errors.Is(err, ErrInvalidRecipient) {
		t.Fatalf("Send(nil) = %v, want ErrInvalidRecipient", err)
	}
}

func TestSMTP_RejectsHeaderInjection(t *testing.T) {
	e, err := NewSMTP(SMTPConfig{
		Host:    "smtp.example.com",
		From:    "noreply@example.com",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}

	cases := []struct {
		name string
		req  *SendRequest
	}{
		{
			name: "CRLF in From",
			req: &SendRequest{
				From:    "ok@example.com\r\nBcc: evil@example.com",
				To:      []string{"user@example.com"},
				Subject: "hi",
			},
		},
		{
			name: "LF in To",
			req: &SendRequest{
				To:      []string{"user@example.com\nBcc: evil@example.com"},
				Subject: "hi",
			},
		},
		{
			name: "CR in Cc",
			req: &SendRequest{
				To:      []string{"user@example.com"},
				Cc:      []string{"cc@example.com\rX-Evil: 1"},
				Subject: "hi",
			},
		},
		{
			name: "CRLF in ReplyTo",
			req: &SendRequest{
				To:      []string{"user@example.com"},
				ReplyTo: "reply@example.com\r\nBcc: evil@example.com",
				Subject: "hi",
			},
		},
		{
			name: "CRLF in Subject",
			req: &SendRequest{
				To:      []string{"user@example.com"},
				Subject: "Hello\r\nBcc: evil@example.com",
			},
		},
		{
			name: "CRLF in Attachment filename",
			req: &SendRequest{
				To:      []string{"user@example.com"},
				Subject: "Hello",
				Attachments: []Attachment{
					{Filename: "a.pdf\r\nX-Injected: yes", Content: []byte("x")},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.Send(context.Background(), tc.req)
			if err == nil {
				t.Fatal("expected error for injected header value, got nil")
			}
			if !strings.Contains(err.Error(), "must not contain") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSMTP_SendRespectsCancelledContext(t *testing.T) {
	e, err := NewSMTP(SMTPConfig{
		Host:    "192.0.2.1", // TEST-NET-1, non-routable
		Port:    587,
		From:    "noreply@example.com",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err = e.Send(ctx, &SendRequest{
		To:      []string{"user@example.com"},
		Subject: "Hello",
		Body:    "World",
	})
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Send took %v on already-cancelled ctx, want immediate abort", elapsed)
	}
}

func TestManager_HealthSucceedsWithoutDefaultInstance(t *testing.T) {
	dir := t.TempDir()
	yamlContent := `email:
  verify:
    driver: "smtp"
    smtp:
      host: "smtp.example.com"
      from: "verify@example.com"
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := atlas.NewE("email-named-only", atlas.WithConfigPaths(dir), Pillar())
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}
	m := Of(a)
	// No "default" instance configured and none initialized yet: Health must not fail.
	if err := m.Health(context.Background()); err != nil {
		t.Fatalf("Health() failed without default instance: %v", err)
	}
	if _, err := m.Get("verify"); err != nil {
		t.Fatalf("Get(verify): %v", err)
	}
}
