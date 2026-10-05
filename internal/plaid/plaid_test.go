package plaid

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, a *API, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// verify checks a Plaid-Verification JWT the way Plaid's docs describe,
// without the package's own code: the key from /webhook_verification_key/get,
// ES256 over header.claims, and the body's SHA-256 in the claims.
func verify(t *testing.T, a *API, jwt string, body []byte) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %s", jwt)
	}
	decode := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return b
	}
	var header map[string]string
	_ = json.Unmarshal(decode(parts[0]), &header)
	if header["alg"] != "ES256" || header["kid"] == "" {
		t.Fatalf("header %v", header)
	}
	code, out := call(t, a, "/_plaid/webhook_verification_key/get", `{"client_id":"c","secret":"s","key_id":"`+header["kid"]+`"}`)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	key := out["key"].(map[string]any)
	if key["kty"] != "EC" || key["crv"] != "P-256" || key["alg"] != "ES256" || key["kid"] != header["kid"] || key["expired_at"] != nil {
		t.Fatalf("key %v", key)
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(decode(key["x"].(string))), Y: new(big.Int).SetBytes(decode(key["y"].(string)))}
	sig := decode(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the JWT does not verify with the served key")
	}
	var claims map[string]any
	_ = json.Unmarshal(decode(parts[1]), &claims)
	sum := sha256.Sum256(body)
	if claims["request_body_sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("request_body_sha256 %v does not match the body", claims["request_body_sha256"])
	}
	return claims
}

func TestVerification(t *testing.T) {
	dir := t.TempDir()
	a, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"webhook_type":"TRANSFER","webhook_code":"TRANSFER_EVENTS_UPDATE","environment":"sandbox"}`)

	t.Run("a webhook's JWT verifies with the key Plaid serves for its kid", func(t *testing.T) {
		at := time.Unix(1700000000, 0)
		jwt, err := a.Sign(body, at)
		if err != nil {
			t.Fatal(err)
		}
		if claims := verify(t, a, jwt, body); claims["iat"] != float64(1700000000) {
			t.Fatalf("claims %v", claims)
		}
	})

	t.Run("the key survives a restart, so a receiver's cached key still verifies", func(t *testing.T) {
		again, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		if again.KeyID() != a.KeyID() {
			t.Fatalf("kid changed: %s → %s", a.KeyID(), again.KeyID())
		}
		jwt, _ := again.Sign(body, time.Now())
		verify(t, a, jwt, body)
	})

	refusals := []struct{ name, body, code string }{
		{"an unknown key id", `{"client_id":"c","secret":"s","key_id":"nope"}`, "INVALID_WEBHOOK_VERIFICATION_KEY_ID"},
		{"a request without credentials", `{"key_id":"x"}`, "MISSING_FIELDS"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			code, out := call(t, a, "/_plaid/webhook_verification_key/get", c.body)
			if code != 400 || out["error_code"] != c.code || out["error_type"] == nil {
				t.Fatalf("%d %v", code, out)
			}
		})
	}
}

func TestTransferEvents(t *testing.T) {
	t.Run("sync returns the queued events after after_id, numbered in order", func(t *testing.T) {
		a, _ := New(t.TempDir())
		first, err := a.Queue(EventInput{TransferID: "tr_1", EventType: "pending", Amount: "250", AccountID: "acc_9"})
		if err != nil {
			t.Fatal(err)
		}
		second, err := a.Queue(EventInput{TransferID: "tr_1", EventType: "returned", ReturnCode: "R02"})
		if err != nil {
			t.Fatal(err)
		}
		if first.EventID != 1 || second.EventID != 2 {
			t.Fatalf("event ids %d %d", first.EventID, second.EventID)
		}

		code, out := call(t, a, "/_plaid/transfer/event/sync", `{"client_id":"c","secret":"s","after_id":1}`)

		events, _ := out["transfer_events"].([]any)
		if code != 200 || len(events) != 1 || out["has_more"] != false {
			t.Fatalf("%d %v", code, out)
		}
		e := events[0].(map[string]any)
		want := map[string]any{"event_id": float64(2), "event_type": "returned", "transfer_id": "tr_1", "account_id": "acc_9",
			"transfer_type": "debit", "transfer_amount": "250.00", "sweep_id": nil, "funding_account_id": nil}
		for k, v := range want {
			if e[k] != v {
				t.Errorf("%s = %v, want %v", k, e[k], v)
			}
		}
		reason, _ := e["failure_reason"].(map[string]any)
		if reason["failure_code"] != "R02" || reason["ach_return_code"] != "R02" || reason["description"] != "Account closed" {
			t.Fatalf("failure_reason %v", e["failure_reason"])
		}
		if _, err := time.Parse(time.RFC3339, e["timestamp"].(string)); err != nil {
			t.Fatalf("timestamp %v", e["timestamp"])
		}
		if first.FailureReason != nil {
			t.Fatalf("a pending event has a failure reason: %+v", first.FailureReason)
		}
	})

	t.Run("sync pages by count", func(t *testing.T) {
		a, _ := New(t.TempDir())
		for range 3 {
			_, _ = a.Queue(EventInput{TransferID: "tr_1"})
		}
		_, out := call(t, a, "/_plaid/transfer/event/sync", `{"client_id":"c","secret":"s","after_id":0,"count":2}`)
		if events, _ := out["transfer_events"].([]any); len(events) != 2 || out["has_more"] != true {
			t.Fatalf("%v", out)
		}
	})

	refusals := []struct {
		name string
		in   EventInput
		want string
	}{
		{"no transfer id", EventInput{}, "transfer_id is required"},
		{"an unknown event type", EventInput{TransferID: "t", EventType: "done"}, "event_type"},
		{"an amount that is not a decimal", EventInput{TransferID: "t", Amount: "lots"}, "not a positive decimal"},
		{"an unknown return code", EventInput{TransferID: "t", EventType: "failed", ReturnCode: "R99"}, "return code"},
	}
	for _, c := range refusals {
		t.Run("refuses "+c.name, func(t *testing.T) {
			a, _ := New(t.TempDir())
			if _, err := a.Queue(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if len(a.Events()) != 0 {
				t.Fatal("queued anyway")
			}
		})
	}

	t.Run("sync refuses a request without after_id", func(t *testing.T) {
		a, _ := New(t.TempDir())
		code, out := call(t, a, "/_plaid/transfer/event/sync", `{"client_id":"c","secret":"s"}`)
		if code != 400 || out["error_code"] != "MISSING_FIELDS" {
			t.Fatalf("%d %v", code, out)
		}
	})
}
