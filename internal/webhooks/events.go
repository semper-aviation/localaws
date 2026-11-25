package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/persona"
	"github.com/semper-aviation/localaws/internal/plaid"
	"github.com/semper-aviation/localaws/internal/stripe"
)

// The Events catalog: for each provider localaws.json's webhooks section
// configures, the external events it can simulate, each with a form whose
// choices come from what the fakes hold. The dashboard, TUI and CLI all
// draw their forms from it and run them through Act.

// Option is one choice for a field.
type Option struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// Field is one input of an action's form. With Strict the value must be one
// of Options; otherwise they are suggestions.
type Field struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Value   string   `json:"value,omitempty"`
	Help    string   `json:"help,omitempty"`
	Options []Option `json:"options,omitempty"`
	Strict  bool     `json:"strict,omitempty"`
	// Multiline is a JSON body.
	Multiline bool `json:"multiline,omitempty"`
}

// Action is one external event a provider can simulate.
type Action struct {
	Name   string  `json:"name"`
	Label  string  `json:"label"`
	Help   string  `json:"help,omitempty"`
	Fields []Field `json:"fields"`
}

// ProviderEvents is one configured provider: where its webhooks go and what
// can be simulated. Error says why sending would fail (no function, no
// secret), so the form can say so before it is filled in.
type ProviderEvents struct {
	Provider string   `json:"provider"`
	Target   string   `json:"target"`
	Error    string   `json:"error,omitempty"`
	Actions  []Action `json:"actions"`
}

// ActRequest runs one action with its form's values.
type ActRequest struct {
	Provider string            `json:"provider"`
	Action   string            `json:"action"`
	Fields   map[string]string `json:"fields"`
}

// ActResult is what an action did: each webhook it sent and the receiver's
// answer, and the object it made or changed in a fake (a refund, a dispute,
// a queued transfer event).
type ActResult struct {
	Provider string   `json:"provider"`
	Action   string   `json:"action"`
	Summary  string   `json:"summary"`
	Results  []Result `json:"results"`
	Object   any      `json:"object,omitempty"`
}

// FormDefaults are the values an action's form starts with (the newest
// PaymentIntent, a default status), for a caller that gives only some
// fields: the CLI's webhook run and a scenario's webhook step.
func FormDefaults(catalog []ProviderEvents, provider, action string) map[string]string {
	out := map[string]string{}
	for _, p := range catalog {
		for _, a := range p.Actions {
			if p.Provider != provider || a.Name != action {
				continue
			}
			for _, f := range a.Fields {
				if f.Value != "" {
					out[f.Name] = f.Value
				}
			}
		}
	}
	return out
}

// Catalog lists every configured provider's actions, sorted by provider.
func (s *Sender) Catalog() []ProviderEvents {
	names := make([]string, 0, len(s.Targets))
	for name := range s.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	out := []ProviderEvents{}
	for _, name := range names {
		p := ProviderEvents{Provider: name, Actions: s.actions(name)}
		p.Target, p.Error = s.describeTarget(name)
		out = append(out, p)
	}
	return out
}

// describeTarget names where a provider's webhooks go, or why they cannot.
func (s *Sender) describeTarget(provider string) (string, string) {
	t := s.Targets[provider]
	if !slices.Contains(Providers, provider) {
		return t.Function, fmt.Sprintf("localaws cannot sign %s webhooks (it signs %s)", provider, strings.Join(Providers, ", "))
	}
	if provider == "plaid" {
		dest := s.destination(t)
		if dest == "" {
			return "", "set webhooks.plaid.url to the local route that receives Plaid webhooks"
		}
		return dest, ""
	}
	fn, ok := s.Lambda.Resolve(t.Function)
	if t.Function == "" || !ok {
		return t.Function, fmt.Sprintf("webhooks.%s.function names no function in the manifest", provider)
	}
	if provider != "sendgrid" {
		if v, _ := s.Lambda.EnvValue(fn, t.SecretEnv); t.SecretEnv == "" || v == "" {
			return fn, fmt.Sprintf("%s has no signing secret: set webhooks.%s.secretEnv to a variable in its environment", fn, provider)
		}
	}
	return fn, ""
}

func (s *Sender) actions(provider string) []Action {
	var out []Action
	switch provider {
	case "stripe":
		out = s.stripeActions()
	case "twilio":
		out = []Action{s.twilioAction()}
	case "sendgrid":
		out = []Action{s.sendgridAction()}
	case "persona":
		out = s.personaActions()
	case "cko":
		out = []Action{s.ckoAction()}
	case "plaid":
		out = []Action{s.plaidAction()}
	case "nylas":
		out = s.nylasActions()
	case "dineup":
		out = s.dineupActions()
	}
	if provider != "twilio" && slices.Contains(Providers, provider) {
		out = append(out, rawAction(provider))
	}
	return out
}

// rawAction sends a body as given, signed.
func rawAction(provider string) Action {
	defaults := map[string]string{"stripe": "payment_intent.succeeded", "sendgrid": "delivered", "persona": "inquiry.completed", "cko": "payment_approved", "nylas": "message.created", "plaid": "TRANSFER_EVENTS_UPDATE", "dineup": "order.updated"}
	help := map[string]string{
		"stripe":   "The event's data.object as JSON; empty sends the newest PaymentIntent.",
		"sendgrid": "The event array as JSON; empty reports on the newest mail.",
		"plaid":    "The webhook body as JSON; empty sends {webhook_type, webhook_code, environment}.",
	}[provider]
	if help == "" {
		help = "The whole event as JSON; empty builds one."
	}
	return Action{Name: "raw", Label: "Send a webhook with my own body", Help: "Signed like the real thing, with the body you give.", Fields: []Field{
		{Name: "event", Label: "Event type", Value: defaults[provider]},
		{Name: "body", Label: "Body", Help: help, Multiline: true},
	}}
}

// --- Stripe

func (s *Sender) stripeActions() []Action {
	intents := s.Stripe.List()
	pick := func(label string, keep func(stripe.Intent) bool) Field {
		f := Field{Name: "intent", Label: label, Strict: true}
		for _, pi := range intents {
			if keep(pi) {
				f.Options = append(f.Options, Option{Value: str(pi["id"]), Label: intentLabel(pi)})
			}
		}
		if len(f.Options) > 0 {
			f.Value = f.Options[0].Value
		} else {
			f.Help = "No PaymentIntent qualifies yet."
		}
		return f
	}
	status := func(want ...string) func(stripe.Intent) bool {
		return func(pi stripe.Intent) bool { return slices.Contains(want, str(pi["status"])) }
	}
	every := func(stripe.Intent) bool { return true }
	refundable := func(pi stripe.Intent) bool { return s.Stripe.Refundable(str(pi["id"])) > 0 }
	undisputed := func(pi stripe.Intent) bool {
		_, disputed := s.Stripe.DisputeOf(str(pi["id"]))
		return pi["status"] == "succeeded" && !disputed
	}
	openDispute := func(pi stripe.Intent) bool {
		d, ok := s.Stripe.DisputeOf(str(pi["id"]))
		return ok && d["status"] != "won" && d["status"] != "lost"
	}
	eventField := Field{Name: "event", Label: "Event type", Value: "payment_intent.succeeded", Options: options(stripeEventTypes...)}
	if len(intents) > 0 {
		eventField.Value = stripeEventFor(str(intents[0]["status"]))
	}
	reasons := append([]Option{{Value: "", Label: "none"}}, options(stripe.RefundReasons...)...)
	return []Action{
		{Name: "event", Label: "Send an event for a PaymentIntent", Help: "The intent as it is now, in an event of the type you pick.",
			Fields: []Field{pick("PaymentIntent", every), eventField}},
		{Name: "refund", Label: "Refund (from the Dashboard)", Help: "charge.refunded, refund.created, then charge.refund.updated and refund.updated as the reference number arrives.",
			Fields: []Field{pick("PaymentIntent", refundable),
				{Name: "amount", Label: "Amount (cents)", Help: "Empty refunds everything not yet refunded."},
				{Name: "reason", Label: "Reason", Options: reasons, Strict: true}}},
		{Name: "dispute", Label: "Dispute (the cardholder's bank)", Help: "charge.dispute.created and charge.dispute.funds_withdrawn.",
			Fields: []Field{pick("PaymentIntent", undisputed), {Name: "reason", Label: "Reason", Value: "fraudulent", Options: options(stripe.DisputeReasons...), Strict: true}}},
		{Name: "close-dispute", Label: "Decide a dispute", Help: "Won: charge.dispute.updated (under review), charge.dispute.closed, charge.dispute.funds_reinstated. Lost: charge.dispute.closed.",
			Fields: []Field{pick("PaymentIntent", openDispute), {Name: "outcome", Label: "Outcome", Value: "won", Options: options("won", "lost"), Strict: true}}},
		{Name: "settle", Label: "Settle a processing debit (the bank)", Help: "For an intent confirmed with the processing outcome: charge.succeeded and payment_intent.succeeded, or charge.failed and payment_intent.payment_failed.",
			Fields: []Field{pick("PaymentIntent", status("processing")),
				{Name: "result", Label: "Result", Value: "succeeded", Options: options("succeeded", "failed"), Strict: true},
				{Name: "failure", Label: "Failure code", Value: "insufficient_funds", Options: options(sortedKeys(stripe.DebitFailures)...), Strict: true, Help: "Used when the result is failed."}}},
		{Name: "expire-hold", Label: "Let a hold expire", Help: "charge.expired and payment_intent.canceled with cancellation_reason automatic.",
			Fields: []Field{pick("PaymentIntent", status("requires_capture"))}},
	}
}

var stripeEventTypes = []string{"payment_intent.created", "payment_intent.processing", "payment_intent.requires_action", "payment_intent.amount_capturable_updated",
	"payment_intent.succeeded", "payment_intent.payment_failed", "payment_intent.canceled"}

// stripeEventFor is the event Stripe sends on an intent reaching status.
func stripeEventFor(status string) string {
	switch status {
	case "requires_capture":
		return "payment_intent.amount_capturable_updated"
	case "succeeded":
		return "payment_intent.succeeded"
	case "canceled":
		return "payment_intent.canceled"
	case "processing":
		return "payment_intent.processing"
	case "requires_action":
		return "payment_intent.requires_action"
	}
	return "payment_intent.created"
}

func intentLabel(pi stripe.Intent) string {
	return fmt.Sprintf("%s · %s %s · %s", pi["id"], cents(pi["amount"]), strings.ToUpper(str(pi["currency"])), pi["status"])
}

func (s *Sender) actStripe(ctx context.Context, action string, f map[string]string) (ActResult, error) {
	id := f["intent"]
	if id == "" {
		return ActResult{}, fmt.Errorf("pick a PaymentIntent")
	}
	if action == "event" {
		res, err := s.Send(ctx, Request{Provider: "stripe", Event: f["event"], Ref: id})
		if err != nil {
			return ActResult{}, err
		}
		return ActResult{Results: []Result{res}}, nil
	}
	var (
		done stripe.ExternalResult
		err  error
	)
	switch action {
	case "refund":
		var amount int64
		if v := strings.TrimSpace(f["amount"]); v != "" {
			if amount, err = strconv.ParseInt(v, 10, 64); err != nil || amount <= 0 {
				return ActResult{}, fmt.Errorf("amount %q is not a positive whole number of cents", v)
			}
		}
		done, err = s.Stripe.Refund(id, amount, f["reason"])
	case "dispute":
		done, err = s.Stripe.Dispute(id, f["reason"])
	case "close-dispute":
		done, err = s.Stripe.CloseDispute(id, f["outcome"])
	case "settle":
		done, err = s.Stripe.Settle(id, orDefault(f["result"], "succeeded") == "succeeded", f["failure"])
	case "expire-hold":
		done, err = s.Stripe.ExpireHold(id)
	default:
		return ActResult{}, unknownAction("stripe", action)
	}
	if err != nil {
		return ActResult{}, err
	}
	out := ActResult{Object: done.Object}
	// Events from earlier API calls go first, as they happened first.
	s.Stripe.Drain()
	for _, e := range done.Events {
		res, err := s.StripeEvent(ctx, e)
		if err != nil {
			out.Summary = fmt.Sprintf("the local Stripe changed, but its events were not sent: %v", err)
			return out, nil
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// --- Twilio

// twilioSequences are the status callbacks Twilio sends on the way to each
// outcome; Twilio sends none for a message's first status.
var twilioSequences = []Option{
	{Value: "sent,delivered", Label: "delivered (sent → delivered)"},
	{Value: "queued,sent,delivered", Label: "delivered via a Messaging Service (queued → sent → delivered)"},
	{Value: "sent,undelivered", Label: "undelivered (sent → undelivered)"},
	{Value: "queued,failed", Label: "failed (queued → failed)"},
	{Value: "sent", Label: "sent only"},
	{Value: "delivered", Label: "delivered only"},
	{Value: "read", Label: "read (WhatsApp)"},
}

func (s *Sender) twilioAction() Action {
	sms := Field{Name: "sms", Label: "SMS", Strict: true}
	for _, it := range s.Outbox.List(outbox.SMS, 50) {
		label := fmt.Sprintf("%s · to %s · %s", it.Meta["sid"], strings.Join(it.To, ", "), orDefault(it.Meta["status"], "sent"))
		sms.Options = append(sms.Options, Option{Value: it.Meta["sid"], Label: label})
	}
	if len(sms.Options) > 0 {
		sms.Value = sms.Options[0].Value
	} else {
		sms.Help = "No SMS captured yet."
	}
	codes := make([]Option, 0, len(TwilioErrorCodes))
	for _, c := range sortedKeys(TwilioErrorCodes) {
		codes = append(codes, Option{Value: c, Label: c + " " + TwilioErrorCodes[c]})
	}
	return Action{Name: "status", Label: "Status callbacks for a captured SMS", Help: "Posted to the message's StatusCallback, else the webhook function, signed with X-Twilio-Signature.",
		Fields: []Field{sms,
			{Name: "sequence", Label: "Outcome", Value: twilioSequences[0].Value, Options: twilioSequences, Help: "Statuses to report, in order (comma-separated)."},
			{Name: "errorCode", Label: "ErrorCode", Value: "30006", Options: codes, Strict: true, Help: "Reported with failed and undelivered."}}}
}

func (s *Sender) actTwilio(ctx context.Context, f map[string]string) (ActResult, error) {
	var out ActResult
	statuses := strings.Split(orDefault(f["sequence"], "sent,delivered"), ",")
	for _, st := range statuses {
		if st = strings.TrimSpace(st); !slices.Contains(TwilioStatuses, st) {
			return ActResult{}, fmt.Errorf("status %q is not one of %s", st, strings.Join(TwilioStatuses, ", "))
		}
	}
	for _, st := range statuses {
		res, err := s.Send(ctx, Request{Provider: "twilio", Event: strings.TrimSpace(st), Ref: f["sms"], Fields: map[string]string{"errorCode": f["errorCode"]}})
		if err != nil {
			return out, err
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// --- SendGrid

func (s *Sender) sendgridAction() Action {
	mail := Field{Name: "mail", Label: "Mail", Strict: true}
	recipient := Field{Name: "recipient", Label: "Recipient", Options: []Option{{Value: "", Label: "every recipient"}}, Help: "Empty reports on every recipient."}
	for i, it := range s.Outbox.List(outbox.Mail, 50) {
		mail.Options = append(mail.Options, Option{Value: it.ID, Label: fmt.Sprintf("%s · %s → %s", it.ID, it.Subject, strings.Join(it.To, ", "))})
		if i == 0 {
			for _, to := range it.To {
				recipient.Options = append(recipient.Options, Option{Value: to})
			}
		}
	}
	if len(mail.Options) > 0 {
		mail.Value = mail.Options[0].Value
	} else {
		mail.Help = "No mail captured yet."
	}
	return Action{Name: "event", Label: "Event Webhook for a captured mail", Help: "One event per recipient, each with its own sg_message_id and its personalization's custom args, signed with SendGrid's ECDSA key.",
		Fields: []Field{mail,
			{Name: "event", Label: "Event", Value: "delivered", Options: options(SendGridEvents...), Strict: true},
			recipient,
			{Name: "reason", Label: "Reason", Help: "bounce and dropped (default 500 unknown recipient / Bounced Address)."},
			{Name: "type", Label: "Bounce type", Value: "bounce", Options: options("bounce", "blocked"), Strict: true, Help: "bounce only."},
			{Name: "bounceClassification", Label: "Bounce classification", Value: "Invalid Address", Options: options(SendGridBounceClassifications...), Strict: true, Help: "bounce only."},
			{Name: "url", Label: "URL", Help: "click and group_unsubscribe (default https://example.com/)."},
			{Name: "asmGroupId", Label: "Unsubscribe group", Help: "group_unsubscribe (default 1)."}}}
}

// --- Persona

func (s *Sender) personaActions() []Action {
	existing := func(kind string) Field {
		f := Field{Name: "id", Label: map[string]string{"inquiry": "Inquiry", "case": "Case"}[kind], Options: []Option{{Value: "", Label: "a new " + kind}},
			Help: "A known one moves on, keeping its values; empty starts a new one."}
		for _, r := range s.Persona.List() {
			if r.Kind == kind {
				f.Options = append(f.Options, Option{Value: r.ID, Label: fmt.Sprintf("%s · %s · %s", r.ID, r.Status, orDefault(r.ReferenceID, "no reference id"))})
			}
		}
		return f
	}
	common := func(kind string, statuses []string, status, refHelp string) []Field {
		return []Field{
			existing(kind),
			{Name: "status", Label: "Status", Value: status, Options: options(statuses...), Strict: true},
			{Name: "referenceId", Label: "Reference id", Help: refHelp},
			{Name: "updatedAt", Label: "Updated at", Help: "RFC 3339; empty is now (receivers ignore an update older than what they have)."},
			{Name: "inflection", Label: "Key inflection", Value: "camel", Options: options(persona.Inflections...), Strict: true, Help: "The webhook's key inflection setting in Persona."},
		}
	}
	values := func(spec []persona.Field) []Field {
		out := make([]Field, 0, len(spec))
		for _, f := range spec {
			out = append(out, Field{Name: f.Name, Label: f.Label, Help: "Empty: " + f.Default + " (or the value it already has)."})
		}
		return out
	}
	return []Action{
		{Name: "inquiry", Label: "Inquiry (KYC) status", Help: "inquiry.created, .started, .completed, .approved, .declined, .expired, .failed or .marked-for-review; GET /inquiries/{id} on the local Persona then returns the same person.",
			Fields: append(common("inquiry", persona.InquiryStatuses, "completed", "The id your app gave Persona for the person (usr…)."), values(persona.PersonFields)...)},
		{Name: "case", Label: "Case (KYB) status", Help: "case.created or case.status-updated, with the business's inquiry (carrying the reference id) and its control person's in included; GET /cases/{id} returns them too.",
			Fields: append(append(common("case", persona.CaseStatuses, "Ready for Review", "The id your app gave Persona for the business (cmp…)."), values(persona.BusinessFields)...), values(persona.PersonFields)...)},
	}
}

func (s *Sender) actPersona(ctx context.Context, action string, f map[string]string) (ActResult, error) {
	fields := map[string]string{"kind": action}
	for k, v := range f {
		fields[k] = v
	}
	res, err := s.Send(ctx, Request{Provider: "persona", Fields: fields})
	if err != nil {
		return ActResult{}, err
	}
	return ActResult{Results: []Result{res}}, nil
}

// --- Checkout.com

func (s *Sender) ckoAction() Action {
	payment := Field{Name: "paymentId", Label: "Payment", Options: []Option{{Value: "", Label: "a new payment"}},
		Help: "One sent before keeps its amount, metadata and balances; or type a pay_… id the API made."}
	payments := s.ckoPaymentsList()
	for _, p := range payments {
		payment.Options = append(payment.Options, Option{Value: p.ID, Label: fmt.Sprintf("%s · %s %s · captured %s", p.ID, cents(p.Authorized), p.Currency, cents(p.Captured))})
	}
	declines := make([]Option, 0, len(CKODeclines))
	for _, c := range sortedKeys(CKODeclines) {
		declines = append(declines, Option{Value: c, Label: c + " " + CKODeclines[c]})
	}
	fields := []Field{
		{Name: "type", Label: "Event", Value: "payment_approved", Options: options(CKOEvents...), Strict: true},
		payment,
		{Name: "amount", Label: "Amount (minor units)", Help: "Empty: the payment's amount, or what is left to capture or refund (10000 for a new one)."},
		{Name: "currency", Label: "Currency", Value: "USD"},
		{Name: "responseCode", Label: "Decline code", Value: "20051", Options: declines, Strict: true, Help: "For the *_declined events."},
		{Name: "reference", Label: "Reference", Help: "Your order reference; empty keeps the payment's."},
		{Name: "customerEmail", Label: "Customer email"},
	}
	var last *ckoPayment
	if len(payments) > 0 {
		last = &payments[0]
	}
	for _, name := range s.Targets["cko"].MetadataFields {
		f := Field{Name: name, Label: "metadata." + name}
		if last != nil {
			f.Help = fmt.Sprintf("Empty keeps the payment's (%v).", last.Metadata[name])
		}
		fields = append(fields, f)
	}
	fields = append(fields, Field{Name: "metadata", Label: "More metadata (JSON)", Help: `A JSON object merged into metadata, e.g. {"orderId":"42"}.`})
	return Action{Name: "payment", Label: "Payment event", Help: "Signed with Cko-Signature; data.id is the payment, with its amount, response, balances, metadata and _links.", Fields: fields}
}

// --- Plaid

func (s *Sender) plaidAction() Action {
	transfer := Field{Name: "transferId", Label: "Transfer id", Help: "The transfer_id your app stored when it created the transfer."}
	seen := map[string]bool{}
	for _, e := range s.Plaid.Events() {
		if !seen[e.TransferID] {
			seen[e.TransferID] = true
			transfer.Options = append(transfer.Options, Option{Value: e.TransferID, Label: fmt.Sprintf("%s · %s · %s", e.TransferID, e.EventType, e.TransferAmount)})
		}
	}
	if len(transfer.Options) > 0 {
		transfer.Value = transfer.Options[0].Value
	}
	codes := make([]Option, 0, len(plaid.ReturnCodes))
	for _, c := range sortedKeys(plaid.ReturnCodes) {
		codes = append(codes, Option{Value: c, Label: c + " " + plaid.ReturnCodes[c]})
	}
	return Action{Name: "transfer", Label: "Transfer status", Help: "Queues the event for /transfer/event/sync on the local Plaid, then sends TRANSFER_EVENTS_UPDATE with a Plaid-Verification JWT.",
		Fields: []Field{transfer,
			{Name: "eventType", Label: "Event type", Value: "posted", Options: options(plaid.EventTypes...), Strict: true},
			{Name: "amount", Label: "Amount", Help: "Dollars, as Plaid reports it (12.34); empty keeps the transfer's (100.00 for a new one)."},
			{Name: "accountId", Label: "Account id", Help: "Empty keeps the transfer's, or makes one."},
			{Name: "transferType", Label: "Transfer type", Value: "debit", Options: options("debit", "credit"), Strict: true},
			{Name: "returnCode", Label: "Return code", Value: "R01", Options: codes, Strict: true, Help: "For failed and returned."}}}
}

func (s *Sender) actPlaid(ctx context.Context, f map[string]string) (ActResult, error) {
	event, err := s.Plaid.Queue(plaid.EventInput{TransferID: f["transferId"], EventType: f["eventType"], Amount: f["amount"], AccountID: f["accountId"], TransferType: f["transferType"], ReturnCode: f["returnCode"]})
	if err != nil {
		return ActResult{}, err
	}
	out := ActResult{Object: event}
	res, err := s.Send(ctx, Request{Provider: "plaid", Event: "TRANSFER_EVENTS_UPDATE"})
	if err != nil {
		out.Summary = fmt.Sprintf("queued event %d, but the webhook was not sent: %v", event.EventID, err)
		return out, nil
	}
	out.Results = []Result{res}
	return out, nil
}

// Act runs one action.
func (s *Sender) Act(ctx context.Context, req ActRequest) (ActResult, error) {
	if _, ok := s.Targets[req.Provider]; !ok {
		return ActResult{}, fmt.Errorf("localaws.json configures no webhooks.%s", req.Provider)
	}
	f := req.Fields
	if f == nil {
		f = map[string]string{}
	}
	// A misspelt field would otherwise be dropped and the form's default sent.
	for _, a := range s.actions(req.Provider) {
		if a.Name != req.Action {
			continue
		}
		known := make([]string, 0, len(a.Fields))
		for _, field := range a.Fields {
			known = append(known, field.Name)
		}
		for name := range f {
			if !slices.Contains(known, name) {
				return ActResult{}, fmt.Errorf("%s %s has no field %q (it has %s)", req.Provider, req.Action, name, strings.Join(known, ", "))
			}
		}
	}
	var (
		out ActResult
		err error
	)
	switch {
	case req.Action == "raw":
		var body json.RawMessage
		if raw := strings.TrimSpace(f["body"]); raw != "" {
			if !json.Valid([]byte(raw)) {
				return ActResult{}, fmt.Errorf("the body is not valid JSON")
			}
			body = json.RawMessage(raw)
		}
		var res Result
		if res, err = s.Send(ctx, Request{Provider: req.Provider, Event: f["event"], Body: body}); err == nil {
			out.Results = []Result{res}
		}
	case req.Provider == "stripe":
		out, err = s.actStripe(ctx, req.Action, f)
	case req.Provider == "twilio" && req.Action == "status":
		out, err = s.actTwilio(ctx, f)
	case req.Provider == "sendgrid" && req.Action == "event":
		var res Result
		fields := map[string]string{}
		for k, v := range f {
			fields[k] = v
		}
		if res, err = s.Send(ctx, Request{Provider: "sendgrid", Event: f["event"], Ref: f["mail"], Fields: fields}); err == nil {
			out.Results = []Result{res}
		}
	case req.Provider == "persona" && (req.Action == "inquiry" || req.Action == "case"):
		out, err = s.actPersona(ctx, req.Action, f)
	case req.Provider == "cko" && req.Action == "payment":
		var res Result
		if res, err = s.Send(ctx, Request{Provider: "cko", Event: f["type"], Fields: f}); err == nil {
			out.Results = []Result{res}
		}
	case req.Provider == "plaid" && req.Action == "transfer":
		out, err = s.actPlaid(ctx, f)
	case req.Provider == "nylas":
		out, err = s.actNylas(ctx, req.Action, f)
	case req.Provider == "dineup":
		out, err = s.actDineUp(ctx, req.Action, f)
	default:
		return ActResult{}, unknownAction(req.Provider, req.Action)
	}
	if err != nil {
		return ActResult{}, err
	}
	out.Provider, out.Action = req.Provider, req.Action
	if out.Results == nil {
		out.Results = []Result{}
	}
	if out.Summary == "" {
		out.Summary = summarize(req.Provider, out.Results)
	}
	return out, nil
}

// summarize is one line for a status bar: each event and its answer.
func summarize(provider string, results []Result) string {
	parts := make([]string, 0, len(results))
	for _, r := range results {
		parts = append(parts, fmt.Sprintf("%s → %d", r.Event, r.Status))
	}
	if len(parts) == 0 {
		return provider + ": nothing sent"
	}
	return provider + " " + strings.Join(parts, ", ")
}

func unknownAction(provider, action string) error {
	return fmt.Errorf("%s has no action %q", provider, action)
}

func options(values ...string) []Option {
	out := make([]Option, len(values))
	for i, v := range values {
		out[i] = Option{Value: v}
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// cents formats an amount in minor units, which is a float64 once restored
// from JSON.
func cents(v any) string {
	var n int64
	switch x := v.(type) {
	case int64:
		n = x
	case int:
		n = int64(x)
	case float64:
		n = int64(x)
	}
	return fmt.Sprintf("%d.%02d", n/100, n%100)
}
