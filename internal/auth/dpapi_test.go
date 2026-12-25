package auth

import "testing"

func TestEncryptDecryptSecret(t *testing.T) {
	orig := "test-mtoken-value-1234567890"
	enc, err := EncryptSecret(orig)
	if err != nil {
		t.Fatalf("EncryptSecret failed: %v", err)
	}
	if enc == orig {
		t.Fatalf("expected ciphertext to differ from plaintext")
	}
	dec, err := DecryptSecret(enc)
	if err != nil {
		t.Fatalf("DecryptSecret failed: %v", err)
	}
	if dec != orig {
		t.Fatalf("round-trip mismatch: got %q want %q", dec, orig)
	}
	// Plaintext compatibility
	plain, err := DecryptSecret("legacy-plain-value")
	if err != nil || plain != "legacy-plain-value" {
		t.Fatalf("expected legacy plaintext passthrough, got %q err=%v", plain, err)
	}
}
