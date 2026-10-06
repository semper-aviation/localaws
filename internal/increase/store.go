package increase

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// obj is an Increase object as the API returns it.
type obj map[string]any

func (o obj) str(k string) string { s, _ := o[k].(string); return s }

func (o obj) num(k string) int64 {
	switch v := o[k].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

func (o obj) child(k string) obj {
	m, _ := o[k].(map[string]any)
	return obj(m)
}

// store holds every object by id, in creation order, and the idempotency
// keys requests used. Callers hold API.mu.
type store struct {
	Objects map[string]obj  `json:"objects"`
	Order   []string        `json:"order"`
	Keys    map[string]idem `json:"idempotencyKeys"`
}

// idem is what an Idempotency-Key was first used for: the request's
// fingerprint and the object it answered.
type idem struct {
	Fingerprint string `json:"fingerprint"`
	ID          string `json:"id"`
}

func newStore() *store {
	return &store{Objects: map[string]obj{}, Keys: map[string]idem{}}
}

func (s *store) put(o obj) obj {
	id := o.str("id")
	if _, ok := s.Objects[id]; !ok {
		s.Order = append(s.Order, id)
	}
	s.Objects[id] = o
	return o
}

// get finds an object of a type by id.
func (s *store) get(typ, id string) obj {
	if o := s.Objects[id]; o != nil && o.str("type") == typ {
		return o
	}
	return nil
}

// all lists a type's objects, newest first.
func (s *store) all(typ string) []obj {
	var out []obj
	for i := len(s.Order) - 1; i >= 0; i-- {
		if o := s.Objects[s.Order[i]]; o.str("type") == typ {
			out = append(out, o)
		}
	}
	return out
}

// Ids are a type and 20 lowercase letters and digits, after "sandbox_" as
// Increase's sandbox ids are (sandbox_transaction_…, sandbox_account_…).
func (a *API) newID(kind string) string {
	return a.idPrefix + kind + "_" + randomFrom("abcdefghijklmnopqrstuvwxyz0123456789", 20)
}

func randomFrom(alphabet string, n int) string {
	var b strings.Builder
	for range n {
		i, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		b.WriteByte(alphabet[i.Int64()])
	}
	return b.String()
}

func randomDigits(n int) string { return randomFrom("0123456789", n) }

// Timestamps are ISO 8601 UTC to the second, as Increase writes them.
const timeLayout = "2006-01-02T15:04:05Z"

func stamp(t time.Time) string { return t.UTC().Format(timeLayout) }

// --- errors (https://increase.com/documentation/errors)

type apiError struct {
	status int
	body   map[string]any
}

func (e *apiError) Error() string { return fmt.Sprint(e.body["detail"]) }

func newError(status int, typ, title string, detail any) *apiError {
	return &apiError{status, map[string]any{"status": status, "type": typ, "title": title, "detail": detail}}
}

func notFound(what, id string) *apiError {
	e := newError(404, "object_not_found_error", "Could not find the object.", fmt.Sprintf("No %s exists with the identifier %s.", what, id))
	e.body["likely_environment"] = nil
	return e
}

// invalidOperation is a 409: the object can't do that in its state.
func invalidOperation(detail string) *apiError {
	return newError(409, "invalid_operation_error", "The action you specified can't be performed on the object in its current state.", detail)
}

func insufficientFunds() *apiError {
	return invalidOperation("There's an insufficient balance in the account.")
}

func invalidParameters(errs []fieldError) *apiError {
	lines := make([]string, len(errs))
	for i, e := range errs {
		lines[i] = "  " + e.Field + ": " + e.Message
	}
	e := newError(400, "invalid_parameters_error", "Your request contains invalid parameters.", "The following errors were present:\n"+strings.Join(lines, "\n"))
	e.body["errors"] = errs
	return e
}

func invalidParameter(field, message string) *apiError {
	return invalidParameters([]fieldError{{field, message}})
}

// --- balances (https://increase.com/documentation/balance)

// balance is an account's current balance (its transactions) and available
// balance (current, less what open pending transactions hold), as of at.
func (s *store) balance(accountID string, at *time.Time) (current, available int64) {
	for _, id := range s.Order {
		o := s.Objects[id]
		if o.str("account_id") != accountID {
			continue
		}
		if at != nil {
			if created, err := time.Parse(time.RFC3339, o.str("created_at")); err == nil && created.After(*at) {
				continue
			}
		}
		switch o.str("type") {
		case "transaction":
			current += o.num("amount")
		case "pending_transaction":
			if o.str("status") == "pending" {
				available += o.num("held_amount")
			}
		}
	}
	return current, current + available
}

// fingerprint identifies a request for its idempotency key.
func fingerprint(method, path string, body []byte) string {
	var v any
	canonical := body
	if json.Unmarshal(body, &v) == nil {
		canonical, _ = json.Marshal(v)
	}
	sum := sha256.Sum256(append([]byte(method+" "+path+"\n"), canonical...))
	return hex.EncodeToString(sum[:])
}
