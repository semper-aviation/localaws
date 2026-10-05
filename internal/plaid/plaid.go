// Package plaid is the slice of Plaid a Transfer webhook receiver calls: the
// key that verifies a webhook's Plaid-Verification JWT
// (POST /webhook_verification_key/get) and the transfer events the webhook
// announced (POST /transfer/event/sync). The simulator queues events here and
// signs webhooks with the key served here
// (https://plaid.com/docs/api/webhooks/webhook-verification/).
package plaid

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/outbox"
)

// EventTypes are the transfer event types the simulator offers
// (https://plaid.com/docs/api/products/transfer/reading-transfers/#transfereventsync).
var EventTypes = []string{"pending", "posted", "settled", "funds_available", "failed", "returned", "cancelled"}

// ReturnCodes are the ACH return codes a failed or returned transfer
// reports, with their descriptions.
var ReturnCodes = map[string]string{
	"R01": "Insufficient funds",
	"R02": "Account closed",
	"R03": "No account or unable to locate account",
	"R04": "Invalid account number structure",
	"R10": "Customer advises not authorized",
	"R16": "Account frozen",
	"R29": "Corporate customer advises not authorized",
}

// TransferEvent is one event /transfer/event/sync returns.
type TransferEvent struct {
	EventID              int64   `json:"event_id"`
	Timestamp            string  `json:"timestamp"`
	EventType            string  `json:"event_type"`
	AccountID            string  `json:"account_id"`
	FundingAccountID     *string `json:"funding_account_id"`
	LedgerID             *string `json:"ledger_id"`
	TransferID           string  `json:"transfer_id"`
	OriginationAccountID *string `json:"origination_account_id"`
	TransferType         string  `json:"transfer_type"`
	TransferAmount       string  `json:"transfer_amount"`
	FailureReason        *Reason `json:"failure_reason"`
	SweepID              *string `json:"sweep_id"`
	SweepAmount          *string `json:"sweep_amount"`
	RefundID             *string `json:"refund_id"`
	OriginatorClientID   *string `json:"originator_client_id"`
	IntentID             *string `json:"intent_id"`
	WalletID             *string `json:"wallet_id"`
}

// Reason is why a transfer failed or was returned.
type Reason struct {
	FailureCode   string `json:"failure_code"`
	ACHReturnCode string `json:"ach_return_code"`
	Description   string `json:"description"`
}

// EventInput is what the simulator queues; empty fields take the transfer's
// earlier values, or defaults.
type EventInput struct {
	TransferID   string `json:"transferId"`
	EventType    string `json:"eventType"`
	Amount       string `json:"amount"`
	AccountID    string `json:"accountId"`
	TransferType string `json:"transferType"`
	ReturnCode   string `json:"returnCode"`
}

// API keeps the signing key and the queued events.
type API struct {
	key      *ecdsa.PrivateKey
	kid      string
	created  int64
	mu       sync.Mutex
	events   []TransferEvent
	OnChange func()
}

// New loads (or creates) the signing key under dataDir.
func New(dataDir string) (*API, error) {
	path := filepath.Join(dataDir, "webhooks", "plaid-ecdsa.pem")
	key, err := loadKey(path)
	if err != nil {
		return nil, err
	}
	info, _ := os.Stat(path)
	created := time.Now().Unix()
	if info != nil {
		created = info.ModTime().Unix()
	}
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	sum := sha256.Sum256(der)
	h := hex.EncodeToString(sum[:16])
	// Plaid's key ids are UUIDs.
	kid := h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	return &API{key: key, kid: kid, created: created}, nil
}

func loadKey(path string) (*ecdsa.PrivateKey, error) {
	if raw, err := os.ReadFile(path); err == nil {
		block, _ := pem.Decode(raw)
		if block == nil {
			return nil, fmt.Errorf("%s is not PEM", path)
		}
		return x509.ParseECPrivateKey(block.Bytes)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return key, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

// KeyID is the kid webhooks are signed under.
func (a *API) KeyID() string { return a.kid }

// Sign is the Plaid-Verification header for body: an ES256 JWT whose
// protected header names the key and whose claims are the time it was made
// and the body's SHA-256.
func (a *API) Sign(body []byte, at time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": a.kid, "typ": "JWT"})
	sum := sha256.Sum256(body)
	claims, _ := json.Marshal(map[string]any{"iat": at.Unix(), "request_body_sha256": hex.EncodeToString(sum[:])})
	signing := b64(header) + "." + b64(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, a.key, digest[:])
	if err != nil {
		return "", err
	}
	// JWS takes r and s as two fixed-width big-endian halves, not ASN.1.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + b64(sig), nil
}

// JWK is the public key as /webhook_verification_key/get returns it.
func (a *API) JWK() map[string]any {
	return map[string]any{
		"alg": "ES256", "crv": "P-256", "kid": a.kid, "kty": "EC", "use": "sig",
		"x": b64(fixed(a.key.PublicKey.X)), "y": b64(fixed(a.key.PublicKey.Y)),
		"created_at": a.created, "expired_at": nil,
	}
}

func fixed(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Queue adds a transfer event, numbered after the last, and returns it.
func (a *API) Queue(in EventInput) (TransferEvent, error) {
	if in.TransferID == "" {
		return TransferEvent{}, fmt.Errorf("transfer_id is required")
	}
	if in.EventType == "" {
		in.EventType = "posted"
	}
	if !slices.Contains(EventTypes, in.EventType) {
		return TransferEvent{}, fmt.Errorf("event_type %q is not one of %s", in.EventType, strings.Join(EventTypes, ", "))
	}
	a.mu.Lock()
	var last *TransferEvent
	for i := len(a.events) - 1; i >= 0; i-- {
		if a.events[i].TransferID == in.TransferID {
			last = &a.events[i]
			break
		}
	}
	e := TransferEvent{
		Timestamp:    time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		EventType:    in.EventType,
		TransferID:   in.TransferID,
		AccountID:    in.AccountID,
		TransferType: in.TransferType,
	}
	if last != nil {
		e.AccountID = orDefault(e.AccountID, last.AccountID)
		e.TransferType = orDefault(e.TransferType, last.TransferType)
		in.Amount = orDefault(in.Amount, last.TransferAmount)
	}
	e.AccountID = orDefault(e.AccountID, "acc_"+outbox.NewID(12))
	e.TransferType = orDefault(e.TransferType, "debit")
	a.mu.Unlock()
	if e.TransferType != "debit" && e.TransferType != "credit" {
		return TransferEvent{}, fmt.Errorf("transfer_type is debit or credit, not %q", e.TransferType)
	}
	amount, err := decimalAmount(orDefault(in.Amount, "100.00"))
	if err != nil {
		return TransferEvent{}, err
	}
	e.TransferAmount = amount
	if e.EventType == "failed" || e.EventType == "returned" {
		code := orDefault(in.ReturnCode, "R01")
		desc, ok := ReturnCodes[code]
		if !ok {
			return TransferEvent{}, fmt.Errorf("return code %q is not one of %s", code, strings.Join(sortedCodes(), ", "))
		}
		e.FailureReason = &Reason{FailureCode: code, ACHReturnCode: code, Description: desc}
	}
	a.mu.Lock()
	e.EventID = int64(len(a.events)) + 1
	a.events = append(a.events, e)
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
	return e, nil
}

// decimalAmount is Plaid's transfer amount: a decimal string with two
// places.
func decimalAmount(s string) (string, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f <= 0 {
		return "", fmt.Errorf("amount %q is not a positive decimal (12.34)", s)
	}
	return strconv.FormatFloat(f, 'f', 2, 64), nil
}

// Events lists the queued events, newest first.
func (a *API) Events() []TransferEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := slices.Clone(a.events)
	slices.Reverse(out)
	return out
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/_plaid")
	if r.Method != http.MethodPost {
		writeError(w, http.StatusNotFound, "INVALID_REQUEST", "NOT_FOUND", "not found")
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "INVALID_BODY", "body could not be parsed as JSON")
		return
	}
	// Credentials go in the body or in PLAID-CLIENT-ID / PLAID-SECRET.
	var missing []string
	if str(body["client_id"]) == "" && r.Header.Get("Plaid-Client-Id") == "" {
		missing = append(missing, "client_id")
	}
	if str(body["secret"]) == "" && r.Header.Get("Plaid-Secret") == "" {
		missing = append(missing, "secret")
	}
	switch path {
	case "/webhook_verification_key/get":
		if str(body["key_id"]) == "" {
			missing = append(missing, "key_id")
		}
		if len(missing) > 0 {
			writeMissing(w, missing)
			return
		}
		if body["key_id"] != a.kid {
			writeError(w, http.StatusBadRequest, "INVALID_INPUT", "INVALID_WEBHOOK_VERIFICATION_KEY_ID", "invalid key_id provided")
			return
		}
		writeJSON(w, map[string]any{"key": a.JWK(), "request_id": requestID()})
	case "/transfer/event/sync":
		if _, set := body["after_id"]; !set {
			missing = append(missing, "after_id")
		}
		if len(missing) > 0 {
			writeMissing(w, missing)
			return
		}
		after, ok := body["after_id"].(float64)
		count := 25.0
		if c, set := body["count"]; set {
			count, _ = c.(float64)
		}
		if !ok || after < 0 || count < 1 || count > 500 {
			writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "INVALID_FIELD", "after_id must be a non-negative integer and count from 1 to 500")
			return
		}
		a.mu.Lock()
		out := []TransferEvent{}
		hasMore := false
		for _, e := range a.events {
			if e.EventID <= int64(after) {
				continue
			}
			if len(out) == int(count) {
				hasMore = true
				break
			}
			out = append(out, e)
		}
		a.mu.Unlock()
		writeJSON(w, map[string]any{"transfer_events": out, "has_more": hasMore, "request_id": requestID()})
	default:
		writeError(w, http.StatusNotFound, "INVALID_REQUEST", "NOT_FOUND", "localaws serves only /webhook_verification_key/get and /transfer/event/sync")
	}
}

func writeMissing(w http.ResponseWriter, missing []string) {
	writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "MISSING_FIELDS", "the following required fields are missing: "+strings.Join(missing, ", "))
}

// writeError is Plaid's error object.
func writeError(w http.ResponseWriter, status int, errType, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error_type": errType, "error_code": code, "error_message": message, "display_message": nil, "request_id": requestID(),
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func requestID() string { return outbox.NewID(8)[:15] }

// Snapshot persists the queued events (the key is its own file).
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.events)
}

// Restore loads what Snapshot saved.
func (a *API) Restore(raw []byte) error {
	var events []TransferEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		return err
	}
	a.mu.Lock()
	a.events = events
	a.mu.Unlock()
	return nil
}

// Reset forgets the queued events.
func (a *API) Reset() {
	a.mu.Lock()
	a.events = nil
	a.mu.Unlock()
	if a.OnChange != nil {
		a.OnChange()
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func sortedCodes() []string {
	codes := make([]string, 0, len(ReturnCodes))
	for c := range ReturnCodes {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	return codes
}
