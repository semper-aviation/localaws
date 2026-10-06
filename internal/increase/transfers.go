package increase

import (
	"fmt"
	"net/url"
	"time"
)

// --- transactions and pending transactions

// transaction posts money to an account: amount is signed (money in is
// positive), and source is the category's own object.
func (a *API) transaction(accountID string, amount int64, description, category string, fields map[string]any, route obj, now time.Time) obj {
	o := example("transaction")
	o["id"], o["account_id"], o["amount"], o["currency"] = a.newID("transaction"), accountID, amount, "USD"
	o["created_at"], o["description"] = stamp(now), description
	o["route_id"], o["route_type"] = nil, nil
	if route != nil {
		o["route_id"], o["route_type"] = route.str("id"), "account_number"
	}
	o["source"] = source("transaction", category, fields)
	return a.s.put(o)
}

// hold is a pending transaction holding money for a transfer.
func (a *API) hold(accountID string, amount int64, description, category string, fields map[string]any, now time.Time) obj {
	o := example("pending_transaction")
	o["id"], o["account_id"], o["amount"], o["held_amount"], o["currency"] = a.newID("pending_transaction"), accountID, amount, amount, "USD"
	o["created_at"], o["description"], o["status"], o["completed_at"] = stamp(now), description, "pending", nil
	o["route_id"], o["route_type"] = nil, nil
	o["source"] = source("pending_transaction", category, fields)
	return a.s.put(o)
}

func source(parent, category string, fields map[string]any) map[string]any {
	var sub map[string]any
	if _, ok := theSpec.Sources[parent][category]; ok {
		sub = sourceExample(parent, category)
	} else {
		sub = map[string]any{}
	}
	for k, v := range fields {
		sub[k] = v
	}
	return map[string]any{"category": category, category: sub}
}

// release completes a hold: the money it held is free again.
func (a *API) release(id string, now time.Time) {
	if o := a.s.get("pending_transaction", id); o != nil && o.str("status") == "pending" {
		o["status"], o["completed_at"] = "complete", stamp(now)
	}
}

// funded refuses a transfer the account's available balance can't cover,
// as Increase does when the transfer is made.
func (a *API) funded(accountID string, amount int64) *apiError {
	if _, available := a.s.balance(accountID, nil); available < amount {
		return insufficientFunds()
	}
	return nil
}

// --- account transfers: synchronous unless approval is required

func (a *API) createAccountTransfer(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_an_account_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	from, _ := p["account_id"].(string)
	to, _ := p["destination_account_id"].(string)
	if _, err := a.openAccount("account_id", from); err != nil {
		return nil, false, err
	}
	if _, err := a.openAccount("destination_account_id", to); err != nil {
		return nil, false, err
	}
	if from == to {
		return nil, false, invalidOperation("An account transfer must move money between two different accounts.")
	}
	amount := int64(p["amount"].(float64))
	if err := a.funded(from, amount); err != nil {
		return nil, false, err
	}
	o := a.created(example("account_transfer"), "account_transfer", key, now)
	o["account_id"], o["destination_account_id"], o["amount"], o["currency"] = from, to, amount, "USD"
	o["description"], o["approval"], o["cancellation"], o["pending_transaction_id"] = p["description"], nil, nil, nil
	o["transaction_id"], o["destination_transaction_id"] = nil, nil
	if p["require_approval"] == true {
		o["status"] = "pending_approval"
		h := a.hold(from, -amount, o.str("description"), "account_transfer_instruction", map[string]any{"amount": amount, "currency": "USD", "transfer_id": o["id"]}, now)
		o["pending_transaction_id"] = h["id"]
		return a.s.put(o), true, nil
	}
	a.completeAccountTransfer(o, now)
	return a.s.put(o), true, nil
}

func (a *API) completeAccountTransfer(o obj, now time.Time) {
	amount, from, to := o.num("amount"), o.str("account_id"), o.str("destination_account_id")
	fields := func(signed int64) map[string]any {
		return map[string]any{"amount": signed, "currency": "USD", "description": o["description"], "destination_account_id": to, "source_account_id": from, "transfer_id": o["id"]}
	}
	out := a.transaction(from, -amount, o.str("description"), "account_transfer_intention", fields(-amount), nil, now)
	in := a.transaction(to, amount, o.str("description"), "account_transfer_intention", fields(amount), nil, now)
	o["status"], o["transaction_id"], o["destination_transaction_id"] = "complete", out["id"], in["id"]
}

// --- approvals: a transfer made with require_approval waits, holding its
// money, until it is approved or canceled.

func (a *API) approve(typ, id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get(typ, id)
	if o == nil {
		return nil, false, notFound(typ, id)
	}
	if o.str("status") != "pending_approval" {
		return nil, false, invalidOperation(fmt.Sprintf("The transfer %s is %s, not pending_approval.", id, o.str("status")))
	}
	o["approval"] = map[string]any{"approved_at": stamp(now), "approved_by": nil}
	switch typ {
	case "account_transfer":
		a.release(o.str("pending_transaction_id"), now)
		a.completeAccountTransfer(o, now)
	case "ach_transfer", "real_time_payments_transfer":
		o["status"] = "pending_submission"
		a.schedule(typ, id)
	case "wire_transfer":
		a.release(o.str("pending_transaction_id"), now)
		a.postWire(o, now)
		a.schedule(typ, id)
	}
	return o, true, nil
}

func (a *API) cancel(typ, id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get(typ, id)
	if o == nil {
		return nil, false, notFound(typ, id)
	}
	if o.str("status") != "pending_approval" && !(typ == "ach_transfer" && o.str("status") == "pending_submission") {
		return nil, false, invalidOperation(fmt.Sprintf("The transfer %s is %s and can no longer be canceled.", id, o.str("status")))
	}
	a.release(o.str("pending_transaction_id"), now)
	o["status"], o["cancellation"] = "canceled", map[string]any{"canceled_at": stamp(now), "canceled_by": nil}
	return o, true, nil
}

// destination fills account_number and routing_number from an external
// account when the request names one.
func (a *API) destination(o obj, p map[string]any) *apiError {
	if id, ok := p["external_account_id"].(string); ok && id != "" {
		ext := a.s.get("external_account", id)
		if ext == nil {
			return notFound("external account", id)
		}
		o["external_account_id"], o["account_number"], o["routing_number"] = id, ext["account_number"], ext["routing_number"]
		return nil
	}
	if _, ok := o["external_account_id"]; ok {
		o["external_account_id"] = nil
	}
	if o.str("account_number") == "" || o.str("routing_number") == "" {
		return invalidParameter("account_number", "is required unless external_account_id is given")
	}
	return nil
}

// --- ACH: a credit holds its amount until it settles; a debit pulls money
// in when it settles. Neither moves on its own here: settle or return it
// with the simulations.

func (a *API) createACHTransfer(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_an_ach_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	accountID, _ := p["account_id"].(string)
	if _, err := a.openAccount("account_id", accountID); err != nil {
		return nil, false, err
	}
	amount := int64(p["amount"].(float64))
	if amount == 0 {
		return nil, false, invalidParameter("amount", "must not be 0")
	}
	o := a.created(example("ach_transfer"), "ach_transfer", key, now)
	for _, k := range []string{"acknowledgement", "approval", "cancellation", "return", "settlement", "submission", "inbound_funds_hold", "pending_transaction_id",
		"transaction_id", "addenda", "company_descriptive_date", "company_discretionary_data", "company_entry_description", "company_id", "company_name", "individual_id", "individual_name"} {
		o[k] = nil
	}
	o["notifications_of_change"], o["account_number"], o["routing_number"] = []any{}, nil, nil
	overlay(o, p, "account_id", "amount", "external_account_id")
	o["account_id"], o["amount"], o["currency"], o["network"] = accountID, amount, "USD", "ach"
	if err := a.destination(o, p); err != nil {
		return nil, false, err
	}
	if amount > 0 {
		if err := a.funded(accountID, amount); err != nil {
			return nil, false, err
		}
		h := a.hold(accountID, -amount, o.str("statement_descriptor"), "ach_transfer_instruction", map[string]any{"amount": amount, "transfer_id": o["id"]}, now)
		o["pending_transaction_id"] = h["id"]
	}
	o["status"] = "pending_submission"
	if p["require_approval"] == true {
		o["status"] = "pending_approval"
	}
	return a.s.put(o), true, nil
}

func (a *API) achSubmit(id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get("ach_transfer", id)
	if o == nil {
		return nil, false, notFound("ACH transfer", id)
	}
	if s := o.str("status"); s != "pending_approval" && s != "pending_submission" {
		return nil, false, invalidOperation("The ACH transfer must be pending_approval or pending_submission to submit it; it is " + s + ".")
	}
	a.submitACH(o, now)
	return o, true, nil
}

func (a *API) submitACH(o obj, now time.Time) {
	if o.str("status") == "pending_approval" {
		o["approval"] = map[string]any{"approved_at": stamp(now), "approved_by": nil}
	}
	o["status"] = "submitted"
	o["submission"] = map[string]any{
		"submitted_at": stamp(now), "trace_number": randomDigits(15), "effective_date": now.Format("2006-01-02"),
		"expected_funds_settlement_at": stamp(now.Add(4 * time.Hour)), "expected_settlement_schedule": "same_day",
		"administrative_returns_expected_by": stamp(now.Add(72 * time.Hour)),
	}
}

func (a *API) achSettle(id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get("ach_transfer", id)
	if o == nil {
		return nil, false, notFound("ACH transfer", id)
	}
	switch o.str("status") {
	case "pending_submission":
		a.submitACH(o, now)
	case "submitted":
	default:
		return nil, false, invalidOperation("The ACH transfer must be pending_submission or submitted to settle it; it is " + o.str("status") + ".")
	}
	if o["settlement"] != nil {
		return nil, false, invalidOperation("The ACH transfer " + id + " has already settled.")
	}
	amount := o.num("amount")
	a.release(o.str("pending_transaction_id"), now)
	t := a.transaction(o.str("account_id"), -amount, o.str("statement_descriptor"), "ach_transfer_intention", map[string]any{
		"account_number": o["account_number"], "routing_number": o["routing_number"], "amount": amount,
		"statement_descriptor": o["statement_descriptor"], "transfer_id": o["id"],
	}, nil, now)
	o["transaction_id"] = t["id"]
	o["settlement"] = map[string]any{"settled_at": stamp(now)}
	o["acknowledgement"] = map[string]any{"acknowledged_at": stamp(now)}
	return o, true, nil
}

func (a *API) achReturn(id string, p map[string]any, now time.Time) (any, bool, *apiError) {
	if err := checked("sandbox_return_an_ach_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.s.get("ach_transfer", id)
	if o == nil {
		return nil, false, notFound("ACH transfer", id)
	}
	if o.str("status") != "submitted" {
		return nil, false, invalidOperation("The ACH transfer must be submitted to return it; it is " + o.str("status") + ".")
	}
	if o["settlement"] == nil {
		if _, _, err := a.achSettle(id, now); err != nil {
			return nil, false, err
		}
	}
	reason, _ := p["reason"].(string)
	if reason == "" {
		reason = "no_account"
	}
	amount := o.num("amount")
	ret := map[string]any{
		"addenda_information": p["addenda_information"], "created_at": stamp(now), "raw_return_reason_code": "R03",
		"return_reason_code": reason, "trace_number": randomDigits(15), "transfer_id": o["id"],
	}
	t := a.transaction(o.str("account_id"), amount, "ACH return", "ach_transfer_return", ret, nil, now)
	ret["transaction_id"] = t["id"]
	o["status"], o["return"] = "returned", ret
	return o, true, nil
}

// --- wires: the money leaves when the wire is made, then Fedwire takes it.

func (a *API) createWireTransfer(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_a_wire_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	accountID, _ := p["account_id"].(string)
	if _, err := a.openAccount("account_id", accountID); err != nil {
		return nil, false, err
	}
	amount := int64(p["amount"].(float64))
	if err := a.funded(accountID, amount); err != nil {
		return nil, false, err
	}
	o := a.created(example("wire_transfer"), "wire_transfer", key, now)
	for _, k := range []string{"approval", "cancellation", "reversal", "submission", "pending_transaction_id", "transaction_id", "source_account_number_id", "account_number", "routing_number", "debtor"} {
		o[k] = nil
	}
	overlay(o, p, "account_id", "amount", "external_account_id")
	o["account_id"], o["amount"], o["currency"] = accountID, amount, "USD"
	if err := a.destination(o, p); err != nil {
		return nil, false, err
	}
	if p["require_approval"] == true {
		o["status"] = "pending_approval"
		h := a.hold(accountID, -amount, "Wire transfer", "wire_transfer_instruction", map[string]any{
			"account_number": o["account_number"], "amount": amount, "message_to_recipient": wireMessage(o), "routing_number": o["routing_number"], "transfer_id": o["id"],
		}, now)
		o["pending_transaction_id"] = h["id"]
		return a.s.put(o), true, nil
	}
	a.postWire(o, now)
	a.s.put(o)
	a.schedule("wire_transfer", o.str("id"))
	return o, true, nil
}

func wireMessage(o obj) any {
	if r := o.child("remittance"); r != nil {
		if u := obj(r).child("unstructured"); u != nil {
			return u["message"]
		}
	}
	return nil
}

func (a *API) postWire(o obj, now time.Time) {
	t := a.transaction(o.str("account_id"), -o.num("amount"), "Wire transfer", "wire_transfer_intention", map[string]any{
		"account_number": o["account_number"], "amount": o.num("amount"), "message_to_recipient": wireMessage(o), "routing_number": o["routing_number"], "transfer_id": o["id"],
	}, nil, now)
	o["transaction_id"], o["status"] = t["id"], "pending_creating"
}

func (a *API) wireSubmit(id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get("wire_transfer", id)
	if o == nil {
		return nil, false, notFound("wire transfer", id)
	}
	switch o.str("status") {
	case "pending_approval":
		o["approval"] = map[string]any{"approved_at": stamp(now), "approved_by": nil}
		a.release(o.str("pending_transaction_id"), now)
		a.postWire(o, now)
	case "pending_creating":
	default:
		return nil, false, invalidOperation("The wire transfer must be pending_approval or pending_creating to submit it; it is " + o.str("status") + ".")
	}
	o["status"] = "complete"
	o["submission"] = map[string]any{"input_message_accountability_data": now.Format("20060102") + "LOCALAWS" + randomDigits(6), "submitted_at": stamp(now)}
	return o, true, nil
}

// --- Real-Time Payments: held, then acknowledged in seconds.

func (a *API) createRTPTransfer(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_a_real_time_payments_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	numberID, _ := p["source_account_number_id"].(string)
	number := a.s.get("account_number", numberID)
	if number == nil {
		return nil, false, notFound("account number", numberID)
	}
	accountID := number.str("account_id")
	if _, err := a.openAccount("source_account_number_id", accountID); err != nil {
		return nil, false, err
	}
	amount := int64(p["amount"].(float64))
	o := a.created(example("real_time_payments_transfer"), "real_time_payments_transfer", key, now)
	for _, k := range []string{"acknowledgement", "approval", "cancellation", "rejection", "submission", "pending_transaction_id", "transaction_id",
		"account_number", "routing_number", "debtor_name", "inbound_real_time_payments_request_for_payment_id"} {
		o[k] = nil
	}
	overlay(o, p, "amount", "external_account_id")
	o["account_id"], o["amount"], o["currency"] = accountID, amount, "USD"
	if err := a.destination(o, p); err != nil {
		return nil, false, err
	}
	if o["debtor_name"] == nil {
		o["debtor_name"] = a.entityName(accountID)
	}
	rails, _, _ := a.routingNumbers(url.Values{"routing_number": {o.str("routing_number")}})
	if list := rails.(map[string]any)["data"].([]any); len(list) == 0 || list[0].(map[string]any)["real_time_payments_transfers"] != "supported" {
		return nil, false, invalidOperation("The destination routing number " + o.str("routing_number") + " does not support Real-Time Payments.")
	}
	if err := a.funded(accountID, amount); err != nil {
		return nil, false, err
	}
	h := a.hold(accountID, -amount, "Real-Time Payments transfer", "real_time_payments_transfer_instruction", map[string]any{"amount": amount, "transfer_id": o["id"]}, now)
	o["pending_transaction_id"], o["status"] = h["id"], "pending_submission"
	if p["require_approval"] == true {
		o["status"] = "pending_approval"
	}
	a.s.put(o)
	if o.str("status") == "pending_submission" {
		a.schedule("real_time_payments_transfer", o.str("id"))
	}
	return o, true, nil
}

func (a *API) entityName(accountID string) any {
	acct := a.s.get("account", accountID)
	if acct == nil {
		return nil
	}
	if e := a.s.get("entity", acct.str("entity_id")); e != nil {
		for _, s := range structures {
			if sub := e.child(s); sub != nil && sub["name"] != nil {
				return sub["name"]
			}
		}
	}
	return acct["name"]
}

func (a *API) rtpComplete(id string, p map[string]any, now time.Time) (any, bool, *apiError) {
	if err := checked("sandbox_complete_a_real_time_payments_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.s.get("real_time_payments_transfer", id)
	if o == nil {
		return nil, false, notFound("Real-Time Payments transfer", id)
	}
	if o.str("status") != "pending_submission" {
		return nil, false, invalidOperation("The Real-Time Payments transfer must be pending_submission to complete it; it is " + o.str("status") + ".")
	}
	a.release(o.str("pending_transaction_id"), now)
	o["submission"] = map[string]any{"submitted_at": stamp(now), "transaction_identification": now.Format("20060102") + randomDigits(15)}
	if rej, ok := p["rejection"].(map[string]any); ok {
		o["status"] = "rejected"
		o["rejection"] = map[string]any{"reject_reason_code": rej["reject_reason_code"], "reject_reason_additional_information": nil, "rejected_at": stamp(now)}
		return o, true, nil
	}
	t := a.transaction(o.str("account_id"), -o.num("amount"), "Real-Time Payments transfer", "real_time_payments_transfer_acknowledgement", map[string]any{
		"account_number": o["account_number"], "amount": o.num("amount"), "routing_number": o["routing_number"], "transfer_id": o["id"],
		"unstructured_remittance_information": o["unstructured_remittance_information"],
	}, nil, now)
	o["status"], o["transaction_id"], o["acknowledgement"] = "complete", t["id"], map[string]any{"acknowledged_at": stamp(now)}
	return o, true, nil
}

// schedule moves a wire or RTP transfer on after a.auto, as the networks
// do; a.auto of 0 leaves it to the simulations.
func (a *API) schedule(typ, id string) {
	if a.auto <= 0 {
		return
	}
	a.timers = append(a.timers, time.AfterFunc(a.auto, func() {
		a.mu.Lock()
		now := a.now().UTC()
		var err *apiError
		switch typ {
		case "wire_transfer":
			if o := a.s.get(typ, id); o != nil && o.str("status") == "pending_creating" {
				_, _, err = a.wireSubmit(id, now)
			}
		case "real_time_payments_transfer":
			if o := a.s.get(typ, id); o != nil && o.str("status") == "pending_submission" {
				_, _, err = a.rtpComplete(id, map[string]any{}, now)
			}
		}
		a.mu.Unlock()
		if err == nil {
			a.changed()
		}
	}))
}

// --- inbound transfers: money arriving at an account number

var inboundCategory = map[string]string{
	"inbound_wire_transfer":               "inbound_wire_transfer",
	"inbound_ach_transfer":                "inbound_ach_transfer",
	"inbound_real_time_payments_transfer": "inbound_real_time_payments_transfer_confirmation",
}

var inboundSchema = map[string]string{
	"inbound_wire_transfer":               "sandbox_create_an_inbound_wire_transfer_parameters",
	"inbound_ach_transfer":                "sandbox_create_an_inbound_ach_transfer_parameters",
	"inbound_real_time_payments_transfer": "sandbox_create_an_inbound_real_time_payments_transfer_parameters",
}

// simulateInbound makes an inbound transfer to an account number: accepted
// (or confirmed) with a transaction crediting the account, or declined
// without one when the account number or account can't take it.
func (a *API) simulateInbound(typ string, p map[string]any, now time.Time) (any, bool, *apiError) {
	if err := checked(inboundSchema[typ], p); err != nil {
		return nil, false, err
	}
	numberID, _ := p["account_number_id"].(string)
	number := a.s.get("account_number", numberID)
	if number == nil {
		return nil, false, notFound("account number", numberID)
	}
	acct := a.s.get("account", number.str("account_id"))
	amount := int64(p["amount"].(float64))
	if typ != "inbound_ach_transfer" && amount <= 0 {
		return nil, false, invalidParameter("amount", "must be greater than 0")
	}
	o := example(typ)
	o["id"], o["created_at"] = a.newID(typ), stamp(now)
	for _, k := range []string{"acceptance", "decline", "reversal", "confirmation", "transfer_return", "notification_of_change", "settlement"} {
		if _, ok := o[k]; ok {
			o[k] = nil
		}
	}
	overlay(o, p, "account_number_id", "amount")
	o["account_id"], o["account_number_id"], o["amount"] = acct["id"], numberID, amount
	if _, ok := o["currency"]; ok {
		o["currency"] = "USD"
	}
	if _, ok := o["direction"]; ok {
		o["direction"] = map[bool]string{true: "credit", false: "debit"}[amount > 0]
	}
	declined := ""
	switch {
	case number.str("status") != "active":
		declined = "account_number_disabled"
		if number.str("status") == "canceled" {
			declined = "account_number_canceled"
		}
	case acct.str("status") != "open":
		declined = "account_closed"
	case typ == "inbound_ach_transfer" && amount < 0 && number.child("inbound_ach").str("debit_status") == "blocked":
		declined = "ach_debit_blocked"
	}
	if declined != "" {
		o["status"] = "declined"
		o["decline"] = map[string]any{"declined_at": stamp(now), "reason": declined, "declined_transaction_id": a.newID("declined_transaction")}
		return a.s.put(o), true, nil
	}
	fields := map[string]any{"amount": amount, "transfer_id": o["id"]}
	sub := sourceExample("transaction", inboundCategory[typ])
	for k := range sub {
		if v, ok := o[k]; ok && k != "id" && k != "type" && k != "status" {
			fields[k] = v
		}
	}
	description, _ := o["description"].(string)
	if description == "" {
		description = map[string]string{"inbound_wire_transfer": "Inbound wire transfer", "inbound_ach_transfer": "Inbound ACH transfer", "inbound_real_time_payments_transfer": "Inbound Real-Time Payments transfer"}[typ]
	}
	t := a.transaction(acct.str("id"), amount, description, inboundCategory[typ], fields, number, now)
	switch typ {
	case "inbound_real_time_payments_transfer":
		o["status"], o["confirmation"] = "confirmed", map[string]any{"confirmed_at": stamp(now), "transaction_id": t["id"]}
	default:
		o["status"], o["acceptance"] = "accepted", map[string]any{"accepted_at": stamp(now), "transaction_id": t["id"]}
	}
	return a.s.put(o), true, nil
}

// reverseInboundWire sends an accepted inbound wire back: the money leaves
// the account again.
func (a *API) reverseInboundWire(id string, p map[string]any, now time.Time) (any, bool, *apiError) {
	if err := checked("reverse_an_inbound_wire_transfer_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.s.get("inbound_wire_transfer", id)
	if o == nil {
		return nil, false, notFound("inbound wire transfer", id)
	}
	if o.str("status") != "accepted" {
		return nil, false, invalidOperation("Only an accepted inbound wire transfer can be reversed; " + id + " is " + o.str("status") + ".")
	}
	a.transaction(o.str("account_id"), -o.num("amount"), "Inbound wire transfer reversal", "inbound_wire_transfer_reversal", map[string]any{"inbound_wire_transfer_id": id}, nil, now)
	o["status"], o["reversal"] = "reversed", map[string]any{"reason": p["reason"], "reversed_at": stamp(now)}
	return o, true, nil
}
