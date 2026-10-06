package increase

import (
	"net/url"
	"regexp"
	"slices"
	"time"
)

// overlay copies the request's fields onto an object where the object has a
// field of that name, as Increase echoes what it was sent.
func overlay(o obj, p map[string]any, skip ...string) {
	for k, v := range p {
		if _, ok := o[k]; ok && !slices.Contains(skip, k) {
			o[k] = deepCopy(v)
		}
	}
}

// created marks an object made through the API now with an API key.
func (a *API) created(o obj, kind string, key string, now time.Time) obj {
	o["id"] = a.newID(kind)
	o["created_at"] = stamp(now)
	if _, ok := o["idempotency_key"]; ok {
		if key != "" {
			o["idempotency_key"] = key
		} else {
			o["idempotency_key"] = nil
		}
	}
	if _, ok := o["created_by"]; ok {
		o["created_by"] = map[string]any{"category": "api_key", "api_key": map[string]any{"description": nil}}
	}
	return o
}

func checked(schema string, p map[string]any) *apiError {
	if errs := validate(schema, p); len(errs) > 0 {
		return invalidParameters(errs)
	}
	return nil
}

// openAccount is the account a transfer moves money on: it must exist and
// be open.
func (a *API) openAccount(field, id string) (obj, *apiError) {
	acct := a.s.get("account", id)
	if acct == nil {
		return nil, notFound("account", id)
	}
	if acct.str("status") != "open" {
		return nil, invalidOperation("The account " + id + " is closed.")
	}
	return acct, nil
}

// --- entities

var structures = []string{"corporation", "natural_person", "joint", "trust", "government_authority"}

// createEntity keeps what it is sent under its structure. Only structure is
// checked: the provisioning flows Increase accepts still send deprecated
// corporation fields the spec now marks required differently.
func (a *API) createEntity(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	structure, _ := p["structure"].(string)
	if !slices.Contains(structures, structure) {
		return nil, false, invalidParameter("structure", "must be one of corporation, natural_person, joint, trust, government_authority")
	}
	sent, _ := p[structure].(map[string]any)
	o := entityObject(a.created(example("entity"), "entity", key, now), structure, sent)
	overlay(o, p, append(structures, "structure")...)
	return a.s.put(o), true, nil
}

// entityObject sets an entity's structure and keeps what was sent under it.
func entityObject(o obj, structure string, sent map[string]any) obj {
	for _, s := range structures {
		if _, ok := o[s]; ok && s != structure {
			o[s] = nil
		}
	}
	base, _ := o[structure].(map[string]any)
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range sent {
		base[k] = deepCopy(v)
	}
	o[structure], o["structure"], o["status"] = base, structure, "active"
	return o
}

// --- accounts

func (a *API) createAccount(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_an_account_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.created(example("account"), "account", key, now)
	o["name"] = p["name"]
	o["entity_id"], o["informational_entity_id"] = nil, nil
	for _, field := range []string{"entity_id", "informational_entity_id"} {
		if id, ok := p[field].(string); ok {
			if a.s.get("entity", id) == nil {
				return nil, false, notFound("entity", id)
			}
			o[field] = id
		}
	}
	program, _ := p["program_id"].(string)
	if program == "" {
		program = a.defaultProgram()
	}
	if a.s.get("program", program) == nil {
		return nil, false, notFound("program", program)
	}
	o["program_id"] = program
	o["status"], o["closed_at"] = "open", nil
	return a.s.put(o), true, nil
}

func (a *API) defaultProgram() string {
	if programs := a.s.all("program"); len(programs) > 0 {
		return programs[len(programs)-1].str("id")
	}
	return ""
}

func (a *API) updateAccount(id string, p map[string]any) (any, bool, *apiError) {
	if err := checked("update_an_account_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.s.get("account", id)
	if o == nil {
		return nil, false, notFound("account", id)
	}
	if name, ok := p["name"].(string); ok {
		o["name"] = name
	}
	return o, true, nil
}

func (a *API) closeAccount(id string, now time.Time) (any, bool, *apiError) {
	o := a.s.get("account", id)
	if o == nil {
		return nil, false, notFound("account", id)
	}
	if current, _ := a.s.balance(id, nil); current != 0 {
		return nil, false, invalidOperation("An account can only be closed with a zero balance.")
	}
	o["status"], o["closed_at"] = "closed", stamp(now)
	return o, true, nil
}

func (a *API) balanceLookup(id string, q url.Values) (any, bool, *apiError) {
	if a.s.get("account", id) == nil {
		return nil, false, notFound("account", id)
	}
	var at *time.Time
	if s := (filters{q}).get("at_time"); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, false, invalidParameter("at_time", "must be an ISO 8601 date-time")
		}
		at = &t
	}
	current, available := a.s.balance(id, at)
	o := example("balance_lookup")
	o["account_id"], o["current_balance"], o["available_balance"], o["loan"] = id, current, available, nil
	return o, false, nil
}

// --- account numbers

// The fake's own bank's routing number: Increase's example.
var ownRoutingNumber = theSpec.Examples["account_number"]["routing_number"].(string)

func (a *API) createAccountNumber(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_an_account_number_parameters", p); err != nil {
		return nil, false, err
	}
	accountID, _ := p["account_id"].(string)
	if _, err := a.openAccount("account_id", accountID); err != nil {
		return nil, false, err
	}
	o := a.created(example("account_number"), "account_number", key, now)
	o["account_id"], o["name"], o["status"] = accountID, p["name"], "active"
	o["account_number"], o["routing_number"] = randomDigits(12), ownRoutingNumber
	o["inbound_ach"] = map[string]any{"debit_status": "allowed"}
	o["inbound_checks"] = map[string]any{"status": "check_transfers_only"}
	applyAccountNumberSettings(o, p)
	return a.s.put(o), true, nil
}

func applyAccountNumberSettings(o obj, p map[string]any) {
	if v, ok := p["inbound_ach"].(map[string]any); ok {
		if s, ok := v["debit_status"].(string); ok {
			o["inbound_ach"] = map[string]any{"debit_status": s}
		}
	}
	if v, ok := p["inbound_checks"].(map[string]any); ok {
		if s, ok := v["status"].(string); ok {
			o["inbound_checks"] = map[string]any{"status": s}
		}
	}
}

func (a *API) updateAccountNumber(id string, p map[string]any) (any, bool, *apiError) {
	if err := checked("update_an_account_number_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.s.get("account_number", id)
	if o == nil {
		return nil, false, notFound("account number", id)
	}
	if o.str("status") == "canceled" {
		return nil, false, invalidOperation("The account number " + id + " is canceled.")
	}
	for _, k := range []string{"name", "status"} {
		if v, ok := p[k].(string); ok {
			o[k] = v
		}
	}
	applyAccountNumberSettings(o, p)
	return o, true, nil
}

// --- external accounts

func (a *API) createExternalAccount(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_an_external_account_parameters", p); err != nil {
		return nil, false, err
	}
	o := a.created(example("external_account"), "external_account", key, now)
	o["account_holder"], o["funding"] = "unknown", "checking"
	overlay(o, p)
	o["status"] = "active"
	return a.s.put(o), true, nil
}

// --- routing numbers

var routingNumberRE = regexp.MustCompile(`^\d{9}$`)

// abaValid is the routing number checksum.
func abaValid(n string) bool {
	if !routingNumberRE.MatchString(n) {
		return false
	}
	d := func(i int) int { return int(n[i] - '0') }
	sum := 3*(d(0)+d(3)+d(6)) + 7*(d(1)+d(4)+d(7)) + d(2) + d(5) + d(8)
	return sum%10 == 0
}

// routingNumbers answers a lookup: a configured bank, Increase's sandbox
// test numbers, or any number with a valid checksum as a bank that supports
// every rail; an invalid number has no match.
func (a *API) routingNumbers(q url.Values) (any, bool, *apiError) {
	n := (filters{q}).get("routing_number")
	if !routingNumberRE.MatchString(n) {
		return nil, false, invalidParameter("routing_number", "must be 9 digits")
	}
	entry := map[string]any{
		"type": "routing_number", "routing_number": n, "name": "LOCALAWS TEST BANK",
		"ach_transfers": "supported", "real_time_payments_transfers": "supported", "wire_transfers": "supported",
		"fednow_transfers": "supported", "real_time_payments_request_for_payment": "supported",
	}
	switch bank, configured := a.seed.RoutingNumbers[n]; {
	case configured:
		entry["name"] = bank.Name
		for rail, supported := range map[string]*bool{"ach_transfers": bank.ACH, "real_time_payments_transfers": bank.RTP, "wire_transfers": bank.Wire} {
			if supported != nil && !*supported {
				entry[rail] = "not_supported"
			}
		}
	case n == "790000051":
		// Increase's sandbox test numbers.
		for _, rail := range []string{"ach_transfers", "real_time_payments_transfers", "wire_transfers", "fednow_transfers", "real_time_payments_request_for_payment"} {
			entry[rail] = "not_supported"
		}
	case n == "790000064":
		entry["real_time_payments_transfers"], entry["fednow_transfers"], entry["real_time_payments_request_for_payment"] = "not_supported", "not_supported", "not_supported"
	case n == ownRoutingNumber:
		entry["name"] = "INCREASE BANK (LOCALAWS)"
	case !abaValid(n):
		return map[string]any{"data": []any{}, "next_cursor": nil}, false, nil
	}
	return map[string]any{"data": []any{entry}, "next_cursor": nil}, false, nil
}

// --- cards

func (a *API) createCard(p map[string]any, key string, now time.Time) (any, bool, *apiError) {
	if err := checked("create_a_card_parameters", p); err != nil {
		return nil, false, err
	}
	accountID, _ := p["account_id"].(string)
	if _, err := a.openAccount("account_id", accountID); err != nil {
		return nil, false, err
	}
	o := a.created(example("card"), "card", key, now)
	o["account_id"], o["status"], o["last4"] = accountID, "active", randomDigits(4)
	o["expiration_month"], o["expiration_year"] = int(now.Month()), now.Year()+3
	o["description"], o["billing_address"], o["digital_wallet"], o["entity_id"] = nil, nil, nil, nil
	overlay(o, p, "account_id")
	return a.s.put(o), true, nil
}

func (a *API) updateCard(id string, p map[string]any) (any, bool, *apiError) {
	o := a.s.get("card", id)
	if o == nil {
		return nil, false, notFound("card", id)
	}
	if o.str("status") == "canceled" {
		return nil, false, invalidOperation("The card " + id + " is canceled.")
	}
	overlay(o, p, "account_id", "id")
	return o, true, nil
}

func (a *API) cardIframe(id string, now time.Time) (any, bool, *apiError) {
	if a.s.get("card", id) == nil {
		return nil, false, notFound("card", id)
	}
	o := example("card_iframe_url")
	o["expires_at"] = stamp(now.Add(time.Hour))
	o["iframe_url"] = "https://increase.com/card_details_iframe/index.html?token=localaws_" + randomFrom("abcdefghijklmnopqrstuvwxyz0123456789", 24)
	return o, false, nil
}
