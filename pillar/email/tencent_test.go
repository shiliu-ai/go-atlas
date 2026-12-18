package email

import (
	"context"
	"errors"
	"testing"
)

func TestTencentEmail_InputValidationAndDefaults(t *testing.T) {
	svc, err := NewTencent(TencentConfig{
		SecretID:  "test-id",
		SecretKey: "test-key",
		From:      "noreply@example.com",
	})
	if err != nil {
		t.Fatalf("NewTencent: %v", err)
	}
	te, ok := svc.(*TencentEmail)
	if !ok {
		t.Fatalf("expected *TencentEmail, got %T", svc)
	}
	if te.cfg.Region != "ap-hongkong" {
		t.Fatalf("default Region = %q, want ap-hongkong", te.cfg.Region)
	}

	if err := svc.Send(context.Background(), nil); !errors.Is(err, ErrInvalidRecipient) {
		t.Fatalf("Send(nil) = %v, want ErrInvalidRecipient", err)
	}
	if err := svc.Send(context.Background(), &SendRequest{}); !errors.Is(err, ErrInvalidRecipient) {
		t.Fatalf("Send(empty To) = %v, want ErrInvalidRecipient", err)
	}
	if err := svc.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}
