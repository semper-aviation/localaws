// Package googleauth stands in for Google's OAuth token endpoint, so the
// Google SDKs (firebase-admin's credential.cert, google-auth-library) get an
// access token for a dummy service account without reaching Google. A token
// request for any other account is passed on to Google unchanged, so a real
// service account (Firebase Auth in an API, say) keeps working.
package googleauth

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// Prefix is the token endpoint's path on the localaws server.
const Prefix = "/_google-oauth"

// The dummy service account's project and identity.
const (
	ProjectID   = "localaws"
	ClientEmail = "localaws@localaws.iam.gserviceaccount.com"
)

// ServiceAccount is localaws's dummy service account: a real RSA key, so the
// SDKs parse and sign with it, that only localaws accepts.
type ServiceAccount struct {
	key *rsa.PrivateKey
}

// LoadServiceAccount reads the key kept in dataDir, creating it on first use.
func LoadServiceAccount(dataDir string) (*ServiceAccount, error) {
	path := filepath.Join(dataDir, "google", "service-account-key.pem")
	if raw, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(raw)
		if block == nil {
			return nil, fmt.Errorf("%s is not PEM", path)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s is not an RSA key", path)
		}
		return &ServiceAccount{key: key}, nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	sa := &ServiceAccount{key: key}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return sa, os.WriteFile(path, []byte(sa.PrivateKeyPEM()), 0o600)
}

// PrivateKeyPEM is the key as Google's key files hold it (PKCS #8).
func (sa *ServiceAccount) PrivateKeyPEM() string {
	der, _ := x509.MarshalPKCS8PrivateKey(sa.key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// KeyID is the key's private_key_id: 40 hex characters, as Google's are.
func (sa *ServiceAccount) KeyID() string {
	der, _ := x509.MarshalPKIXPublicKey(&sa.key.PublicKey)
	sum := sha1.Sum(der)
	return hex.EncodeToString(sum[:])
}

// clientID is a stable 21-digit number, as Google's client_id is.
func (sa *ServiceAccount) clientID() string {
	sum := sha256.Sum256([]byte(sa.KeyID()))
	return fmt.Sprintf("1%020d", binary.BigEndian.Uint64(sum[:8]))
}

// JSON is the service account's key file.
func (sa *ServiceAccount) JSON() string {
	raw, _ := json.Marshal(map[string]string{
		"type":                        "service_account",
		"project_id":                  ProjectID,
		"private_key_id":              sa.KeyID(),
		"private_key":                 sa.PrivateKeyPEM(),
		"client_email":                ClientEmail,
		"client_id":                   sa.clientID(),
		"auth_uri":                    "https://accounts.google.com/o/oauth2/auth",
		"token_uri":                   "https://oauth2.googleapis.com/token",
		"auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
		"client_x509_cert_url":        "https://www.googleapis.com/robot/v1/metadata/x509/" + url.PathEscape(ClientEmail),
		"universe_domain":             "googleapis.com",
	})
	return string(raw)
}

// TokenAPI serves the token endpoint under Prefix, at each path Google's
// SDKs post to.
type TokenAPI struct {
	Account *ServiceAccount
	// Upstream replaces https://<Google's host> when passing a request on;
	// tests point it at a stub.
	Upstream string
	Client   *http.Client
	Now      func() time.Time
}

// tokenPaths are the token endpoint's paths on each of its hosts.
var tokenPaths = map[string]string{
	"/token":           "oauth2.googleapis.com",
	"/o/oauth2/token":  "accounts.google.com", // firebase-admin's credential.cert
	"/oauth2/v4/token": "www.googleapis.com",  // gtoken, older google-auth-library
}

// audiences are the aud values Google accepts in a JWT bearer grant.
var audiences = []string{
	"https://oauth2.googleapis.com/token",
	"https://accounts.google.com/o/oauth2/token",
	"https://www.googleapis.com/oauth2/v4/token",
}

const jwtBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"

func (a *TokenAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, Prefix)
	host, ok := tokenPaths[path]
	if !ok || r.Method != http.MethodPost {
		oauthError(w, http.StatusNotFound, "invalid_request", "localaws's Google OAuth fake only answers POST "+Prefix+"/token")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "unreadable body")
		return
	}
	form := tokenForm(r.Header.Get("Content-Type"), raw)
	if form.Get("grant_type") == jwtBearer {
		if claims, ok := ownAssertion(form.Get("assertion")); ok {
			a.grant(w, form.Get("assertion"), claims)
			return
		}
	}
	a.passOn(w, r, host, path, raw)
}

// tokenForm reads the request as Google does: a form, or JSON.
func tokenForm(contentType string, raw []byte) url.Values {
	if mediaType, _, _ := mime.ParseMediaType(contentType); mediaType == "application/json" {
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		form := url.Values{}
		for k, v := range fields {
			if s, ok := v.(string); ok {
				form.Set(k, s)
			}
		}
		return form
	}
	form, _ := url.ParseQuery(string(raw))
	return form
}

type claims struct {
	Iss            string   `json:"iss"`
	Scope          string   `json:"scope"`
	Aud            audience `json:"aud"`
	Exp            *float64 `json:"exp"`
	Iat            *float64 `json:"iat"`
	TargetAudience string   `json:"target_audience"`
}

// audience is a JWT aud: a string or a list of them.
type audience []string

func (a *audience) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// ownAssertion decodes an assertion issued by the dummy account. Its
// signature is checked by grant: an assertion naming this account that does
// not verify is refused here, never sent to Google.
func ownAssertion(assertion string) (claims, bool) {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return claims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return claims{}, false
	}
	var c claims
	if json.Unmarshal(payload, &c) != nil || c.Iss != ClientEmail {
		return claims{}, false
	}
	return c, true
}

// grant answers a JWT bearer grant for the dummy account, checking what
// Google checks: https://developers.google.com/identity/protocols/oauth2/service-account#httprest
func (a *TokenAPI) grant(w http.ResponseWriter, assertion string, c claims) {
	if err := a.verify(assertion); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Invalid JWT Signature.")
		return
	}
	if !slices.ContainsFunc(c.Aud, func(aud string) bool { return slices.Contains(audiences, aud) }) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Invalid JWT: Failed audience check. The right audience is https://oauth2.googleapis.com/token")
		return
	}
	now := a.now()
	if c.Exp == nil || c.Iat == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Invalid JWT: Token must be a short-lived token (60 minutes) and in a reasonable timeframe. Check your iat and exp values in the JWT claim.")
		return
	}
	exp, iat := time.Unix(int64(*c.Exp), 0), time.Unix(int64(*c.Iat), 0)
	if !now.Before(exp) || iat.After(now.Add(clockSkew)) || exp.Sub(iat) > time.Hour || exp.Before(iat) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "Invalid JWT: Token must be a short-lived token (60 minutes) and in a reasonable timeframe. Check your iat and exp values in the JWT claim.")
		return
	}
	switch {
	case c.Scope != "":
		logx.Printf("google", "issued a local access token to %s", ClientEmail)
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "ya29.localaws-" + randomHex(24), "expires_in": 3599, "token_type": "Bearer"})
	case c.TargetAudience != "":
		token, err := a.idToken(c.TargetAudience)
		if err != nil {
			oauthError(w, http.StatusInternalServerError, "internal_failure", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id_token": token})
	default:
		oauthError(w, http.StatusBadRequest, "invalid_scope", "Invalid OAuth scope or ID token audience provided.")
	}
}

// clockSkew is how far ahead of localaws's clock an iat may be.
const clockSkew = 5 * time.Minute

func (a *TokenAPI) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// verify checks an RS256 signature against the dummy account's key.
func (a *TokenAPI) verify(assertion string) error {
	parts := strings.Split(assertion, ".")
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return err
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(header, &h) != nil || h.Alg != "RS256" {
		return errors.New("not RS256")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return rsa.VerifyPKCS1v15(&a.Account.key.PublicKey, crypto.SHA256, sum[:], sig)
}

// idToken is the OIDC token Google answers a target_audience grant with.
func (a *TokenAPI) idToken(aud string) (string, error) {
	now := a.now().Unix()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": a.Account.KeyID()})
	payload, _ := json.Marshal(map[string]any{
		"iss": "https://accounts.google.com", "aud": aud, "azp": ClientEmail, "sub": a.Account.clientID(),
		"email": ClientEmail, "email_verified": true, "iat": now, "exp": now + 3600,
	})
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Account.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// passOn sends a request localaws can't answer to Google's own endpoint,
// unchanged, and relays the answer. Only Google's token hosts are reached.
func (a *TokenAPI) passOn(w http.ResponseWriter, r *http.Request, host, path string, body []byte) {
	target := "https://" + host + path
	if a.Upstream != "" {
		target = strings.TrimSuffix(a.Upstream, "/") + path
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		oauthError(w, http.StatusBadGateway, "temporarily_unavailable", err.Error())
		return
	}
	for _, h := range []string{"Content-Type", "Accept", "User-Agent", "X-Goog-Api-Client"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		logx.Warnf("google", "passing a token request on to %s: %v", target, err)
		oauthError(w, http.StatusBadGateway, "temporarily_unavailable", fmt.Sprintf("localaws could not reach %s: %v", target, err))
		return
	}
	defer res.Body.Close()
	logx.Printf("google", "passed a token request for another account on to %s → %d", target, res.StatusCode)
	if ct := res.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
