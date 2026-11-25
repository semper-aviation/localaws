package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/semper-aviation/localaws/internal/dineup"
)

// dineupEvent is the DineUp delivery to send: the body given, a ping, or
// one about the local DineUp's flight req.Ref names (an id, an external
// reference, or the newest for "" and "latest") as it is now, with its next
// sequence. Fields: sequence and invoicedAmount replace the flight's own in
// this delivery only; subjectType and subjectId name what changed. The
// third result is the delivery's id, which the DineUp-Delivery header
// repeats.
func (s *Sender) dineupEvent(req Request) ([]byte, string, string, error) {
	event := orDefault(req.Event, "order.updated")
	if len(req.Body) > 0 {
		var given struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(req.Body, &given)
		return req.Body, event, given.ID, nil
	}
	if s.DineUp == nil {
		return nil, "", "", errors.New("no local DineUp to report on; pass --body with the delivery")
	}
	if event == "ping" {
		body, id, err := s.DineUp.Ping()
		return body, event, id, err
	}
	f := req.Fields
	in := dineup.DeliveryInput{Ref: orDefault(f["flight"], req.Ref), Event: event, InvoicedAmount: strings.TrimSpace(f["invoicedAmount"]), SubjectType: f["subjectType"]}
	if v := strings.TrimSpace(f["sequence"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, "", "", fmt.Errorf("sequence is a whole number, not %q", v)
		}
		in.Sequence = &n
	}
	if v := strings.TrimSpace(f["subjectId"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, "", "", fmt.Errorf("subjectId is a whole number, not %q", v)
		}
		in.SubjectID = n
	}
	body, id, err := s.DineUp.Delivery(in)
	return body, event, id, err
}

// dineupActions are the Events tab's DineUp actions: what the flyers and
// the caterer do to a flight's orders, a delivery about a flight as it is,
// and DineUp's test delivery.
func (s *Sender) dineupActions() []Action {
	if s.DineUp == nil {
		return nil
	}
	flight := Field{Name: "flight", Label: "Flight", Help: "An id, or the external reference your code gave it (Goodwin's catering order id)."}
	for _, f := range s.DineUp.Flights() {
		flight.Options = append(flight.Options, Option{Value: strconv.Itoa(f.ID), Label: strings.TrimSpace(fmt.Sprintf("%s · %s · %s · owed %s · sequence %d", f.ExternalReference, f.DepartureAirport, f.Status, f.InvoicedAmount, f.WebhookSequence))})
	}
	if len(flight.Options) > 0 {
		flight.Value = flight.Options[0].Value
	} else {
		flight.Help = "No flight yet: the code makes one with POST /flights."
	}
	sequence := Field{Name: "sequence", Label: "Sequence", Help: "Empty: the flight's next. A number sends this delivery with it and leaves the flight's alone, to send one late or twice."}
	invoiced := Field{Name: "invoicedAmount", Label: "Invoiced amount", Help: "Empty: what the flight's orders come to. Dollars with two decimals; replaces the amount in this delivery only."}
	return []Action{
		{Name: "order", Label: "A flyer's order is placed or moves on", Help: "Adds an order to the flight (or changes the one named), as the flyers and the caterer do at DineUp, then sends order.created or order.updated with the flight: its orders, the invoiced_amount they come to (the broker's confirmed orders that were not cancelled) and the delivery's sequence.",
			Fields: []Field{flight,
				{Name: "order", Label: "Order", Help: "An order id of the flight to change it; empty adds one."},
				{Name: "status", Label: "Status", Options: options(dineup.OrderStatuses...), Strict: true, Help: "Empty: upcoming for a new order, else as it is. An order counts once it is confirmed (upcoming or later), and the amount may reach an invoice once every confirmed order has ended (delivered, delivery_failed, returned, cancelled)."},
				{Name: "amount", Label: "Order amount", Help: "Dollars with two decimals; empty: 64.13 for a new order."},
				{Name: "paidBy", Label: "Paid by", Options: options(dineup.Payers...), Strict: true, Help: "Empty: broker for a new order. Only the broker's orders are invoiced."},
				{Name: "flyer", Label: "Flyer's name"},
				{Name: "noWebhook", Label: "Send no webhook", Value: "false", Options: options("false", "true"), Strict: true, Help: "true only changes the order: its delivery is lost (the flight's sequence still moves on), and a read of GET /flights finds the amount."}}},
		{Name: "deliver", Label: "Send a delivery about a flight", Help: "The flight as it is now, signed, with its next sequence: what DineUp sends after any change to a flight.",
			Fields: []Field{flight, {Name: "event", Label: "Event", Value: "order.updated"}, sequence, invoiced}},
		{Name: "ping", Label: "Ping", Help: "DineUp's test delivery: no flight, sequence 0.", Fields: []Field{}},
	}
}

// actDineUp runs a DineUp action.
func (s *Sender) actDineUp(ctx context.Context, action string, f map[string]string) (ActResult, error) {
	if s.DineUp == nil {
		return ActResult{}, errors.New("no local DineUp")
	}
	switch action {
	case "ping":
		res, err := s.Send(ctx, Request{Provider: "dineup", Event: "ping"})
		if err != nil {
			return ActResult{}, err
		}
		return ActResult{Results: []Result{res}}, nil
	case "deliver":
		res, err := s.Send(ctx, Request{Provider: "dineup", Event: f["event"], Ref: f["flight"], Fields: map[string]string{"sequence": f["sequence"], "invoicedAmount": f["invoicedAmount"]}})
		if err != nil {
			return ActResult{}, err
		}
		return ActResult{Results: []Result{res}}, nil
	case "order":
	default:
		return ActResult{}, unknownAction("dineup", action)
	}
	in := dineup.OrderInput{Status: f["status"], Amount: strings.TrimSpace(f["amount"]), PaidBy: f["paidBy"], FlyerName: f["flyer"]}
	if v := strings.TrimSpace(f["order"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return ActResult{}, fmt.Errorf("order is an order id (a number), not %q", v)
		}
		in.ID = n
	}
	noWebhook, _ := strconv.ParseBool(orDefault(f["noWebhook"], "false"))
	flight, order, created, err := s.DineUp.SetOrder(f["flight"], in)
	if err != nil {
		return ActResult{}, err
	}
	out := ActResult{Object: map[string]any{"flight": flight, "order": order}}
	described := fmt.Sprintf("order %d of flight %d is %s (%s, paid by the %s); the flight owes %s", order.ID, flight.ID, order.Status, order.Amount, order.PaidBy, flight.InvoicedAmount)
	if noWebhook {
		// DineUp planned a delivery for the change, so the flight's sequence
		// moves on though nothing arrives.
		if _, _, err := s.DineUp.Delivery(dineup.DeliveryInput{Ref: strconv.Itoa(flight.ID)}); err != nil {
			return ActResult{}, err
		}
		out.Summary = described + "; no webhook sent"
		return out, nil
	}
	event := "order.updated"
	if created {
		event = "order.created"
	}
	res, err := s.Send(ctx, Request{Provider: "dineup", Event: event, Ref: strconv.Itoa(flight.ID), Fields: map[string]string{"subjectType": "order", "subjectId": strconv.Itoa(order.ID)}})
	if err != nil {
		out.Summary = fmt.Sprintf("%s, but the webhook was not sent: %v", described, err)
		return out, nil
	}
	out.Results = []Result{res}
	return out, nil
}
