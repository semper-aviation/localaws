// Package stripe is the slice of Stripe the code uses: PaymentIntents and the
// charges they make. It keeps them across restarts and, like Stripe, reports
// their changes as events (sent to the local stripe-webhook-callback
// function), each carrying the object as it was at that moment.
//
// A confirmation token or payment method whose id contains an outcome's name
// (see Outcomes) gets that outcome: "insufficient_funds", "lost_card",
// "stolen_card", "expired_card", "incorrect_cvc" and "processing_error" fail
// like those cards, "decline" is a generic decline, "3ds" needs
// authentication and "processing" leaves the payment processing, as a bank
// debit does, until an external action (see external.go) settles it. Stripe's own test payment methods (pm_card_visa_chargeDeclined
// and the like) do what Stripe documents for them. SetNext picks the next
// confirmation's outcome instead, for Stripe.js's real ctoken_… ids, which
// cannot carry a name.
//
// A POST with an Idempotency-Key runs once: for 24 hours a repeat gets the
// first answer again, as from Stripe.
package stripe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// Intent is a PaymentIntent as Stripe returns it.
type Intent map[string]any

// Charge is a charge as Stripe returns it.
type Charge map[string]any

// API serves /v1/payment_intents.
type API struct {
	mu      sync.Mutex
	intents map[string]Intent
	charges map[string]Charge
	// refunds and disputes are made by external actions (external.go).
	refunds  map[string]map[string]any
	disputes map[string]map[string]any
	order    []string
	next     string
	// queue holds events not yet given to OnEvent; sending is set while a
	// goroutine is giving them.
	queue   []Event
	sending bool
	// OnEvent is called (from a goroutine) for each event Stripe would send,
	// one at a time in the order they happened.
	OnEvent  func(Event)
	OnChange func()

	keysMu sync.Mutex
	keys   map[string]*answer
}

// New returns an empty Stripe.
func New() *API {
	return &API{intents: map[string]Intent{}, charges: map[string]Charge{}, refunds: map[string]map[string]any{}, disputes: map[string]map[string]any{}, keys: map[string]*answer{}}
}

// Outcomes are what a confirmation can be made to do, most specific first,
// so a token naming "insufficient_funds" is not taken for a generic decline.
var Outcomes = []string{"insufficient_funds", "lost_card", "stolen_card", "expired_card", "incorrect_cvc", "processing_error", "decline", "3ds", "processing", "succeed"}

// cardErrors are the outcomes that fail, with Stripe's error code, decline
// code and message for each.
var cardErrors = map[string]struct{ code, declineCode, message string }{
	"insufficient_funds": {"card_declined", "insufficient_funds", "Your card has insufficient funds."},
	"lost_card":          {"card_declined", "lost_card", "Your card was declined."},
	"stolen_card":        {"card_declined", "stolen_card", "Your card was declined."},
	"expired_card":       {"expired_card", "", "Your card has expired."},
	"incorrect_cvc":      {"incorrect_cvc", "", "Your card's security code is incorrect."},
	"processing_error":   {"processing_error", "", "An error occurred while processing your card. Try again in a little bit."},
	"decline":            {"card_declined", "generic_decline", "Your card was declined."},
}

// testPaymentMethods are Stripe's test payment methods whose outcome is one
// of Outcomes (https://docs.stripe.com/testing#declined-payments).
var testPaymentMethods = map[string]string{
	"pm_card_visa_chargeDeclined":                  "decline",
	"pm_card_visa_chargeDeclinedInsufficientFunds": "insufficient_funds",
	"pm_card_visa_chargeDeclinedLostCard":          "lost_card",
	"pm_card_visa_chargeDeclinedStolenCard":        "stolen_card",
	"pm_card_chargeDeclinedExpiredCard":            "expired_card",
	"pm_card_chargeDeclinedIncorrectCvc":           "incorrect_cvc",
	"pm_card_chargeDeclinedProcessingError":        "processing_error",
	"pm_card_threeDSecure2Required":                "3ds",
	"pm_card_authenticationRequired":               "3ds",
}

const missingPaymentMethod = "You cannot confirm this PaymentIntent because it's missing a payment method. You can either update the PaymentIntent with a payment method and then confirm it again, or confirm it again directly with a payment method or ConfirmationToken."

// Enumerations Stripe checks its parameters against.
var (
	captureMethods      = []string{"automatic", "automatic_async", "manual"}
	cancellationReasons = []string{"duplicate", "fraudulent", "requested_by_customer", "abandoned"}
)

// confirmOnly are create parameters Stripe accepts only with confirm=true.
var confirmOnly = []string{"error_on_requires_action", "mandate", "mandate_data", "off_session", "return_url"}

const (
	minUSDAmount = 50       // $0.50
	maxAmount    = 99999999 // eight digits
	maxKeyLength = 255      // idempotency keys
)

var (
	intentPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)$`)
	actionPath = regexp.MustCompile(`^/v1/payment_intents/([^/]+)/(capture|cancel|confirm)$`)
)

// reply is the answer to one API request.
type reply struct {
	status int
	body   any
}

// Event is one webhook Stripe would send: its object as it was then, what a
// *.updated event changed, and the API request that caused it.
type Event struct {
	Type               string
	Object             map[string]any
	PreviousAttributes map[string]any
	RequestID          string
	IdempotencyKey     string
}

// origin is the API request whose events are being made.
type origin struct{ requestID, idempotencyKey string }

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	from := origin{requestID: "req_" + outbox.NewID(14)}
	w.Header().Set("Request-Id", from.requestID)
	values, err := readForm(r)
	if err != nil {
		send(w, failure(http.StatusBadRequest, apiError("invalid_request_error", "", "", "Invalid request body")))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if r.Method != http.MethodPost {
		key = "" // Stripe ignores a key on GET and DELETE
	}
	if len(key) > maxKeyLength {
		send(w, failure(http.StatusBadRequest, apiError("idempotency_error", "", "", fmt.Sprintf("Idempotency keys can be at most %d characters long.", maxKeyLength))))
		return
	}
	if e := validate(r.Method, r.URL.Path, values); e != nil {
		send(w, failure(http.StatusBadRequest, e))
		return
	}
	from.idempotencyKey = key
	run := func() reply { return a.route(r.Method, r.URL.Path, nest(values), from) }
	if key != "" {
		a.idempotent(w, key, r.Method+" "+r.URL.Path+"\n"+values.Encode(), run)
		return
	}
	send(w, run())
}

func (a *API) route(method, path string, params map[string]any, from origin) reply {
	switch {
	case path == "/v1/payment_intents" && method == http.MethodPost:
		return a.create(params, from)
	case path == "/v1/payment_intents" && method == http.MethodGet:
		return reply{http.StatusOK, map[string]any{"object": "list", "data": a.List(), "has_more": false, "url": "/v1/payment_intents"}}
	case intentPath.MatchString(path):
		id := intentPath.FindStringSubmatch(path)[1]
		if method == http.MethodPost {
			return a.update(id, params)
		}
		intent, ok := a.Get(id)
		if !ok {
			return missing(id)
		}
		return reply{http.StatusOK, intent}
	case actionPath.MatchString(path) && method == http.MethodPost:
		m := actionPath.FindStringSubmatch(path)
		return a.action(m[1], m[2], params, from)
	}
	return failure(http.StatusNotFound, apiError("invalid_request_error", "", "", "Unrecognized request URL ("+method+": "+path+"). localaws emulates PaymentIntents only."))
}

// validate refuses what Stripe refuses before a request runs (so it saves
// nothing against an idempotency key): an empty string for a parameter that
// cannot be unset, a missing or out-of-range amount, a value outside an
// enumeration, a return_url that is not a URL, a confirm-only parameter
// without confirm=true, and confirming a new intent with nothing to pay with.
func validate(method, path string, values url.Values) map[string]any {
	if method != http.MethodPost {
		return nil
	}
	create, action := path == "/v1/payment_intents", ""
	if m := actionPath.FindStringSubmatch(path); m != nil {
		action = m[2]
	}
	switch action {
	case "capture":
		if v, set := values["amount_to_capture"]; set {
			n, err := strconv.ParseInt(v[0], 10, 64)
			if err != nil {
				return invalidInteger("amount_to_capture", v[0])
			}
			if n < 1 {
				return apiError("invalid_request_error", "parameter_invalid_integer", "amount_to_capture", "This value must be greater than or equal to 1.")
			}
		}
		return nil
	case "cancel":
		if v, set := values["cancellation_reason"]; set && !slices.Contains(cancellationReasons, v[0]) {
			return invalidEnum("cancellation_reason", cancellationReasons)
		}
		return nil
	}
	if !create && action == "" {
		if intentPath.MatchString(path) {
			return validateUpdate(values)
		}
		return nil
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "description" || key == "metadata" || strings.HasPrefix(key, "metadata[") {
			continue
		}
		if slices.Contains(values[key], "") {
			return apiError("invalid_request_error", "parameter_invalid_empty", key, fmt.Sprintf("You passed an empty string for '%[1]s'. We assume empty values are an attempt to unset a parameter; however '%[1]s' cannot be unset. You should remove '%[1]s' from your request or supply a non-empty value.", key))
		}
	}
	if create {
		if e := validAmount(values); e != nil {
			return e
		}
		if values.Get("currency") == "" {
			return apiError("invalid_request_error", "parameter_missing", "currency", "Missing required param: currency.")
		}
		if values.Get("confirm") != "true" {
			for _, name := range confirmOnly {
				if hasParam(values, name) {
					return apiError("invalid_request_error", "", name, fmt.Sprintf("You can only pass `%s` when `confirm` is `true`.", name))
				}
			}
		}
	}
	if v, set := values["capture_method"]; set && !slices.Contains(captureMethods, v[0]) {
		return invalidEnum("capture_method", captureMethods)
	}
	if _, set := values["return_url"]; set && !httpURL(values.Get("return_url")) {
		return apiError("invalid_request_error", "url_invalid", "return_url", "Not a valid URL")
	}
	if create && values.Get("confirm") == "true" && values.Get("payment_method") == "" && values.Get("confirmation_token") == "" {
		return apiError("invalid_request_error", "payment_intent_unexpected_state", "", missingPaymentMethod)
	}
	return nil
}

// updatable are the parameters POST /v1/payment_intents/{id} takes
// (https://docs.stripe.com/api/payment_intents/update); notEmpty are those
// of them an empty string cannot unset.
var (
	updatable = []string{"amount", "application_fee_amount", "capture_method", "currency", "customer", "description", "expand", "metadata",
		"payment_method", "payment_method_configuration", "payment_method_data", "payment_method_options", "payment_method_types",
		"receipt_email", "setup_future_usage", "shipping", "statement_descriptor", "statement_descriptor_suffix", "transfer_data", "transfer_group"}
	notEmpty          = []string{"amount", "capture_method", "currency", "payment_method", "payment_method_configuration", "payment_method_types"}
	setupFutureUsages = []string{"off_session", "on_session"}
	paymentAffecting  = []string{"amount", "application_fee_amount", "capture_method", "currency", "payment_method", "payment_method_configuration", "payment_method_data", "payment_method_types", "setup_future_usage", "transfer_data"}
	updatableStatuses = []string{"requires_payment_method", "requires_confirmation", "requires_action"}
)

// validateUpdate refuses an update Stripe would: a parameter it does not
// take, an empty value that cannot be unset, an amount that is not a whole
// number within Stripe's limits or a value outside an enumeration.
func validateUpdate(values url.Values) map[string]any {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		name, _, _ := strings.Cut(key, "[")
		if !slices.Contains(updatable, name) {
			return apiError("invalid_request_error", "parameter_unknown", key, "Received unknown parameter: "+key)
		}
		if slices.Contains(notEmpty, name) && slices.Contains(values[key], "") {
			return apiError("invalid_request_error", "parameter_invalid_empty", key, fmt.Sprintf("You passed an empty string for '%[1]s'. We assume empty values are an attempt to unset a parameter; however '%[1]s' cannot be unset. You should remove '%[1]s' from your request or supply a non-empty value.", key))
		}
	}
	if raw, set := values["amount"]; set {
		amount, err := strconv.ParseInt(raw[0], 10, 64)
		switch {
		case err != nil:
			return invalidInteger("amount", raw[0])
		case amount < 1:
			return apiError("invalid_request_error", "amount_too_small", "amount", "Amount must be at least 1.")
		case amount > maxAmount:
			return apiError("invalid_request_error", "amount_too_large", "amount", fmt.Sprintf("Amount must be no more than %d.", maxAmount))
		}
	}
	if raw, set := values["application_fee_amount"]; set && raw[0] != "" {
		if _, err := strconv.ParseInt(raw[0], 10, 64); err != nil {
			return invalidInteger("application_fee_amount", raw[0])
		}
	}
	if v, set := values["capture_method"]; set && !slices.Contains(captureMethods, v[0]) {
		return invalidEnum("capture_method", captureMethods)
	}
	if v, set := values["setup_future_usage"]; set && v[0] != "" && !slices.Contains(setupFutureUsages, v[0]) {
		return invalidEnum("setup_future_usage", setupFutureUsages)
	}
	return nil
}

// validAmount checks amount as Stripe documents it: a whole number of the
// currency's smallest unit, at least $0.50 for USD (other currencies' minimums
// depend on conversion, so they are not checked) and at most eight digits.
func validAmount(values url.Values) map[string]any {
	raw, set := values["amount"]
	if !set {
		return apiError("invalid_request_error", "parameter_missing", "amount", "Missing required param: amount.")
	}
	amount, err := strconv.ParseInt(raw[0], 10, 64)
	switch {
	case err != nil:
		return invalidInteger("amount", raw[0])
	case strings.EqualFold(values.Get("currency"), "usd") && amount < minUSDAmount:
		return apiError("invalid_request_error", "amount_too_small", "amount", "Amount must be at least $0.50 usd")
	case amount < 1:
		return apiError("invalid_request_error", "amount_too_small", "amount", "Amount must be at least 1.")
	case amount > maxAmount:
		return apiError("invalid_request_error", "amount_too_large", "amount", fmt.Sprintf("Amount must be no more than %d.", maxAmount))
	}
	return nil
}

// hasParam reports whether name was sent, alone or as a nested name[…].
func hasParam(values url.Values, name string) bool {
	for key := range values {
		if key == name || strings.HasPrefix(key, name+"[") {
			return true
		}
	}
	return false
}

func invalidInteger(param, value string) map[string]any {
	return apiError("invalid_request_error", "parameter_invalid_integer", param, "Invalid integer: "+value)
}

func invalidEnum(param string, allowed []string) map[string]any {
	last := len(allowed) - 1
	return apiError("invalid_request_error", "", param, fmt.Sprintf("Invalid %s: must be one of %s, or %s", param, strings.Join(allowed[:last], ", "), allowed[last]))
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (a *API) create(params map[string]any, from origin) reply {
	amount, _ := strconv.ParseInt(str(params["amount"]), 10, 64)
	currency := str(params["currency"])
	id := "pi_" + outbox.NewID(12)
	captureMethod := str(params["capture_method"])
	if captureMethod == "" {
		captureMethod = "automatic_async" // Stripe's default
	}
	intent := Intent{
		"id":                          id,
		"object":                      "payment_intent",
		"amount":                      amount,
		"amount_capturable":           0,
		"amount_received":             0,
		"application":                 nil,
		"application_fee_amount":      nil,
		"automatic_payment_methods":   nil,
		"canceled_at":                 nil,
		"cancellation_reason":         nil,
		"capture_method":              captureMethod,
		"client_secret":               id + "_secret_" + outbox.NewID(12),
		"confirmation_method":         "automatic",
		"created":                     time.Now().Unix(),
		"currency":                    currency,
		"customer":                    nullable(params["customer"]),
		"description":                 nullable(params["description"]),
		"latest_charge":               nil,
		"last_payment_error":          nil,
		"livemode":                    false,
		"metadata":                    withMetadata(nil, params["metadata"]),
		"next_action":                 nil,
		"on_behalf_of":                nil,
		"payment_method":              nullable(params["payment_method"]),
		"payment_method_types":        []string{"card"},
		"processing":                  nil,
		"receipt_email":               nullable(params["receipt_email"]),
		"return_url":                  nullable(params["return_url"]),
		"review":                      nil,
		"setup_future_usage":          nil,
		"shipping":                    nil,
		"statement_descriptor":        nil,
		"statement_descriptor_suffix": nullable(params["statement_descriptor_suffix"]),
		"status":                      "requires_payment_method",
		"transfer_data":               nil,
		"transfer_group":              nil,
	}
	if intent["payment_method"] != nil {
		intent["status"] = "requires_confirmation"
	}
	a.mu.Lock()
	events := []Event{{Type: "payment_intent.created", Object: clone(intent)}}
	var cardErr map[string]any
	if str(params["confirm"]) == "true" {
		var more []Event
		more, cardErr = a.confirmLocked(intent, params)
		events = append(events, more...)
	}
	a.intents[id] = intent
	a.order = append(a.order, id)
	a.queueLocked(events, from)
	intent = clone(intent)
	a.mu.Unlock()
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s %d %s → %s", id, captureMethod, amount, currency, intent["status"])
	if cardErr != nil {
		return declined(cardErr, intent)
	}
	return reply{http.StatusOK, intent}
}

// confirmLocked attempts the payment. It returns the events that causes and,
// when the card fails, Stripe's card error.
func (a *API) confirmLocked(intent Intent, params map[string]any) ([]Event, map[string]any) {
	token, given := str(params["confirmation_token"]), str(params["payment_method"])
	pm, source := str(intent["payment_method"]), str(intent["payment_method"])
	switch {
	case given != "": // a payment_method in the request wins over the token's
		pm, source = given, given
	case token != "":
		pm, source = "pm_"+outbox.NewID(12), token // Stripe makes a payment method from the token
	}
	for _, key := range []string{"return_url", "capture_method", "receipt_email"} {
		if v := str(params[key]); v != "" {
			intent[key] = v
		}
	}
	outcome := a.outcomeLocked(source)
	if outcome == "3ds" {
		intent["status"], intent["payment_method"] = "requires_action", pm
		intent["next_action"] = map[string]any{"type": "redirect_to_url", "redirect_to_url": map[string]any{"url": "https://hooks.stripe.com/localaws/3ds", "return_url": intent["return_url"]}}
		return []Event{{Type: "payment_intent.requires_action", Object: clone(intent)}}, nil
	}

	card := testCard()
	chargeID := "ch_" + outbox.NewID(12)
	charge := Charge{
		"id":                              chargeID,
		"object":                          "charge",
		"amount":                          intent["amount"],
		"amount_captured":                 0,
		"amount_refunded":                 0,
		"application":                     nil,
		"application_fee":                 nil,
		"application_fee_amount":          nil,
		"balance_transaction":             nil,
		"billing_details":                 map[string]any{"address": map[string]any{"city": nil, "country": nil, "line1": nil, "line2": nil, "postal_code": nil, "state": nil}, "email": nil, "name": nil, "phone": nil},
		"calculated_statement_descriptor": nil,
		"captured":                        false,
		"created":                         time.Now().Unix(),
		"currency":                        intent["currency"],
		"customer":                        intent["customer"],
		"description":                     intent["description"],
		"disputed":                        false,
		"failure_balance_transaction":     nil,
		"failure_code":                    nil,
		"failure_message":                 nil,
		"fraud_details":                   map[string]any{},
		"livemode":                        false,
		"metadata":                        intent["metadata"],
		"on_behalf_of":                    nil,
		"outcome":                         map[string]any{"network_status": "approved_by_network", "reason": nil, "risk_level": "normal", "seller_message": "Payment complete.", "type": "authorized"},
		"paid":                            true,
		"payment_intent":                  intent["id"],
		"payment_method":                  pm,
		"payment_method_details":          map[string]any{"type": "card", "card": card},
		"receipt_email":                   intent["receipt_email"],
		"receipt_number":                  nil,
		"refunded":                        false,
		"review":                          nil,
		"shipping":                        nil,
		"source_transfer":                 nil,
		"statement_descriptor":            nil,
		"statement_descriptor_suffix":     intent["statement_descriptor_suffix"],
		"status":                          "succeeded",
		"transfer_data":                   nil,
		"transfer_group":                  nil,
	}
	a.charges[chargeID] = charge
	intent["latest_charge"], intent["next_action"] = chargeID, nil

	if outcome == "processing" {
		// A bank debit: the charge is pending until the bank answers
		// (https://docs.stripe.com/payments/payment-intents/verifying-status).
		charge["status"], charge["paid"] = "pending", false
		charge["payment_method_details"] = map[string]any{"type": "us_bank_account", "us_bank_account": testBankAccount()}
		intent["status"], intent["payment_method"], intent["last_payment_error"] = "processing", pm, nil
		return []Event{{Type: "charge.pending", Object: clone(charge)}, {Type: "payment_intent.processing", Object: clone(intent)}}, nil
	}

	if failed, ok := cardErrors[outcome]; ok {
		reason, seller := failed.declineCode, "The bank did not return any further details with this decline."
		if reason == "" {
			reason = failed.code
		}
		if reason != "generic_decline" {
			seller = "The bank returned the decline code `" + reason + "`."
		}
		charge["status"], charge["paid"] = "failed", false
		charge["failure_code"], charge["failure_message"] = failed.code, failed.message
		charge["outcome"] = map[string]any{"network_status": "declined_by_network", "reason": reason, "risk_level": "normal", "seller_message": seller, "type": "issuer_declined"}
		cardErr := apiError("card_error", failed.code, "", failed.message)
		cardErr["charge"], cardErr["payment_method"] = chargeID, paymentMethod(pm, card)
		if failed.declineCode != "" {
			cardErr["decline_code"] = failed.declineCode
		}
		// Stripe detaches the failed card; it stays on last_payment_error.
		intent["status"], intent["payment_method"], intent["last_payment_error"] = "requires_payment_method", nil, cardErr
		return []Event{{Type: "charge.failed", Object: clone(charge)}, {Type: "payment_intent.payment_failed", Object: clone(intent)}}, cardErr
	}

	intent["payment_method"], intent["last_payment_error"] = pm, nil
	switch intent["capture_method"] {
	case "manual":
		intent["status"], intent["amount_capturable"] = "requires_capture", intent["amount"]
		return []Event{{Type: "charge.succeeded", Object: clone(charge)}, {Type: "payment_intent.amount_capturable_updated", Object: clone(intent)}}, nil
	case "automatic_async":
		// The capture finishes in the background: the charge has no balance
		// transaction until a later charge.updated
		// (https://docs.stripe.com/payments/payment-intents/asynchronous-capture).
		charge["captured"], charge["amount_captured"] = true, intent["amount"]
		intent["status"], intent["amount_received"] = "succeeded", intent["amount"]
		events := []Event{{Type: "charge.succeeded", Object: clone(charge)}, {Type: "payment_intent.succeeded", Object: clone(intent)}}
		charge["balance_transaction"] = "txn_" + outbox.NewID(12)
		return append(events, Event{Type: "charge.updated", Object: clone(charge), PreviousAttributes: map[string]any{"balance_transaction": nil}}), nil
	}
	charge["captured"], charge["amount_captured"], charge["balance_transaction"] = true, intent["amount"], "txn_"+outbox.NewID(12)
	intent["status"], intent["amount_received"] = "succeeded", intent["amount"]
	return []Event{{Type: "charge.succeeded", Object: clone(charge)}, {Type: "payment_intent.succeeded", Object: clone(intent)}}, nil
}

// outcomeLocked is what a confirmation does: the outcome SetNext chose, used
// up here, else the outcome of a Stripe test payment method, else the first
// one the token or payment method names.
func (a *API) outcomeLocked(source string) string {
	if next := a.next; next != "" {
		a.next = ""
		return next
	}
	if o, ok := testPaymentMethods[source]; ok {
		return o
	}
	for _, o := range Outcomes {
		if strings.Contains(source, o) {
			return o
		}
	}
	return "succeed"
}

// testCard is the card every local confirmation uses: a test Visa.
func testCard() map[string]any {
	return map[string]any{"brand": "visa", "country": "US", "exp_month": 12, "exp_year": time.Now().Year() + 3, "funding": "credit", "last4": "4242", "network": "visa"}
}

// testBankAccount is the account a processing confirmation debits: Stripe's
// test routing number and account.
func testBankAccount() map[string]any {
	return map[string]any{"account_holder_type": "individual", "account_type": "checking", "bank_name": "STRIPE TEST BANK", "fingerprint": "localawsbank0001", "last4": "6789", "routing_number": "110000000"}
}

// paymentMethod is the payment method a confirmation used, as a card error
// shows it.
func paymentMethod(id string, card map[string]any) map[string]any {
	return map[string]any{"id": id, "object": "payment_method", "type": "card", "livemode": false, "card": card}
}

// SetNext makes the next confirmation have outcome, whatever its token.
func (a *API) SetNext(outcome string) error {
	if !slices.Contains(Outcomes, outcome) {
		return fmt.Errorf("unknown outcome %q (have %s)", outcome, strings.Join(Outcomes, ", "))
	}
	a.mu.Lock()
	a.next = outcome
	a.mu.Unlock()
	logx.Printf("stripe", "the next confirmation will be %s", outcome)
	return nil
}

// Next is the outcome SetNext chose, or "" once a confirmation has used it.
func (a *API) Next() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.next
}

func (a *API) update(id string, params map[string]any) reply {
	rep, saved := a.updateLocking(id, params)
	if saved {
		a.changed()
	}
	return rep
}

// updateLocking applies an update under the lock; saved says whether the
// intent changed.
func (a *API) updateLocking(id string, params map[string]any) (reply, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	intent, ok := a.intents[id]
	if !ok {
		return missing(id), false
	}
	status := str(intent["status"])
	// What changes the payment can change only before it is attempted.
	for _, key := range paymentAffecting {
		if _, set := params[key]; set && !slices.Contains(updatableStatuses, status) {
			e := apiError("invalid_request_error", "payment_intent_unexpected_state", "", fmt.Sprintf("This PaymentIntent's %s could not be updated because it has a status of %s. You may only update the %s of a PaymentIntent with one of the following statuses: %s.", key, status, key, strings.Join(updatableStatuses, ", ")))
			e["payment_intent"] = clone(intent)
			return failure(http.StatusBadRequest, e), false
		}
	}
	currency := strings.ToLower(str(intent["currency"]))
	if v, set := params["currency"]; set {
		currency = strings.ToLower(str(v))
	}
	if v, set := params["amount"]; set && currency == "usd" {
		if amount, _ := strconv.ParseInt(str(v), 10, 64); amount < minUSDAmount {
			return failure(http.StatusBadRequest, apiError("invalid_request_error", "amount_too_small", "amount", "Amount must be at least $0.50 usd")), false
		}
	}
	changed := false
	for _, key := range paymentAffecting {
		_, set := params[key]
		changed = changed || set
	}
	if v, set := params["amount"]; set {
		intent["amount"], _ = strconv.ParseInt(str(v), 10, 64)
	}
	if v, set := params["application_fee_amount"]; set {
		intent["application_fee_amount"] = nil
		if n, err := strconv.ParseInt(str(v), 10, 64); err == nil {
			intent["application_fee_amount"] = n
		}
	}
	if _, set := params["currency"]; set {
		intent["currency"] = currency
	}
	for _, key := range []string{"capture_method", "payment_method_configuration"} {
		if v, set := params[key]; set {
			intent[key] = v
		}
	}
	if types, ok := params["payment_method_types"].([]any); ok {
		intent["payment_method_types"] = types
	}
	for _, key := range []string{"customer", "description", "receipt_email", "setup_future_usage", "statement_descriptor", "statement_descriptor_suffix", "transfer_group"} {
		if v, set := params[key]; set {
			intent[key] = nullable(v)
		}
	}
	for _, key := range []string{"shipping", "transfer_data"} {
		if v, set := params[key]; set {
			if m, ok := v.(map[string]any); ok {
				intent[key] = m
			} else {
				intent[key] = nil // "" unsets it
			}
		}
	}
	if md, set := params["metadata"]; set {
		intent["metadata"] = withMetadata(intent["metadata"], md)
	}
	if _, set := params["payment_method_data"]; set {
		intent["payment_method"] = "pm_" + outbox.NewID(12) // Stripe makes a payment method from it
	}
	if v, set := params["payment_method"]; set {
		intent["payment_method"] = v
	}
	// A changed payment has to be confirmed again.
	if changed && intent["payment_method"] != nil && (status == "requires_payment_method" || status == "requires_action") {
		intent["status"], intent["next_action"] = "requires_confirmation", nil
	}
	// Any update clears the last payment error
	// (https://docs.stripe.com/api/payment_intents/object#payment_intent_object-last_payment_error).
	intent["last_payment_error"] = nil
	return reply{http.StatusOK, clone(intent)}, true
}

func (a *API) action(id, action string, params map[string]any, from origin) reply {
	a.mu.Lock()
	intent, ok := a.intents[id]
	if !ok {
		a.mu.Unlock()
		return missing(id)
	}
	status := intent["status"]
	var (
		events  []Event
		refusal map[string]any
		cardErr map[string]any
	)
	unexpected := func(message string) map[string]any {
		return apiError("invalid_request_error", "payment_intent_unexpected_state", "", message)
	}
	switch action {
	case "capture":
		if status != "requires_capture" {
			refusal = unexpected(fmt.Sprintf("This PaymentIntent could not be captured because it has a status of %s. Only a PaymentIntent with one of the following statuses may be captured: requires_capture.", status))
			break
		}
		capturable := whole(intent["amount_capturable"])
		received := capturable
		if v := str(params["amount_to_capture"]); v != "" {
			received, _ = strconv.ParseInt(v, 10, 64)
		}
		if received > capturable {
			refusal = apiError("invalid_request_error", "amount_too_large", "amount_to_capture", fmt.Sprintf("The amount to capture (%d) must be less than or equal to the amount capturable (%d).", received, capturable))
			break
		}
		intent["status"], intent["amount_capturable"], intent["amount_received"] = "succeeded", 0, received
		if charge, ok := a.charges[str(intent["latest_charge"])]; ok {
			charge["captured"], charge["amount_captured"], charge["balance_transaction"] = true, received, "txn_"+outbox.NewID(12)
			events = append(events, Event{Type: "charge.captured", Object: clone(charge)})
		}
		events = append(events, Event{Type: "payment_intent.succeeded", Object: clone(intent)})
	case "cancel":
		if status == "succeeded" || status == "canceled" {
			refusal = unexpected(fmt.Sprintf("You cannot cancel this PaymentIntent because it has a status of %s.", status))
			break
		}
		// Canceling a hold refunds what was capturable
		// (https://docs.stripe.com/api/payment_intents/cancel).
		if charge, ok := a.charges[str(intent["latest_charge"])]; ok && status == "requires_capture" {
			charge["refunded"], charge["amount_refunded"] = true, intent["amount_capturable"]
			events = append(events, Event{Type: "charge.refunded", Object: clone(charge)})
		}
		intent["status"], intent["amount_capturable"] = "canceled", 0
		intent["cancellation_reason"] = nullable(params["cancellation_reason"])
		intent["canceled_at"] = time.Now().Unix()
		events = append(events, Event{Type: "payment_intent.canceled", Object: clone(intent)})
	case "confirm":
		if status != "requires_payment_method" && status != "requires_confirmation" && status != "requires_action" {
			refusal = unexpected(fmt.Sprintf("This PaymentIntent's status is %s, so it cannot be confirmed.", status))
			break
		}
		if str(params["confirmation_token"]) == "" && str(params["payment_method"]) == "" && str(intent["payment_method"]) == "" {
			refusal = unexpected(missingPaymentMethod)
			break
		}
		events, cardErr = a.confirmLocked(intent, params)
	}
	a.queueLocked(events, from)
	intent = clone(intent)
	a.mu.Unlock()
	if refusal != nil {
		refusal["payment_intent"] = intent
		return failure(http.StatusBadRequest, refusal)
	}
	a.changed()
	logx.Printf("stripe", "PaymentIntent %s %s → %s", id, action, intent["status"])
	if cardErr != nil {
		return declined(cardErr, intent)
	}
	return reply{http.StatusOK, intent}
}

// queueLocked passes events to OnEvent in a goroutine, after any still
// waiting, so a request's events never overtake an earlier request's. Each
// names the request that caused it, as Stripe's do.
func (a *API) queueLocked(events []Event, from origin) {
	if a.OnEvent == nil || len(events) == 0 {
		return
	}
	for i := range events {
		events[i].RequestID, events[i].IdempotencyKey = from.requestID, from.idempotencyKey
	}
	a.queue = append(a.queue, events...)
	if !a.sending {
		a.sending = true
		go a.deliver()
	}
}

func (a *API) deliver() {
	for {
		a.mu.Lock()
		batch := a.queue
		a.queue = nil
		if len(batch) == 0 {
			a.sending = false
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		for _, e := range batch {
			a.OnEvent(e)
		}
	}
}

// Drain waits, up to five seconds, until every queued event has been given
// to OnEvent, so the events an external action sends come after them.
func (a *API) Drain() {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		a.mu.Lock()
		idle := !a.sending && len(a.queue) == 0
		a.mu.Unlock()
		if idle {
			return
		}
	}
}

// answer is the first response to an idempotency key.
type answer struct {
	fingerprint string
	at          time.Time
	done        chan struct{} // closed once status and body are set
	status      int
	body        []byte
}

// keyLifetime is how long Stripe remembers an idempotency key.
const keyLifetime = 24 * time.Hour

// idempotent runs a keyed POST once and answers repeats with the same
// parameters from that run. A repeat that arrives while the first is still
// running gets a 409 that is not saved, so the SDKs' retry later gets the
// first answer (https://docs.stripe.com/api/idempotent_requests).
func (a *API) idempotent(w http.ResponseWriter, key, fingerprint string, run func() reply) {
	w.Header().Set("Idempotency-Key", key)
	a.keysMu.Lock()
	for k, ans := range a.keys {
		if time.Since(ans.at) > keyLifetime {
			delete(a.keys, k)
		}
	}
	first, seen := a.keys[key]
	if !seen {
		first = &answer{fingerprint: fingerprint, at: time.Now(), done: make(chan struct{})}
		a.keys[key] = first
	}
	a.keysMu.Unlock()
	if !seen {
		rep := run()
		first.status, first.body = rep.status, rep.encode()
		close(first.done)
		write(w, first.status, first.body)
		return
	}
	if first.fingerprint != fingerprint {
		send(w, failure(http.StatusBadRequest, apiError("idempotency_error", "", "", "Keys for idempotent requests can only be used with the same parameters they were first used with. Try using a key other than '"+key+"' if you meant to execute a different request.")))
		return
	}
	select {
	case <-first.done:
	default:
		send(w, failure(http.StatusConflict, apiError("invalid_request_error", "idempotency_key_in_use", "", "There is currently another in-progress request using this idempotency key. Try again later.")))
		return
	}
	w.Header().Set("Idempotent-Replayed", "true")
	write(w, first.status, first.body)
}

// Get returns one intent.
func (a *API) Get(id string) (Intent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	intent, ok := a.intents[id]
	return clone(intent), ok
}

// Latest returns the newest intent.
func (a *API) Latest() (Intent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.order) == 0 {
		return nil, false
	}
	return clone(a.intents[a.order[len(a.order)-1]]), true
}

// List returns intents newest first.
func (a *API) List() []Intent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Intent, 0, len(a.order))
	for i := len(a.order) - 1; i >= 0; i-- {
		out = append(out, clone(a.intents[a.order[i]]))
	}
	return out
}

func (a *API) changed() {
	if a.OnChange != nil {
		a.OnChange()
	}
}

// Snapshot persists intents in creation order, then their charges, refunds
// and disputes. Restore
// tells them apart by "object", so files saved before charges still load.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]map[string]any, 0, len(a.order)+len(a.charges))
	for _, id := range a.order {
		out = append(out, clone(a.intents[id]))
	}
	ids := make([]string, 0, len(a.charges))
	for id := range a.charges {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, clone(a.charges[id]))
	}
	for _, objects := range []map[string]map[string]any{a.refunds, a.disputes} {
		ids = ids[:0]
		for id := range objects {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			out = append(out, clone(objects[id]))
		}
	}
	return out
}

// Restore loads intents and charges saved by Snapshot.
func (a *API) Restore(raw []byte) error {
	var saved []map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, obj := range saved {
		id := str(obj["id"])
		switch {
		case id == "":
		case obj["object"] == "charge":
			a.charges[id] = obj
		case obj["object"] == "refund":
			a.refunds[id] = obj
		case obj["object"] == "dispute":
			a.disputes[id] = obj
		default:
			if _, exists := a.intents[id]; !exists {
				a.order = append(a.order, id)
			}
			a.intents[id] = obj
		}
	}
	return nil
}

// Reset forgets every intent, charge, refund, dispute, idempotency key and
// pending outcome.
func (a *API) Reset() {
	a.mu.Lock()
	a.intents, a.charges, a.order, a.next = map[string]Intent{}, map[string]Charge{}, nil, ""
	a.refunds, a.disputes = map[string]map[string]any{}, map[string]map[string]any{}
	a.mu.Unlock()
	a.keysMu.Lock()
	a.keys = map[string]*answer{}
	a.keysMu.Unlock()
	a.changed()
}

// readForm reads a request's form body and query string. A parameter sent
// more than once takes its last value, as Stripe's form parser does, so the
// value checked is the value used; only name[]= appends.
func readForm(r *http.Request) (url.Values, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	values, err := url.ParseQuery(string(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range r.URL.Query() {
		values[k] = v
	}
	for k, v := range values {
		if len(v) > 1 && !strings.HasSuffix(k, "[]") {
			values[k] = v[len(v)-1:]
		}
	}
	return values, nil
}

// nest decodes Stripe's form encoding, where metadata[k]=v and list[0]=v
// (or list[]=v) build nested values.
func nest(values url.Values) map[string]any {
	out := map[string]any{}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		for _, v := range values[key] {
			setPath(out, splitKey(key), v)
		}
	}
	for k, v := range out {
		out[k] = listify(k, v)
	}
	return out
}

func splitKey(key string) []string {
	i := strings.Index(key, "[")
	if i < 0 {
		return []string{key}
	}
	parts := []string{key[:i]}
	for _, seg := range strings.Split(key[i+1:], "[") {
		parts = append(parts, strings.TrimSuffix(seg, "]"))
	}
	return parts
}

// setPath stores value at path. An index (list[0]) is a key like any other
// until listify sees the whole map; list[]=v appends.
func setPath(node map[string]any, path []string, value string) {
	head := path[0]
	if len(path) == 1 {
		node[head] = value
		return
	}
	if path[1] == "" {
		if len(path) == 2 {
			list, _ := node[head].([]any)
			node[head] = append(list, value)
		}
		return
	}
	child, ok := node[head].(map[string]any)
	if !ok {
		child = map[string]any{}
		node[head] = child
	}
	setPath(child, path[1:], value)
}

// listify turns a map whose keys are all indexes into a list, in index
// order (items[2] before items[10]). metadata stays a map at any depth:
// its keys are always strings, "0" included.
func listify(key string, v any) any {
	m, ok := v.(map[string]any)
	if !ok || key == "metadata" {
		return v
	}
	indexes := make([]int, 0, len(m))
	for k, child := range m {
		m[k] = listify(k, child)
		if n, err := strconv.Atoi(k); err == nil && n >= 0 && strconv.Itoa(n) == k {
			indexes = append(indexes, n)
		}
	}
	if len(m) == 0 || len(indexes) != len(m) {
		return m
	}
	sort.Ints(indexes)
	list := make([]any, len(indexes))
	for i, n := range indexes {
		list[i] = m[strconv.Itoa(n)]
	}
	return list
}

// withMetadata applies a metadata parameter to base, as Stripe does: an
// empty value unsets its key, and metadata="" unsets them all. base is
// copied, not changed, because event snapshots share it.
func withMetadata(base, changes any) map[string]any {
	out := map[string]any{}
	set, ok := changes.(map[string]any)
	if !ok {
		return out
	}
	for k, v := range mapOrEmpty(base) {
		out[k] = v
	}
	for k, v := range set {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// clone copies an object's top level, so callers never share the stored map.
func clone[M ~map[string]any](m M) M {
	if m == nil {
		return nil
	}
	out := make(M, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// whole reads an amount, which is a float64 once restored from JSON.
func whole(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func nullable(v any) any {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return nil
}

func mapOrEmpty(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func missing(id string) reply {
	return failure(http.StatusNotFound, apiError("invalid_request_error", "resource_missing", "intent", "No such payment_intent: '"+id+"'"))
}

// apiError is the object inside Stripe's {"error": …} answers.
func apiError(errType, code, param, message string) map[string]any {
	e := map[string]any{"type": errType, "message": message}
	if code != "" {
		e["code"] = code
		e["doc_url"] = "https://stripe.com/docs/error-codes/" + strings.ReplaceAll(code, "_", "-")
	}
	if param != "" {
		e["param"] = param
	}
	return e
}

func failure(status int, e map[string]any) reply {
	return reply{status, map[string]any{"error": e}}
}

// declined is Stripe's 402 for a card error, with the intent it left.
func declined(cardErr map[string]any, intent Intent) reply {
	e := clone(cardErr)
	e["payment_intent"] = intent
	return failure(http.StatusPaymentRequired, e)
}

func (r reply) encode() []byte {
	raw, _ := json.Marshal(r.body)
	return raw
}

func send(w http.ResponseWriter, r reply) { write(w, r.status, r.encode()) }

func write(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
