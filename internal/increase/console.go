package increase

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Seed is what the Increase group holds before the code runs: programs,
// entities, accounts (with a starting balance and account numbers),
// external accounts, and the banks routing numbers resolve to. An empty id
// is made up; a seed never replaces what already exists.
type Seed struct {
	// IDPrefix starts every id the fake makes; Increase's sandbox ids start
	// "sandbox_" (the default).
	IDPrefix *string `json:"idPrefix"`
	// AutoCompleteSeconds is how long a wire or Real-Time Payments transfer
	// takes to complete on its own (default 2; 0 waits for the simulation).
	AutoCompleteSeconds *float64              `json:"autoCompleteSeconds"`
	Programs            []SeedProgram         `json:"programs"`
	Entities            []SeedEntity          `json:"entities"`
	Accounts            []SeedAccount         `json:"accounts"`
	ExternalAccounts    []SeedExternalAccount `json:"externalAccounts"`
	RoutingNumbers      map[string]SeedBank   `json:"routingNumbers"`
}

// SeedProgram is a program accounts are opened in.
type SeedProgram struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SeedEntity is an account holder.
type SeedEntity struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Structure string `json:"structure"`
}

// SeedAccount is an account, its starting balance in cents and its account
// numbers.
type SeedAccount struct {
	ID             string              `json:"id"`
	Name           string              `json:"name"`
	EntityID       string              `json:"entityId"`
	ProgramID      string              `json:"programId"`
	Balance        int64               `json:"balance"`
	AccountNumbers []SeedAccountNumber `json:"accountNumbers"`
}

// SeedAccountNumber is an account number on a seeded account.
type SeedAccountNumber struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	AccountNumber string `json:"accountNumber"`
}

// SeedExternalAccount is a bank account outside Increase.
type SeedExternalAccount struct {
	ID            string `json:"id"`
	Description   string `json:"description"`
	AccountNumber string `json:"accountNumber"`
	RoutingNumber string `json:"routingNumber"`
}

// SeedBank names a routing number's bank and the rails it takes (all, when
// left out).
type SeedBank struct {
	Name string `json:"name"`
	ACH  *bool  `json:"ach"`
	RTP  *bool  `json:"rtp"`
	Wire *bool  `json:"wire"`
}

// New returns an Increase holding seed.
func New(seed Seed) *API {
	a := &API{s: newStore(), seed: seed, idPrefix: "sandbox_", auto: 2 * time.Second, now: time.Now}
	if seed.IDPrefix != nil {
		a.idPrefix = *seed.IDPrefix
	}
	if seed.AutoCompleteSeconds != nil {
		a.auto = time.Duration(*seed.AutoCompleteSeconds * float64(time.Second))
	}
	a.applySeed(seed)
	return a
}

// applySeed adds what seed names and the store lacks. Callers hold a.mu or
// own a.
func (a *API) applySeed(seed Seed) {
	now := a.now().UTC()
	for _, p := range seed.Programs {
		a.ensure("program", p.ID, func(id string) obj {
			o := example("program")
			o["id"], o["created_at"], o["updated_at"] = id, stamp(now), stamp(now)
			if p.Name != "" {
				o["name"] = p.Name
			}
			return o
		})
	}
	if a.defaultProgram() == "" {
		a.ensure("program", "", func(id string) obj {
			o := example("program")
			o["id"], o["created_at"], o["updated_at"] = id, stamp(now), stamp(now)
			return o
		})
	}
	for _, e := range seed.Entities {
		a.ensure("entity", e.ID, func(id string) obj {
			structure := e.Structure
			if structure == "" {
				structure = "corporation"
			}
			o := example("entity")
			o["id"], o["created_at"], o["idempotency_key"] = id, stamp(now), nil
			return entityObject(o, structure, map[string]any{"name": e.Name})
		})
	}
	for _, acct := range seed.Accounts {
		fresh := false
		id := a.ensure("account", acct.ID, func(id string) obj {
			o := example("account")
			o["id"], o["created_at"], o["idempotency_key"], o["status"], o["closed_at"] = id, stamp(now), nil, "open", nil
			o["name"], o["entity_id"], o["informational_entity_id"] = acct.Name, nil, nil
			if acct.EntityID != "" {
				o["entity_id"] = acct.EntityID
			}
			o["program_id"] = acct.ProgramID
			if acct.ProgramID == "" {
				o["program_id"] = a.defaultProgram()
			}
			fresh = true
			return o
		})
		if fresh && acct.Balance != 0 {
			a.transaction(id, acct.Balance, "Sample funds", "sample_funds", map[string]any{"originator": "localaws"}, nil, now)
		}
		for _, n := range acct.AccountNumbers {
			a.ensure("account_number", n.ID, func(numberID string) obj {
				o := example("account_number")
				o["id"], o["created_at"], o["idempotency_key"], o["account_id"], o["status"] = numberID, stamp(now), nil, id, "active"
				o["name"], o["account_number"], o["routing_number"] = n.Name, n.AccountNumber, ownRoutingNumber
				if n.Name == "" {
					o["name"] = acct.Name
				}
				if n.AccountNumber == "" {
					o["account_number"] = randomDigits(12)
				}
				o["inbound_ach"] = map[string]any{"debit_status": "allowed"}
				o["inbound_checks"] = map[string]any{"status": "check_transfers_only"}
				return o
			})
		}
	}
	for _, x := range seed.ExternalAccounts {
		a.ensure("external_account", x.ID, func(id string) obj {
			o := example("external_account")
			o["id"], o["created_at"], o["idempotency_key"], o["status"] = id, stamp(now), nil, "active"
			o["account_holder"], o["funding"] = "business", "checking"
			o["description"], o["account_number"], o["routing_number"] = x.Description, x.AccountNumber, x.RoutingNumber
			return o
		})
	}
}

// ensure makes an object of a type unless one with id exists, and answers
// its id.
func (a *API) ensure(typ, id string, make func(id string) obj) string {
	if id != "" && a.s.get(typ, id) != nil {
		return id
	}
	if id == "" {
		id = a.newID(typ)
	}
	if o := make(id); o != nil {
		a.s.put(o)
	}
	return id
}

// SeedNow adds seed's objects to a running Increase (what a scenario or the
// console sends), leaving what exists.
func (a *API) SeedNow(seed Seed) {
	a.mu.Lock()
	a.applySeed(seed)
	a.mu.Unlock()
	a.changed()
}

// Inbound is money arriving from outside: a wire, ACH or Real-Time Payments
// transfer to an account number (one is made when only the account is
// given).
type Inbound struct {
	Method          string `json:"method"` // wire (default), ach or rtp
	AccountID       string `json:"accountId"`
	AccountNumberID string `json:"accountNumberId"`
	Amount          int64  `json:"amount"`
	// Sender is the originator's name (debtor_name, or the ACH company).
	Sender      string `json:"sender"`
	Description string `json:"description"`
}

var inboundTypes = map[string]string{"wire": "inbound_wire_transfer", "ach": "inbound_ach_transfer", "rtp": "inbound_real_time_payments_transfer"}

// Arrive records an inbound transfer and answers it with its transaction.
func (a *API) Arrive(in Inbound) (map[string]any, error) {
	if in.Method == "" {
		in.Method = "wire"
	}
	typ, ok := inboundTypes[in.Method]
	if !ok {
		return nil, fmt.Errorf("method %q must be wire, ach or rtp", in.Method)
	}
	if in.AccountNumberID == "" && in.AccountID == "" {
		return nil, fmt.Errorf("money arrives at an accountId or accountNumberId; neither was given")
	}
	if in.AccountNumberID == "" {
		a.mu.Lock()
		if a.s.get("account", in.AccountID) == nil {
			a.mu.Unlock()
			return nil, fmt.Errorf("no account %s in localaws's Increase", in.AccountID)
		}
		for _, n := range a.s.all("account_number") {
			if n.str("account_id") == in.AccountID && n.str("status") == "active" {
				in.AccountNumberID = n.str("id")
				break
			}
		}
		a.mu.Unlock()
		if in.AccountNumberID == "" {
			_, out, _, err := a.Do(http.MethodPost, "/account_numbers", nil, mustJSON(map[string]any{"account_id": in.AccountID, "name": "Inbound payments"}), "")
			if err != nil {
				return nil, err
			}
			var number obj
			_ = json.Unmarshal(out, &number)
			in.AccountNumberID = number.str("id")
		}
	}
	body := map[string]any{"account_number_id": in.AccountNumberID, "amount": in.Amount}
	if in.Sender != "" {
		switch typ {
		case "inbound_ach_transfer":
			body["company_name"] = in.Sender
		default:
			body["debtor_name"] = in.Sender
		}
	}
	if in.Description != "" && typ == "inbound_wire_transfer" {
		body["description"] = in.Description
	}
	_, out, _, err := a.Do(http.MethodPost, "/simulations/"+typ+"s", nil, mustJSON(body), "")
	if err != nil {
		return nil, err
	}
	var transfer obj
	_ = json.Unmarshal(out, &transfer)
	result := map[string]any{"transfer": transfer, "transaction": nil}
	for _, k := range []string{"acceptance", "confirmation"} {
		if sub := transfer.child(k); sub != nil {
			a.mu.Lock()
			var t obj
			_ = json.Unmarshal(mustJSON(a.s.get("transaction", sub.str("transaction_id"))), &t)
			result["transaction"] = t
			a.mu.Unlock()
		}
	}
	return result, nil
}

// Fund adds sample funds to an account (cents; negative takes them away).
func (a *API) Fund(accountID string, amount int64) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s.get("account", accountID) == nil {
		return nil, fmt.Errorf("no account %s in localaws's Increase", accountID)
	}
	t := a.transaction(accountID, amount, "Sample funds", "sample_funds", map[string]any{"originator": "localaws"}, nil, a.now().UTC())
	defer a.changed()
	var out map[string]any
	_ = json.Unmarshal(mustJSON(t), &out)
	return out, nil
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

// AccountSummary is an account's line in a listing.
type AccountSummary struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	EntityID       string   `json:"entityId"`
	Status         string   `json:"status"`
	Current        int64    `json:"currentBalance"`
	Available      int64    `json:"availableBalance"`
	AccountNumbers []string `json:"accountNumbers"`
}

// TransferSummary is a transfer's (or an inbound transfer's) line.
type TransferSummary struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Amount    int64  `json:"amount"`
	AccountID string `json:"accountId"`
	Created   string `json:"createdAt"`
	// Counterparty is the destination account, account and routing number,
	// or the sender.
	Counterparty string `json:"counterparty"`
}

// Summary is the Increase group at a glance, newest first.
type Summary struct {
	Accounts  []AccountSummary  `json:"accounts"`
	Transfers []TransferSummary `json:"transfers"`
}

var transferTypes = []string{"account_transfer", "ach_transfer", "wire_transfer", "real_time_payments_transfer", "inbound_wire_transfer", "inbound_ach_transfer", "inbound_real_time_payments_transfer"}

// Summary lists the accounts with their balances and the transfers.
func (a *API) Summary() Summary {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := Summary{Accounts: []AccountSummary{}, Transfers: []TransferSummary{}}
	for _, acct := range a.s.all("account") {
		current, available := a.s.balance(acct.str("id"), nil)
		row := AccountSummary{ID: acct.str("id"), Name: acct.str("name"), EntityID: acct.str("entity_id"), Status: acct.str("status"), Current: current, Available: available, AccountNumbers: []string{}}
		for _, n := range a.s.all("account_number") {
			if n.str("account_id") == row.ID {
				row.AccountNumbers = append(row.AccountNumbers, n.str("id"))
			}
		}
		out.Accounts = append(out.Accounts, row)
	}
	for i := len(a.s.Order) - 1; i >= 0 && len(out.Transfers) < 200; i-- {
		o := a.s.Objects[a.s.Order[i]]
		typ := o.str("type")
		isTransfer := false
		for _, t := range transferTypes {
			isTransfer = isTransfer || t == typ
		}
		if !isTransfer {
			continue
		}
		row := TransferSummary{ID: o.str("id"), Type: typ, Status: o.str("status"), Amount: o.num("amount"), AccountID: o.str("account_id"), Created: o.str("created_at")}
		switch {
		case o.str("destination_account_id") != "":
			row.Counterparty = o.str("destination_account_id")
		case o.str("account_number") != "":
			row.Counterparty = o.str("account_number") + " / " + o.str("routing_number")
		case o.str("debtor_name") != "":
			row.Counterparty = o.str("debtor_name")
		case o.str("originator_company_name") != "":
			row.Counterparty = o.str("originator_company_name")
		}
		out.Transfers = append(out.Transfers, row)
	}
	return out
}

// Call runs an Increase API call without a key, for localaws's tools.
func (a *API) Call(method, path string, query url.Values, body []byte) (int, []byte) {
	status, out, _, err := a.Do(method, path, query, body, "")
	if err != nil {
		raw, _ := json.Marshal(err.body)
		return err.status, raw
	}
	return status, out
}

// --- persistence

// Snapshot persists every object and idempotency key.
func (a *API) Snapshot() any {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := json.Marshal(a.s)
	return json.RawMessage(raw)
}

// Restore loads what Snapshot saved, then adds seed objects it lacks.
func (a *API) Restore(raw []byte) error {
	s := newStore()
	if err := json.Unmarshal(raw, s); err != nil {
		return err
	}
	if s.Objects == nil {
		s.Objects = map[string]obj{}
	}
	if s.Keys == nil {
		s.Keys = map[string]idem{}
	}
	a.mu.Lock()
	a.s = s
	a.applySeed(a.seed)
	a.mu.Unlock()
	return nil
}

// Reset empties Increase back to its seed.
func (a *API) Reset() {
	a.mu.Lock()
	for _, t := range a.timers {
		t.Stop()
	}
	a.timers = nil
	a.s = newStore()
	a.applySeed(a.seed)
	a.mu.Unlock()
	a.changed()
}
