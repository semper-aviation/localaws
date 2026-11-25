package main

import (
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/semper-aviation/localaws/internal/dineup"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

const dineupUsage = `usage:
  localaws dineup [ls]                             the flights the code made, what each owes and its webhook sequence
  localaws dineup order <flight> [order=<id>] [status=delivered] [amount=64.13] [paidBy=broker|coordinator|flyer] [flyer=name] [noWebhook=true]
      a flyer's order is placed (or, with order=, moves on), then the signed webhook with the flight's
      invoiced_amount and webhook_sequence; statuses: ` + "pending, submitted, upcoming, in_transit, delivered, delivery_failed, returned, cancelled" + `
  localaws dineup webhook <flight> [event] [sequence=n] [invoicedAmount=64.13]
      a delivery about the flight as it is (order.updated by default); sequence= sends it late or twice
  localaws dineup ping                             DineUp's test delivery
  localaws dineup airport <code> on|off            whether DineUp caters an airport (KXYZ is off)
A flight is its DineUp id or the external reference the code gave it; "latest" is the newest.`

func (c *client) dineup(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		return c.dineupList()
	}
	// fields reads field=value arguments into an Events action's fields.
	fields := func(rest []string, into map[string]string) error {
		for _, kv := range rest {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("%q is not field=value\n%s", kv, dineupUsage)
			}
			into[k] = v
		}
		return nil
	}
	act := func(action string, f map[string]string) error {
		var res webhooks.ActResult
		if err := c.post("/_localaws/api/events/send", webhooks.ActRequest{Provider: "dineup", Action: action, Fields: f}, &res); err != nil {
			return err
		}
		fmt.Println(res.Summary)
		for _, r := range res.Results {
			printWebhookResult("dineup", r)
		}
		return nil
	}
	switch args[0] {
	case "order":
		if len(args) < 2 {
			return errors.New(dineupUsage)
		}
		f := map[string]string{"flight": args[1]}
		if err := fields(args[2:], f); err != nil {
			return err
		}
		return act("order", f)
	case "webhook":
		if len(args) < 2 {
			return errors.New(dineupUsage)
		}
		f := map[string]string{"flight": args[1], "event": "order.updated"}
		rest := args[2:]
		if len(rest) > 0 && !strings.Contains(rest[0], "=") {
			f["event"] = rest[0]
			rest = rest[1:]
		}
		if err := fields(rest, f); err != nil {
			return err
		}
		return act("deliver", f)
	case "ping":
		return act("ping", map[string]string{})
	case "airport":
		if len(args) != 3 || (args[2] != "on" && args[2] != "off") {
			return errors.New(dineupUsage)
		}
		var out struct {
			Uncatered []string `json:"uncatered"`
		}
		if err := c.post("/_localaws/api/dineup/airports", map[string]any{"code": args[1], "catered": args[2] == "on"}, &out); err != nil {
			return err
		}
		fmt.Printf("%s catering is %s; no catering at: %s\n", strings.ToUpper(args[1]), args[2], orDash(strings.Join(out.Uncatered, ", ")))
		return nil
	}
	return errors.New(dineupUsage)
}

func (c *client) dineupList() error {
	var out struct {
		Flights   []dineup.FlightView `json:"flights"`
		Uncatered []string            `json:"uncatered"`
	}
	if err := c.get("/_localaws/api/dineup", &out); err != nil {
		return err
	}
	if len(out.Flights) == 0 {
		fmt.Println("no flights yet: the code makes one with POST /flights")
	} else if err := table("FLIGHT\tREFERENCE\tSTATUS\tCATERING\tAIRPORT\tDEPARTS\tOWED\tSEQUENCE\tORDERS", func(w *tabwriter.Writer) {
		for _, f := range out.Flights {
			orders := make([]string, len(f.Orders))
			for i, o := range f.Orders {
				orders[i] = fmt.Sprintf("%d %s %s (%s)", o.ID, o.Status, o.Amount, o.PaidBy)
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", f.ID, orDash(f.ExternalReference), f.Status, f.CateringStatus, orDash(f.DepartureAirport), orDash(f.DepartsAt), f.InvoicedAmount, f.WebhookSequence, orDash(strings.Join(orders, ", ")))
		}
	}); err != nil {
		return err
	}
	fmt.Printf("no catering at: %s\n", orDash(strings.Join(out.Uncatered, ", ")))
	return nil
}
