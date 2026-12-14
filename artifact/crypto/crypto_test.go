package crypto

import (
	"testing"
)

func TestAES_EncryptDecryptRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef") // 32 bytes (AES-256)
	c, err := NewAES(key)
	if err != nil {
		t.Fatalf("NewAES: %v", err)
	}

	plain := "sensitive-payload-123"
	ct1, err := c.EncryptString(plain)
	if err != nil {
		t.Fatalf("EncryptString: %v", err)
	}
	ct2, err := c.EncryptString(plain)
	if err != nil {
		t.Fatalf("EncryptString second: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("AES-GCM produced identical ciphertexts for same plaintext (nonce reuse)")
	}

	got, err := c.DecryptString(ct1)
	if err != nil {
		t.Fatalf("DecryptString: %v", err)
	}
	if got != plain {
		t.Fatalf("DecryptString = %q, want %q", got, plain)
	}

	if _, err := c.Decrypt("not-base64!!!"); err == nil {
		t.Fatal("expected error for invalid base64")
	}
	if _, err := c.Decrypt("AAAA"); err == nil {
		t.Fatal("expected error for too-short ciphertext")
	}
	if _, err := NewAES([]byte("short")); err == nil {
		t.Fatal("expected error for invalid AES key length")
	}
}

func TestPasswordHashAndCheck(t *testing.T) {
	hash, err := HashPassword("my-secret-pass")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := CheckPassword(hash, "my-secret-pass"); err != nil {
		t.Fatalf("CheckPassword valid: %v", err)
	}
	if err := CheckPassword(hash, "wrong-pass"); err == nil {
		t.Fatal("CheckPassword accepted wrong password")
	}
}
