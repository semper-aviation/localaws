package kms

import (
	"errors"
	"testing"
)

func TestKMS(t *testing.T) {
	dir := t.TempDir()
	api, err := New(dir, "us-east-2", "000000000000")
	if err != nil {
		t.Fatal(err)
	}
	ctx := map[string]string{"purpose": "passport"}
	blob, arn, err := api.Encrypt("alias/goodwin-pii", []byte("X1234567"), ctx)
	if err != nil {
		t.Fatal(err)
	}
	if arn != "arn:aws:kms:us-east-2:000000000000:alias/goodwin-pii" {
		t.Fatalf("arn %s", arn)
	}

	t.Run("decrypts after a restart with the same data directory", func(t *testing.T) {
		reloaded, err := New(dir, "us-east-2", "000000000000")
		if err != nil {
			t.Fatal(err)
		}
		plain, _, err := reloaded.Decrypt(blob, "", ctx)
		if err != nil || string(plain) != "X1234567" {
			t.Fatalf("got %q, %v", plain, err)
		}
	})

	cases := []struct {
		name    string
		blob    []byte
		keyID   string
		ctx     map[string]string
		errCode string
	}{
		{"rejects a different encryption context", blob, "", map[string]string{"purpose": "other"}, "InvalidCiphertextException"},
		{"rejects ciphertext real KMS produced", []byte("AQICAHh…real-kms-blob"), "", ctx, "InvalidCiphertextException"},
		{"rejects the wrong key id", blob, "alias/another-key", ctx, "IncorrectKeyException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := api.Decrypt(c.blob, c.keyID, c.ctx)
			var ke *kmsError
			if !errors.As(err, &ke) || ke.code != c.errCode {
				t.Fatalf("got %v, want %s", err, c.errCode)
			}
		})
	}

	t.Run("a different data directory has a different key", func(t *testing.T) {
		other, _ := New(t.TempDir(), "us-east-2", "000000000000")
		if _, _, err := other.Decrypt(blob, "", ctx); err == nil {
			t.Fatal("decrypted with another master key")
		}
	})
}
