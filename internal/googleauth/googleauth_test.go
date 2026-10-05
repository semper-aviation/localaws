package googleauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

var now = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

func sign(t *testing.T, key *rsa.PrivateKey, alg string, claims map[string]any) string {
	t.Helper()
	header, _ := json.Marshal(map[string]string{"alg": alg, "typ": "JWT"})
	payload, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// claimsFor are what firebase-admin's credential.cert signs.
func claimsFor(iss string, edit func(map[string]any)) map[string]any {
	c := map[string]any{
		"iss": iss, "aud": "https://accounts.google.com/o/oauth2/token",
		"scope": "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/firebase.messaging",
		"iat":   now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
	if edit != nil {
		edit(c)
	}
	return c
}

func post(api http.Handler, path, contentType, body string) (*httptest.ResponseRecorder, map[string]any) {
	req := httptest.NewRequest("POST", Prefix+path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func grantForm(assertion string) string {
	return url.Values{"grant_type": {jwtBearer}, "assertion": {assertion}}.Encode()
}

func TestServiceAccountIsKeptInTheDataDir(t *testing.T) {
	dir := t.TempDir()
	sa, err := LoadServiceAccount(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "google", "service-account-key.pem"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", info, err)
	}
	again, err := LoadServiceAccount(dir)
	if err != nil || again.KeyID() != sa.KeyID() {
		t.Fatalf("reloaded a different key: %v", err)
	}

	var file map[string]string
	if err := json.Unmarshal([]byte(sa.JSON()), &file); err != nil {
		t.Fatal(err)
	}
	if file["type"] != "service_account" || file["project_id"] != ProjectID || file["client_email"] != ClientEmail || len(file["private_key_id"]) != 40 || len(file["client_id"]) != 21 || file["token_uri"] != "https://oauth2.googleapis.com/token" {
		t.Fatalf("%v", file)
	}
	block, _ := pem.Decode([]byte(file["private_key"]))
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("private_key %q", file["private_key"])
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err != nil || key.(*rsa.PrivateKey).N.BitLen() != 2048 {
		t.Fatalf("private_key: %v", err)
	}
}

func TestTokenEndpoint(t *testing.T) {
	logx.SetQuiet(true)
	sa, err := LoadServiceAccount(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	var mu sync.Mutex
	var passedOn []*http.Request
	var passedBodies []string
	passed := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(passedOn)
	}
	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		passedOn = append(passedOn, r)
		passedBodies = append(passedBodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`)
	}))
	t.Cleanup(google.Close)
	api := &TokenAPI{Account: sa, Upstream: google.URL, Now: func() time.Time { return now }}

	t.Run("grants the dummy account a token at each of Google's token paths", func(t *testing.T) {
		for _, path := range []string{"/token", "/o/oauth2/token", "/oauth2/v4/token"} {
			rec, out := post(api, path, "application/x-www-form-urlencoded", grantForm(sign(t, sa.key, "RS256", claimsFor(ClientEmail, nil))))
			token, _ := out["access_token"].(string)
			if rec.Code != 200 || !strings.HasPrefix(token, "ya29.") || out["expires_in"] != float64(3599) || out["token_type"] != "Bearer" {
				t.Fatalf("%s: %d %v", path, rec.Code, out)
			}
		}
	})
	t.Run("accepts each audience Google does, and a JSON body", func(t *testing.T) {
		for _, aud := range []string{"https://oauth2.googleapis.com/token", "https://www.googleapis.com/oauth2/v4/token"} {
			assertion := sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) { c["aud"] = aud }))
			body, _ := json.Marshal(map[string]string{"grant_type": jwtBearer, "assertion": assertion})
			if rec, out := post(api, "/token", "application/json", string(body)); rec.Code != 200 {
				t.Fatalf("%s: %d %v", aud, rec.Code, out)
			}
		}
	})

	t.Run("refuses an assertion for the dummy account as Google would", func(t *testing.T) {
		const timeframe = "Invalid JWT: Token must be a short-lived token (60 minutes) and in a reasonable timeframe. Check your iat and exp values in the JWT claim."
		cases := []struct {
			name      string
			assertion string
			code      string
			want      string
		}{
			{"signed by another key", sign(t, other, "RS256", claimsFor(ClientEmail, nil)), "invalid_grant", "Invalid JWT Signature."},
			{"another algorithm", strings.Replace(sign(t, sa.key, "RS256", claimsFor(ClientEmail, nil)), base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)), base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)), 1), "invalid_grant", "Invalid JWT Signature."},
			{"the wrong audience", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) { c["aud"] = "https://fcm.googleapis.com/" })), "invalid_grant", "Invalid JWT: Failed audience check. The right audience is https://oauth2.googleapis.com/token"},
			{"expired", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) {
				c["iat"], c["exp"] = now.Add(-2*time.Hour).Unix(), now.Add(-time.Hour).Unix()
			})), "invalid_grant", timeframe},
			{"issued in the future", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) {
				c["iat"], c["exp"] = now.Add(10*time.Minute).Unix(), now.Add(40*time.Minute).Unix()
			})), "invalid_grant", timeframe},
			{"living over an hour", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) { c["exp"] = now.Add(61 * time.Minute).Unix() })), "invalid_grant", timeframe},
			{"no exp", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) { delete(c, "exp") })), "invalid_grant", timeframe},
			{"no scope", sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) { delete(c, "scope") })), "invalid_scope", "Invalid OAuth scope or ID token audience provided."},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				before := passed()
				rec, out := post(api, "/token", "application/x-www-form-urlencoded", grantForm(c.assertion))
				if rec.Code != 400 || out["error"] != c.code || out["error_description"] != c.want {
					t.Fatalf("%d %v", rec.Code, out)
				}
				if passed() != before {
					t.Fatal("passed the dummy account's assertion on to Google")
				}
			})
		}
	})

	t.Run("answers a target_audience grant with an ID token", func(t *testing.T) {
		assertion := sign(t, sa.key, "RS256", claimsFor(ClientEmail, func(c map[string]any) {
			delete(c, "scope")
			c["target_audience"] = "https://api.example.test"
		}))
		rec, out := post(api, "/token", "application/x-www-form-urlencoded", grantForm(assertion))
		parts := strings.Split(out["id_token"].(string), ".")
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		_ = json.Unmarshal(payload, &claims)
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		if rec.Code != 200 || claims["aud"] != "https://api.example.test" || claims["email"] != ClientEmail || rsa.VerifyPKCS1v15(&sa.key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			t.Fatalf("%d %v", rec.Code, claims)
		}
	})

	t.Run("passes another account's request on to Google unchanged", func(t *testing.T) {
		cases := []struct{ name, path, body string }{
			{"a service account's assertion", "/o/oauth2/token", grantForm(sign(t, other, "RS256", claimsFor("real@real-project.iam.gserviceaccount.com", nil)))},
			{"a user's refresh token", "/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"1//x"}, "client_id": {"c"}, "client_secret": {"s"}}.Encode()},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				before := passed()
				rec, out := post(api, c.path, "application/x-www-form-urlencoded", c.body)
				if passed() != before+1 {
					t.Fatalf("passed on %d requests", passed()-before)
				}
				mu.Lock()
				defer mu.Unlock()
				got := passedOn[len(passedOn)-1]
				if got.URL.Path != c.path || passedBodies[len(passedBodies)-1] != c.body || got.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Fatalf("passed on %s %q %v", got.URL.Path, passedBodies[len(passedBodies)-1], got.Header)
				}
				// Google's answer is relayed as it is.
				if rec.Code != 400 || out["error"] != "invalid_grant" {
					t.Fatalf("%d %v", rec.Code, out)
				}
			})
		}
	})

	t.Run("says when Google can't be reached", func(t *testing.T) {
		down := &TokenAPI{Account: sa, Upstream: "http://127.0.0.1:1", Now: api.Now}
		rec, out := post(down, "/token", "application/x-www-form-urlencoded", grantForm(sign(t, other, "RS256", claimsFor("real@real-project.iam.gserviceaccount.com", nil))))
		if rec.Code != http.StatusBadGateway || out["error"] != "temporarily_unavailable" {
			t.Fatalf("%d %v", rec.Code, out)
		}
	})

	t.Run("answers only the token paths", func(t *testing.T) {
		if rec, _ := post(api, "/tokeninfo", "application/x-www-form-urlencoded", ""); rec.Code != 404 {
			t.Fatalf("other path: %d", rec.Code)
		}
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest("GET", Prefix+"/token", nil))
		if rec.Code != 404 {
			t.Fatalf("GET: %d", rec.Code)
		}
	})
}
