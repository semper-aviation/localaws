package kms

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// goodwinPII is the key ARN alias/goodwin-pii stands for.
const goodwinPII = "arn:aws:kms:us-east-2:000000000000:key/98fc1338-15ff-6fbf-f110-1e3d7f4f747b"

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
	if arn != goodwinPII {
		t.Fatalf("KeyId %s, want the key ARN %s", arn, goodwinPII)
	}

	t.Run("an alias name, an alias ARN and the key ARN name the same key", func(t *testing.T) {
		for _, keyID := range []string{"alias/goodwin-pii", "arn:aws:kms:us-east-2:000000000000:alias/goodwin-pii", goodwinPII, "98fc1338-15ff-6fbf-f110-1e3d7f4f747b"} {
			plain, arn, err := api.Decrypt(blob, keyID, ctx)
			if err != nil || string(plain) != "X1234567" || arn != goodwinPII {
				t.Errorf("Decrypt with %s = %q, %s, %v", keyID, plain, arn, err)
			}
		}
	})

	t.Run("decrypts a value encrypted when an alias was its own key", func(t *testing.T) {
		aliasARN := "arn:aws:kms:us-east-2:000000000000:alias/goodwin-pii"
		gcm, _ := newGCM(api.dataKey(aliasARN))
		nonce := make([]byte, gcm.NonceSize())
		_, _ = rand.Read(nonce)
		var old bytes.Buffer
		old.Write(magic)
		_ = binary.Write(&old, binary.BigEndian, uint16(len(aliasARN)))
		old.WriteString(aliasARN)
		old.Write(nonce)
		old.Write(gcm.Seal(nil, nonce, []byte("X7654321"), aad(ctx)))
		plain, arn, err := api.Decrypt(old.Bytes(), "alias/goodwin-pii", ctx)
		if err != nil || string(plain) != "X7654321" || arn != goodwinPII {
			t.Fatalf("got %q, %s, %v", plain, arn, err)
		}
	})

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

func TestKMSRequests(t *testing.T) {
	api, err := New(t.TempDir(), "us-east-2", "000000000000")
	if err != nil {
		t.Fatal(err)
	}
	call := func(action, body string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("X-Amz-Target", "TrentService."+action)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	errorCases := []struct {
		name, action, body, errorType string
	}{
		{"GenerateDataKey with KeySpec and NumberOfBytes", "GenerateDataKey", `{"KeyId":"alias/k","KeySpec":"AES_256","NumberOfBytes":32}`, "ValidationException"},
		{"GenerateDataKey with neither", "GenerateDataKey", `{"KeyId":"alias/k"}`, "ValidationException"},
		{"GenerateDataKey with 1025 bytes", "GenerateDataKey", `{"KeyId":"alias/k","NumberOfBytes":1025}`, "ValidationException"},
		{"GenerateDataKey with an unknown KeySpec", "GenerateDataKey", `{"KeyId":"alias/k","KeySpec":"AES_512"}`, "ValidationException"},
		{"Encrypt with an asymmetric algorithm", "Encrypt", `{"KeyId":"alias/k","Plaintext":"eA==","EncryptionAlgorithm":"RSAES_OAEP_SHA_256"}`, "InvalidKeyUsageException"},
		{"Encrypt of 4097 bytes", "Encrypt", `{"KeyId":"alias/k","Plaintext":"` + strings.Repeat("eHh4", 1365) + `eHg="}`, "ValidationException"},
		{"Encrypt as a dry run", "Encrypt", `{"KeyId":"alias/k","Plaintext":"eA==","DryRun":true}`, "DryRunOperationException"},
		{"Decrypt with no ciphertext", "Decrypt", `{}`, "ValidationException"},
	}
	for _, c := range errorCases {
		t.Run(c.name, func(t *testing.T) {
			status, out := call(c.action, c.body)
			if status != http.StatusBadRequest || out["__type"] != c.errorType {
				t.Fatalf("got %d %v, want 400 %s", status, out, c.errorType)
			}
		})
	}

	t.Run("GenerateDataKey and Decrypt report the key ARN and its key material", func(t *testing.T) {
		status, generated := call("GenerateDataKey", `{"KeyId":"alias/goodwin-pii","KeySpec":"AES_128"}`)
		if status != http.StatusOK {
			t.Fatalf("%d %v", status, generated)
		}
		plain, _ := generated["Plaintext"].(string)
		if generated["KeyId"] != goodwinPII || len(plain) != 24 { // 16 bytes in base64
			t.Errorf("GenerateDataKey = %v", generated)
		}
		if id, _ := generated["KeyMaterialId"].(string); !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(id) {
			t.Errorf("KeyMaterialId %q is not 64 hex digits", id)
		}
		_, decrypted := call("Decrypt", `{"CiphertextBlob":"`+generated["CiphertextBlob"].(string)+`"}`)
		if decrypted["Plaintext"] != plain || decrypted["KeyId"] != goodwinPII || decrypted["KeyMaterialId"] != generated["KeyMaterialId"] {
			t.Errorf("Decrypt = %v, generated %v", decrypted, generated)
		}
	})
}
