package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
)

const fragmentUsage = `usage:
  localaws fragment [ls]                           invoices, transactions and ledger entries
  localaws fragment pay <account> <dollars> [--method Wire|ACH|RTP] [--from name] [--memo text]
                        [--invoice <id> --user <party>] [--tag key=value]… [--id <external id>]
      a payment arrives (what a bank integration records); unallocated unless --invoice and --user
  localaws fragment entry <type> [--version n] [--posted iso] key=value…   post a ledger entry
  localaws fragment api <METHOD> <path> [json|@file]   the Billing API without a token, e.g. api GET /invoices/QR-100001`

func (c *client) fragment(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		return c.fragmentList()
	}
	switch args[0] {
	case "pay":
		return c.fragmentPay(args[1:])
	case "entry":
		return c.fragmentEntry(args[1:])
	case "api":
		return c.fragmentAPI(args[1:])
	}
	return errors.New(fragmentUsage)
}

func dollars(cents string) string {
	n, err := strconv.ParseInt(cents, 10, 64)
	if err != nil {
		return cents
	}
	return fmt.Sprintf("%.2f", float64(n)/100)
}

func (c *client) fragmentList() error {
	var s struct {
		Invoices []struct {
			ID, PayinsExpected, PayinsActual, PayoutsExpected, PayoutsActual, NetActual string
			Version                                                                     int64
			Parties                                                                     []struct{ ExternalID, NetRemaining string }
		}
		Transactions []struct {
			ExternalID, Account, Amount, Unallocated, Posted string
			Invoices                                         []string
		}
		LedgerEntries []struct {
			Type, Posted string
			Groups       map[string]string
		}
	}
	if err := c.get("/_localaws/api/fragment", &s); err != nil {
		return err
	}
	if len(s.Invoices)+len(s.Transactions)+len(s.LedgerEntries) == 0 {
		fmt.Println("Fragment is empty: no invoices, transactions or ledger entries")
		return nil
	}
	if err := table("INVOICE\tV\tPAYINS (PAID)\tPAYOUTS (PAID)\tHELD\tPARTIES (STILL OWE)", func(w *tabwriter.Writer) {
		for _, i := range s.Invoices {
			var parties []string
			for _, p := range i.Parties {
				parties = append(parties, p.ExternalID+" "+dollars(p.NetRemaining))
			}
			fmt.Fprintf(w, "%s\t%d\t%s (%s)\t%s (%s)\t%s\t%s\n", i.ID, i.Version, dollars(i.PayinsExpected), dollars(i.PayinsActual),
				dollars(i.PayoutsExpected), dollars(i.PayoutsActual), dollars(i.NetActual), strings.Join(parties, ", "))
		}
	}); err != nil {
		return err
	}
	fmt.Println()
	if err := table("TRANSACTION\tACCOUNT\tAMOUNT\tUNALLOCATED\tINVOICES\tPOSTED", func(w *tabwriter.Writer) {
		for _, t := range s.Transactions {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ExternalID, t.Account, dollars(t.Amount), dollars(t.Unallocated), strings.Join(t.Invoices, ","), t.Posted)
		}
	}); err != nil {
		return err
	}
	if len(s.LedgerEntries) == 0 {
		return nil
	}
	fmt.Println()
	return table("LEDGER ENTRY\tPOSTED\tGROUPS", func(w *tabwriter.Writer) {
		for _, e := range s.LedgerEntries {
			var groups []string
			for k, v := range e.Groups {
				groups = append(groups, k+"="+v)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", e.Type, e.Posted, strings.Join(groups, " "))
		}
	})
}

// flagArgs splits --name value / --name=value flags from positional args.
func flagArgs(args []string, repeated map[string]bool) (map[string]string, map[string][]string, []string, error) {
	single, lists := map[string]string{}, map[string][]string{}
	var rest []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "--") {
			rest = append(rest, args[i])
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(args[i], "--"), "=")
		if !ok {
			if i+1 >= len(args) {
				return nil, nil, nil, fmt.Errorf("--%s needs a value", name)
			}
			i++
			value = args[i]
		}
		if repeated[name] {
			lists[name] = append(lists[name], value)
		} else {
			single[name] = value
		}
	}
	return single, lists, rest, nil
}

func (c *client) fragmentPay(args []string) error {
	flags, lists, rest, err := flagArgs(args, map[string]bool{"tag": true})
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return errors.New(fragmentUsage)
	}
	for name := range flags {
		switch name {
		case "method", "from", "memo", "invoice", "user", "id":
		default:
			return fmt.Errorf("unknown flag --%s\n%s", name, fragmentUsage)
		}
	}
	amount, err := strconv.ParseFloat(rest[1], 64)
	if err != nil || amount <= 0 {
		return fmt.Errorf("amount %q must be a positive number of dollars", rest[1])
	}
	tags := map[string]string{}
	for _, kv := range lists["tag"] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("--tag %q must be key=value", kv)
		}
		tags[k] = v
	}
	var tx map[string]any
	if err := c.post("/_localaws/api/fragment/payins", map[string]any{
		"account": rest[0], "amount": int64(math.Round(amount * 100)), "method": flags["method"], "receivedFrom": flags["from"],
		"memo": flags["memo"], "invoiceId": flags["invoice"], "user": flags["user"], "externalId": flags["id"], "tags": tags,
	}, &tx); err != nil {
		return err
	}
	state := "unallocated (unrecognized)"
	if tx["unallocated_amount"] == "0" {
		state = "allocated to " + flags["invoice"]
	}
	fmt.Printf("%s arrived on %s: %s, %s\n", tx["external_id"], rest[0], rest[1], state)
	return nil
}

func (c *client) fragmentEntry(args []string) error {
	flags, _, rest, err := flagArgs(args, nil)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return errors.New(fragmentUsage)
	}
	req := map[string]any{"type": rest[0], "posted": flags["posted"], "parameters": map[string]any{}}
	if v := flags["version"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("--version %q must be a number", v)
		}
		req["typeVersion"] = n
	}
	for _, kv := range rest[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("parameter %q must be key=value", kv)
		}
		req["parameters"].(map[string]any)[k] = v
	}
	var entry struct {
		Type   string
		Groups map[string]string
		Lines  []string
	}
	if err := c.post("/_localaws/api/fragment/ledger/entries", req, &entry); err != nil {
		return err
	}
	fmt.Printf("posted %s\n  %s\n", entry.Type, strings.Join(entry.Lines, "\n  "))
	return nil
}

func (c *client) fragmentAPI(args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New(fragmentUsage)
	}
	method, path := strings.ToUpper(args[0]), args[1]
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	var body io.Reader
	headers := map[string]string{}
	if len(args) == 3 {
		raw := []byte(args[2])
		if name, ok := strings.CutPrefix(args[2], "@"); ok {
			var err error
			if raw, err = os.ReadFile(name); err != nil {
				return err
			}
		}
		if !json.Valid(raw) {
			return errors.New("the body must be JSON")
		}
		body, headers["Content-Type"] = bytes.NewReader(raw), "application/json"
	}
	var out []byte
	if _, err := c.do(method, "/_localaws/api/fragment/billing"+path, body, headers, &out); err != nil {
		return err
	}
	fmt.Println(prettyJSON(out))
	return nil
}
