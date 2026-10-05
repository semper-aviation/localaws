package stripe

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// External actions are what happens to a payment outside the API: a refund
// or a dispute decision in the Stripe Dashboard, a cardholder's chargeback,
// a bank answering a debit, an authorization running out. Each changes the
// fake's state and returns the events Stripe sends for it, in order, for the
// caller to deliver (they are not queued for OnEvent).

// Reasons Stripe accepts or reports.
var (
	RefundReasons  = []string{"requested_by_customer", "duplicate", "fraudulent"}
	DisputeReasons = []string{"fraudulent", "product_not_received", "product_unacceptable", "duplicate", "subscription_canceled", "credit_not_processed", "unrecognized", "general"}
	// DebitFailures are the failure codes a bank debit fails with, and the
	// message Stripe gives each
	// (https://docs.stripe.com/payments/ach-direct-debit/accept-a-payment#failed-payments).
	DebitFailures = map[string]string{
		"insufficient_funds":   "The customer's account has insufficient funds to cover this payment.",
		"account_closed":       "The customer's bank account has been closed.",
		"no_account":           "The customer's bank account could not be located.",
		"debit_not_authorized": "The customer has notified their bank that this payment was unauthorized.",
	}
)

// disputeFee is what Stripe withdraws for handling a dispute, in cents.
const disputeFee = 1500

// ExternalResult is what an external action did: the object it made or
// changed, and the events Stripe sends for it.
type ExternalResult struct {
	Object map[string]any
	Events []Event
}

// Refund refunds amount (0: everything not yet refunded) of an intent's
// captured charge, as a refund from the Dashboard does. The refund succeeds
// at once, as card refunds do; its acquirer reference number arrives in a
// later charge.refund.updated (and refund.updated)
// (https://docs.stripe.com/refunds#tracing-refunds).
func (a *API) Refund(intentID string, amount int64, reason string) (ExternalResult, error) {
	if reason != "" && !slices.Contains(RefundReasons, reason) {
		return ExternalResult{}, invalidChoice("reason", reason, RefundReasons)
	}
	return a.external(func() (ExternalResult, error) {
		intent, charge, err := a.capturedLocked(intentID)
		if err != nil {
			return ExternalResult{}, err
		}
		if charge["disputed"] == true {
			return ExternalResult{}, fmt.Errorf("Charge %s has been charged back; cannot issue a refund.", charge["id"])
		}
		captured, refunded := whole(charge["amount_captured"]), whole(charge["amount_refunded"])
		left := captured - refunded
		if left <= 0 {
			return ExternalResult{}, fmt.Errorf("Charge %s has already been refunded.", charge["id"])
		}
		if amount == 0 {
			amount = left
		}
		if amount < 0 || amount > left {
			return ExternalResult{}, fmt.Errorf("Refund amount (%s) is greater than unrefunded amount on charge (%s)", dollars(amount), dollars(left))
		}
		now := time.Now().Unix()
		refund := map[string]any{
			"id":                          "re_" + outbox.NewID(12),
			"object":                      "refund",
			"amount":                      amount,
			"balance_transaction":         "txn_" + outbox.NewID(12),
			"charge":                      charge["id"],
			"created":                     now,
			"currency":                    charge["currency"],
			"destination_details":         cardRefundDestination(nil),
			"metadata":                    map[string]any{},
			"payment_intent":              intent["id"],
			"reason":                      nullable(reason),
			"receipt_number":              nil,
			"source_transfer_reversal":    nil,
			"status":                      "succeeded",
			"transfer_reversal":           nil,
			"presentment_details":         nil,
			"pending_reason":              nil,
			"instructions_email":          nil,
			"next_action":                 nil,
			"failure_balance_transaction": nil,
		}
		charge["amount_refunded"] = refunded + amount
		charge["refunded"] = refunded+amount == captured
		a.refunds[str(refund["id"])] = refund

		events := []Event{
			{Type: "charge.refunded", Object: clone(charge)},
			{Type: "refund.created", Object: clone(refund)},
		}
		reference := "ARN" + strings.ToUpper(outbox.NewID(10))
		before := refund["destination_details"]
		refund["destination_details"] = cardRefundDestination(&reference)
		previous := map[string]any{"destination_details": before}
		events = append(events,
			Event{Type: "charge.refund.updated", Object: clone(refund), PreviousAttributes: previous},
			Event{Type: "refund.updated", Object: clone(refund), PreviousAttributes: previous})
		// A Dashboard refund is a request like any other.
		stamp(events, "req_"+outbox.NewID(14))
		logx.Printf("stripe", "refunded %d of %s (%s)", amount, intentID, charge["id"])
		return ExternalResult{Object: clone(refund), Events: events}, nil
	})
}

// cardRefundDestination is a card refund's destination_details, before
// (nil) and after the acquirer reference number is known.
func cardRefundDestination(reference *string) map[string]any {
	card := map[string]any{"reference": nil, "reference_status": "pending", "reference_type": "acquirer_reference_number", "type": "refund"}
	if reference != nil {
		card["reference"], card["reference_status"] = *reference, "available"
	}
	return map[string]any{"type": "card", "card": card}
}

// Dispute opens a chargeback on an intent's captured charge, as the
// cardholder's bank does: charge.dispute.created, then
// charge.dispute.funds_withdrawn as Stripe takes the amount and its fee
// (https://docs.stripe.com/disputes/how-disputes-work).
func (a *API) Dispute(intentID, reason string) (ExternalResult, error) {
	if reason == "" {
		reason = "fraudulent"
	}
	if !slices.Contains(DisputeReasons, reason) {
		return ExternalResult{}, invalidChoice("reason", reason, DisputeReasons)
	}
	return a.external(func() (ExternalResult, error) {
		intent, charge, err := a.capturedLocked(intentID)
		if err != nil {
			return ExternalResult{}, err
		}
		if charge["disputed"] == true {
			return ExternalResult{}, fmt.Errorf("charge %s is already disputed", charge["id"])
		}
		amount, now := whole(charge["amount_captured"]), time.Now()
		dispute := map[string]any{
			"id":                     "dp_" + outbox.NewID(12),
			"object":                 "dispute",
			"amount":                 amount,
			"balance_transactions":   []any{disputeTransaction(-amount, disputeFee, charge["currency"], now)},
			"charge":                 charge["id"],
			"created":                now.Unix(),
			"currency":               charge["currency"],
			"evidence":               map[string]any{"customer_email_address": nil, "customer_name": nil, "product_description": nil, "receipt": nil, "refund_policy": nil, "service_date": nil, "shipping_tracking_number": nil, "uncategorized_text": nil},
			"evidence_details":       map[string]any{"due_by": now.Add(21 * 24 * time.Hour).Unix(), "has_evidence": false, "past_due": false, "submission_count": 0},
			"is_charge_refundable":   false,
			"livemode":               false,
			"metadata":               map[string]any{},
			"payment_intent":         intent["id"],
			"payment_method_details": map[string]any{"type": "card", "card": map[string]any{"brand": "visa", "case_type": "chargeback", "network_reason_code": disputeReasonCode(reason)}},
			"reason":                 reason,
			"status":                 "needs_response",
		}
		charge["disputed"] = true
		a.disputes[str(dispute["id"])] = dispute
		events := []Event{
			{Type: "charge.dispute.created", Object: clone(dispute)},
			{Type: "charge.dispute.funds_withdrawn", Object: clone(dispute)},
		}
		logx.Printf("stripe", "dispute %s opened on %s (%s)", dispute["id"], intentID, reason)
		return ExternalResult{Object: clone(dispute), Events: events}, nil
	})
}

// disputeReasonCode is the Visa reason code a dispute reason is filed under.
func disputeReasonCode(reason string) string {
	switch reason {
	case "fraudulent":
		return "10.4"
	case "product_not_received":
		return "13.1"
	case "duplicate":
		return "12.6.1"
	case "credit_not_processed":
		return "13.6"
	case "subscription_canceled":
		return "13.2"
	}
	return "13.3"
}

func disputeTransaction(amount, fee int64, currency any, at time.Time) map[string]any {
	return map[string]any{
		"id": "txn_" + outbox.NewID(12), "object": "balance_transaction", "amount": amount, "currency": currency,
		"created": at.Unix(), "available_on": at.Add(7 * 24 * time.Hour).Unix(), "fee": fee, "net": amount - fee,
		"reporting_category": "dispute", "status": "pending", "type": "adjustment",
		"description": map[bool]string{true: "Chargeback withdrawal", false: "Chargeback reversal"}[amount < 0],
	}
}

// CloseDispute decides an intent's open dispute. Won: the evidence is
// reviewed (charge.dispute.updated to under_review), the dispute closes and
// the amount comes back (charge.dispute.funds_reinstated). Lost: it closes
// and the money stays with the cardholder.
func (a *API) CloseDispute(intentID, outcome string) (ExternalResult, error) {
	if outcome != "won" && outcome != "lost" {
		return ExternalResult{}, invalidChoice("outcome", outcome, []string{"won", "lost"})
	}
	return a.external(func() (ExternalResult, error) {
		dispute, ok := a.disputeLocked(intentID)
		if !ok {
			return ExternalResult{}, fmt.Errorf("PaymentIntent %s has no dispute", intentID)
		}
		if status := str(dispute["status"]); status == "won" || status == "lost" {
			return ExternalResult{}, fmt.Errorf("dispute %s is already closed (%s)", dispute["id"], status)
		}
		var events []Event
		if outcome == "won" && dispute["status"] == "needs_response" {
			dispute["evidence_details"] = map[string]any{"due_by": mapOrEmpty(dispute["evidence_details"])["due_by"], "has_evidence": true, "past_due": false, "submission_count": 1}
			dispute["status"] = "under_review"
			events = append(events, Event{Type: "charge.dispute.updated", Object: clone(dispute), PreviousAttributes: map[string]any{"status": "needs_response"}})
		}
		dispute["status"] = outcome
		events = append(events, Event{Type: "charge.dispute.closed", Object: clone(dispute)})
		if outcome == "won" {
			amount := whole(dispute["amount"])
			dispute["balance_transactions"] = append(slices.Clone(listOf(dispute["balance_transactions"])), disputeTransaction(amount, 0, dispute["currency"], time.Now()))
			events = append(events, Event{Type: "charge.dispute.funds_reinstated", Object: clone(dispute)})
		}
		logx.Printf("stripe", "dispute %s %s", dispute["id"], outcome)
		return ExternalResult{Object: clone(dispute), Events: events}, nil
	})
}

// Settle answers a processing payment (a bank debit) as the bank does: it
// succeeds (captured, or held for a manual capture) or fails with one of
// DebitFailures, which leaves the intent needing another payment method.
func (a *API) Settle(intentID string, succeed bool, failureCode string) (ExternalResult, error) {
	message := ""
	if !succeed {
		if failureCode == "" {
			failureCode = "insufficient_funds"
		}
		var ok bool
		if message, ok = DebitFailures[failureCode]; !ok {
			return ExternalResult{}, invalidChoice("failure code", failureCode, sortedKeys(DebitFailures))
		}
	}
	return a.external(func() (ExternalResult, error) {
		intent, ok := a.intents[intentID]
		if !ok {
			return ExternalResult{}, fmt.Errorf("no PaymentIntent %s", intentID)
		}
		if intent["status"] != "processing" {
			return ExternalResult{}, fmt.Errorf("PaymentIntent %s is %s, not processing (confirm one with the processing outcome first)", intentID, intent["status"])
		}
		charge, ok := a.charges[str(intent["latest_charge"])]
		if !ok {
			return ExternalResult{}, fmt.Errorf("PaymentIntent %s has no charge", intentID)
		}
		var events []Event
		switch {
		case !succeed:
			charge["status"], charge["paid"] = "failed", false
			charge["failure_code"], charge["failure_message"] = failureCode, message
			charge["outcome"] = map[string]any{"network_status": "declined_by_network", "reason": failureCode, "risk_level": "not_assessed", "seller_message": "The bank returned the failure code `" + failureCode + "`.", "type": "issuer_declined"}
			lastError := apiError("invalid_request_error", failureCode, "", message)
			lastError["charge"], lastError["payment_method"] = charge["id"], map[string]any{"id": intent["payment_method"], "object": "payment_method", "type": "us_bank_account", "livemode": false, "us_bank_account": testBankAccount()}
			intent["status"], intent["payment_method"], intent["last_payment_error"] = "requires_payment_method", nil, lastError
			events = []Event{{Type: "charge.failed", Object: clone(charge)}, {Type: "payment_intent.payment_failed", Object: clone(intent)}}
		case intent["capture_method"] == "manual":
			charge["status"], charge["paid"] = "succeeded", true
			intent["status"], intent["amount_capturable"] = "requires_capture", intent["amount"]
			events = []Event{{Type: "charge.succeeded", Object: clone(charge)}, {Type: "payment_intent.amount_capturable_updated", Object: clone(intent)}}
		default:
			charge["status"], charge["paid"], charge["captured"] = "succeeded", true, true
			charge["amount_captured"], charge["balance_transaction"] = intent["amount"], "txn_"+outbox.NewID(12)
			intent["status"], intent["amount_received"] = "succeeded", intent["amount"]
			events = []Event{{Type: "charge.succeeded", Object: clone(charge)}, {Type: "payment_intent.succeeded", Object: clone(intent)}}
		}
		logx.Printf("stripe", "PaymentIntent %s settled → %s", intentID, intent["status"])
		return ExternalResult{Object: clone(intent), Events: events}, nil
	})
}

// ExpireHold lets an uncaptured authorization run out (seven days for most
// cards): Stripe releases the hold, reports charge.expired and cancels the
// intent with cancellation_reason automatic
// (https://docs.stripe.com/payments/place-a-hold-on-a-payment-method#auth-and-capture).
func (a *API) ExpireHold(intentID string) (ExternalResult, error) {
	return a.external(func() (ExternalResult, error) {
		intent, ok := a.intents[intentID]
		if !ok {
			return ExternalResult{}, fmt.Errorf("no PaymentIntent %s", intentID)
		}
		if intent["status"] != "requires_capture" {
			return ExternalResult{}, fmt.Errorf("PaymentIntent %s is %s; only a hold (requires_capture) can expire", intentID, intent["status"])
		}
		var events []Event
		if charge, ok := a.charges[str(intent["latest_charge"])]; ok {
			charge["refunded"], charge["amount_refunded"] = true, intent["amount_capturable"]
			events = append(events, Event{Type: "charge.expired", Object: clone(charge)})
		}
		intent["status"], intent["amount_capturable"] = "canceled", 0
		intent["cancellation_reason"], intent["canceled_at"] = "automatic", time.Now().Unix()
		events = append(events, Event{Type: "payment_intent.canceled", Object: clone(intent)})
		logx.Printf("stripe", "the hold on %s expired", intentID)
		return ExternalResult{Object: clone(intent), Events: events}, nil
	})
}

// DisputeOf returns the dispute on an intent's charge, if it has one.
func (a *API) DisputeOf(intentID string) (map[string]any, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d, ok := a.disputeLocked(intentID)
	return clone(d), ok
}

func (a *API) disputeLocked(intentID string) (map[string]any, bool) {
	intent, ok := a.intents[intentID]
	if !ok {
		return nil, false
	}
	for _, d := range a.disputes {
		if d["charge"] == intent["latest_charge"] {
			return d, true
		}
	}
	return nil, false
}

// Refundable is what is left to refund of an intent's captured charge.
func (a *API) Refundable(intentID string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, charge, err := a.capturedLocked(intentID)
	if err != nil {
		return 0
	}
	return whole(charge["amount_captured"]) - whole(charge["amount_refunded"])
}

// capturedLocked finds an intent and its captured charge.
func (a *API) capturedLocked(intentID string) (Intent, Charge, error) {
	intent, ok := a.intents[intentID]
	if !ok {
		return nil, nil, fmt.Errorf("no PaymentIntent %s", intentID)
	}
	charge, ok := a.charges[str(intent["latest_charge"])]
	if !ok || charge["captured"] != true {
		return nil, nil, fmt.Errorf("PaymentIntent %s (%s) has no captured charge", intentID, intent["status"])
	}
	return intent, charge, nil
}

// external runs an action under the lock and reports the change after it.
func (a *API) external(run func() (ExternalResult, error)) (ExternalResult, error) {
	a.mu.Lock()
	res, err := run()
	a.mu.Unlock()
	if err == nil {
		a.changed()
	}
	return res, err
}

// stamp names the request that caused events.
func stamp(events []Event, requestID string) {
	for i := range events {
		events[i].RequestID = requestID
	}
}

func invalidChoice(name, value string, allowed []string) error {
	return fmt.Errorf("%s %q is not one of %s", name, value, strings.Join(allowed, ", "))
}

func dollars(cents int64) string { return fmt.Sprintf("$%d.%02d", cents/100, cents%100) }

func listOf(v any) []any {
	l, _ := v.([]any)
	return l
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
