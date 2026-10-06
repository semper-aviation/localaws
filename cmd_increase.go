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

const increaseUsage = `usage:
  localaws increase [ls]                           accounts with balances, and transfers
  localaws increase arrive <account id> <dollars> [--rail wire|ach|rtp] [--from name]
      money arrives at the account (an inbound transfer to one of its account numbers)
  localaws increase fund <account id> <dollars>   add (or, negative, remove) sample funds
  localaws increase settle|return <ach transfer id>    an ACH transfer settles, or comes back
  localaws increase complete <rtp transfer id> | submit <wire transfer id>
  localaws increase api <METHOD> <path> [json|@file]   Increase's API without a key, e.g. api GET /accounts`

func (c *client) increase(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		return c.increaseList()
	}
	switch args[0] {
	case "arrive":
		flags, _, rest, err := flagArgs(args[1:], nil)
		if err != nil {
			return err
		}
		if len(rest) != 2 {
			return errors.New(increaseUsage)
		}
		cents, err := dollarsToCents(rest[1], false)
		if err != nil {
			return err
		}
		var out struct {
			Transfer map[string]any `json:"transfer"`
		}
		if err := c.post("/_localaws/api/increase/inbound", map[string]any{"accountId": rest[0], "amount": cents, "method": flags["rail"], "sender": flags["from"]}, &out); err != nil {
			return err
		}
		fmt.Printf("%s %v on %s: %s\n", out.Transfer["id"], out.Transfer["status"], rest[0], rest[1])
		return nil
	case "fund":
		if len(args) != 3 {
			return errors.New(increaseUsage)
		}
		cents, err := dollarsToCents(args[2], true)
		if err != nil {
			return err
		}
		if err := c.post("/_localaws/api/increase/fund", map[string]any{"accountId": args[1], "amount": cents}, nil); err != nil {
			return err
		}
		fmt.Printf("%s: %s added\n", args[1], args[2])
		return nil
	case "settle", "return", "complete", "submit":
		if len(args) != 2 {
			return errors.New(increaseUsage)
		}
		resource := map[string]string{"settle": "ach_transfers", "return": "ach_transfers", "complete": "real_time_payments_transfers", "submit": "wire_transfers"}[args[0]]
		var out map[string]any
		if err := c.post("/_localaws/api/increase/api/simulations/"+resource+"/"+args[1]+"/"+args[0], map[string]any{}, &out); err != nil {
			return err
		}
		fmt.Printf("%s is %v\n", args[1], out["status"])
		return nil
	case "api":
		return c.increaseAPI(args[1:])
	}
	return errors.New(increaseUsage)
}

func dollarsToCents(s string, allowNegative bool) (int64, error) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v == 0 || (v < 0 && !allowNegative) {
		return 0, fmt.Errorf("amount %q must be a %snumber of dollars", s, map[bool]string{true: "non-zero ", false: "positive "}[allowNegative])
	}
	return int64(math.Round(v * 100)), nil
}

func (c *client) increaseList() error {
	var s struct {
		Accounts []struct {
			ID, Name       string
			CurrentBalance int64 `json:"currentBalance"`
			Available      int64 `json:"availableBalance"`
		}
		Transfers []struct {
			ID, Type, Status, Counterparty, CreatedAt string
			Amount                                    int64
		}
	}
	if err := c.get("/_localaws/api/increase", &s); err != nil {
		return err
	}
	if len(s.Accounts)+len(s.Transfers) == 0 {
		fmt.Println("Increase is empty: no accounts or transfers")
		return nil
	}
	if err := table("ACCOUNT\tNAME\tCURRENT\tAVAILABLE", func(w *tabwriter.Writer) {
		for _, a := range s.Accounts {
			fmt.Fprintf(w, "%s\t%s\t%.2f\t%.2f\n", a.ID, a.Name, float64(a.CurrentBalance)/100, float64(a.Available)/100)
		}
	}); err != nil {
		return err
	}
	if len(s.Transfers) == 0 {
		return nil
	}
	fmt.Println()
	return table("TRANSFER\tSTATUS\tAMOUNT\tTO / FROM\tCREATED", func(w *tabwriter.Writer) {
		for _, t := range s.Transfers {
			fmt.Fprintf(w, "%s\t%s\t%.2f\t%s\t%s\n", t.ID, t.Status, float64(t.Amount)/100, t.Counterparty, t.CreatedAt)
		}
	})
}

func (c *client) increaseAPI(args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New(increaseUsage)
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
	if _, err := c.do(method, "/_localaws/api/increase/api"+path, body, headers, &out); err != nil {
		return err
	}
	fmt.Println(prettyJSON(out))
	return nil
}
