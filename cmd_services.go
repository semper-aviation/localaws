package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

func (c *client) webhook(args []string) error {
	flags, positional := splitFlags(args, "body")
	if len(positional) == 0 {
		return fmt.Errorf("usage: localaws webhook <%s> [event] [ref] [--body @file]", strings.Join(webhooks.Providers, "|"))
	}
	req := webhooks.Request{Provider: positional[0]}
	if len(positional) > 1 {
		req.Event = positional[1]
	}
	if len(positional) > 2 {
		req.Ref = positional[2]
	}
	if b := flags["body"]; b != "" {
		raw, err := readPayload(b)
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return errors.New("--body must be JSON")
		}
		req.Body = raw
	}
	var res webhooks.Result
	if err := c.post("/_localaws/api/webhooks/send", req, &res); err != nil {
		return err
	}
	fmt.Printf("%s %s → %s answered %d\n", req.Provider, res.Event, res.Function, res.Status)
	if strings.TrimSpace(res.Response) != "" {
		fmt.Println(prettyJSON([]byte(res.Response)))
	}
	fmt.Println("see the invocation with `localaws logs " + res.Function + "`")
	return nil
}

func (c *client) hooks(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		s, err := c.status()
		if err != nil {
			return err
		}
		if len(s.Hooks) == 0 {
			fmt.Println("no hooks called yet; every /_hooks/<name>/… answers 200 until told otherwise")
			return nil
		}
		return table("HOOK\tANSWERS", func(w *tabwriter.Writer) {
			for _, h := range s.Hooks {
				fmt.Fprintf(w, "%s\t%d\n", h.Name, h.Status)
			}
		})
	}
	if args[0] != "respond" || len(args) < 3 {
		return errors.New("usage: localaws hooks ls | respond <name> <status> [json-body]")
	}
	status, err := strconv.Atoi(args[2])
	if err != nil {
		return fmt.Errorf("status must be a number: %w", err)
	}
	req := map[string]any{"name": args[1], "status": status}
	if len(args) > 3 {
		if !json.Valid([]byte(args[3])) {
			return errors.New("body must be JSON")
		}
		req["body"] = json.RawMessage(args[3])
	}
	if err := c.post("/_localaws/api/hooks/respond", req, nil); err != nil {
		return err
	}
	fmt.Printf("%s now answers %d\n", args[1], status)
	return nil
}

func (c *client) hubspot(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		typ := "deals"
		if len(args) > 1 {
			typ = args[1]
		}
		if len(args) <= 1 {
			s, err := c.status()
			if err != nil {
				return err
			}
			if len(s.HubSpotTypes) == 0 {
				fmt.Println("the local HubSpot is empty")
				return nil
			}
			return table("TYPE\tOBJECTS", func(w *tabwriter.Writer) {
				types := make([]string, 0, len(s.HubSpotTypes))
				for t := range s.HubSpotTypes {
					types = append(types, t)
				}
				sort.Strings(types)
				for _, t := range types {
					fmt.Fprintf(w, "%s\t%d\n", t, s.HubSpotTypes[t])
				}
			})
		}
		var objects []hubspot.Object
		if err := c.get("/_localaws/api/hubspot/objects?type="+typ, &objects); err != nil {
			return err
		}
		return table("ID\tUPDATED\tPROPERTIES", func(w *tabwriter.Writer) {
			for _, o := range objects {
				fmt.Fprintf(w, "%s\t%s\t%s\n", o.ID, shortTime(o.UpdatedAt), truncate(summarizeProps(o.Properties), 100))
			}
		})
	}
	switch args[0] {
	case "show":
		if len(args) != 3 {
			return errors.New("usage: localaws hubspot show <type> <id>")
		}
		var raw []byte
		if _, err := c.do("GET", "/_localaws/api/hubspot/objects/"+args[1]+"/"+args[2], nil, nil, &raw); err != nil {
			return err
		}
		fmt.Println(prettyJSON(raw))
		return nil
	case "put":
		if len(args) < 4 {
			return errors.New("usage: localaws hubspot put <type> <id> key=value…")
		}
		props := map[string]any{}
		for _, kv := range args[3:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("%q is not key=value", kv)
			}
			props[k] = v
		}
		raw, _ := json.Marshal(props)
		var out hubspot.Object
		if _, err := c.do("PUT", "/_localaws/api/hubspot/objects/"+args[1]+"/"+args[2], strings.NewReader(string(raw)), map[string]string{"Content-Type": "application/json"}, &out); err != nil {
			return err
		}
		fmt.Printf("%s %s: %s\n", out.Type, out.ID, summarizeProps(out.Properties))
		return nil
	}
	return errors.New("usage: localaws hubspot ls [type] | show <type> <id> | put <type> <id> key=value…")
}

// summarizeProps shows the properties people look for first.
func summarizeProps(props map[string]string) string {
	var parts []string
	for _, k := range []string{"dealname", "dealstage", "name", "email", "firstname", "lastname", "hs_email_subject", "amount"} {
		if v := props[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	if len(parts) == 0 {
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(parts) == 4 {
				break
			}
			parts = append(parts, k+"="+props[k])
		}
	}
	return strings.Join(parts, " ")
}

func (c *client) stripe(args []string) error {
	if len(args) > 0 && args[0] == "next" {
		return c.stripeNext(args[1:])
	}
	if len(args) > 0 && args[0] != "ls" {
		return errors.New("usage: localaws stripe ls | next [outcome] (capture or cancel through Stripe's API, or send events with `localaws webhook stripe`)")
	}
	var intents []map[string]any
	if err := c.get("/_localaws/api/stripe/intents", &intents); err != nil {
		return err
	}
	return table("ID\tAMOUNT\tSTATUS\tCAPTURE\tCREATED\tDESCRIPTION", func(w *tabwriter.Writer) {
		for _, in := range intents {
			amount, _ := in["amount"].(float64)
			created, _ := in["created"].(float64)
			desc, _ := in["description"].(string)
			fmt.Fprintf(w, "%v\t%.2f %v\t%v\t%v\t%s\t%s\n", in["id"], amount/100, strings.ToUpper(fmt.Sprint(in["currency"])), in["status"], in["capture_method"], shortTime(time.Unix(int64(created), 0)), truncate(desc, 50))
		}
	})
}

// stripeNext shows or sets the outcome of the next confirmation, which the
// server checks against stripe.Outcomes.
func (c *client) stripeNext(args []string) error {
	var out struct {
		Outcome *string `json:"outcome"`
	}
	switch len(args) {
	case 0:
		if err := c.get("/_localaws/api/stripe/next", &out); err != nil {
			return err
		}
	case 1:
		if err := c.post("/_localaws/api/stripe/next", map[string]string{"outcome": args[0]}, &out); err != nil {
			return err
		}
	default:
		return errors.New("usage: localaws stripe next [outcome]")
	}
	if out.Outcome == nil {
		fmt.Println("no outcome set: each confirmation token decides its own")
		return nil
	}
	fmt.Printf("the next confirmation will be %s, whatever its token; after that tokens decide again\n", *out.Outcome)
	return nil
}

func (c *client) replay(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		s, err := c.status()
		if err != nil {
			return err
		}
		if len(s.Replay) == 0 {
			fmt.Println("no partner APIs are recorded: none of the replay variables in localaws.json are set in the env files")
			return nil
		}
		return table("VARIABLE\tMODE\tRECORDINGS\tUPSTREAM\tFAILING", func(w *tabwriter.Writer) {
			for _, r := range s.Replay {
				failing := "-"
				if f, ok := r["failing"].(map[string]any); ok {
					failing = fmt.Sprintf("%v ×%v", f["status"], f["remaining"])
				}
				fmt.Fprintf(w, "%v\t%v\t%v\t%v\t%s\n", r["var"], r["mode"], r["recordings"], r["upstream"], failing)
			}
		})
	}
	switch {
	case args[0] == "mode" && len(args) == 3:
		return c.post("/_localaws/api/replay/mode", map[string]string{"var": args[1], "mode": args[2]}, nil)
	case args[0] == "clear" && len(args) == 2:
		return c.post("/_localaws/api/replay/clear", map[string]string{"var": args[1]}, nil)
	case args[0] == "fail" && (len(args) == 3 || len(args) == 4):
		status := 0
		if args[2] != "off" {
			n, err := strconv.Atoi(args[2])
			if err != nil {
				return fmt.Errorf("status must be a number or off")
			}
			status = n
		}
		count := 1
		if len(args) == 4 {
			n, err := strconv.Atoi(args[3])
			if err != nil || n < 1 {
				return fmt.Errorf("count must be a positive number")
			}
			count = n
		}
		return c.post("/_localaws/api/replay/fail", map[string]any{"var": args[1], "status": status, "count": count}, nil)
	}
	return errors.New("usage: localaws replay ls | mode <VAR|all> <auto|replay|record|passthrough> | clear <VAR|all> | fail <VAR> <status|off> [count]")
}

// reset clears saved state through the server, or deletes the files when
// it is not running.
func (c *client) reset(local *config.Local, args []string) error {
	component := "all"
	if len(args) > 0 {
		component = args[0]
	}
	var out struct {
		Components []string `json:"components"`
	}
	err := c.post("/_localaws/api/reset", map[string]string{"component": component}, &out)
	if err == nil {
		fmt.Printf("reset %s\n", component)
		return nil
	}
	if !strings.Contains(err.Error(), "is not running") {
		return err
	}
	dir := filepath.Join(local.DataDir, "state")
	if component == "all" {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Join(local.DataDir, "replay"))
	} else if err := os.Remove(filepath.Join(dir, component+".json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	fmt.Printf("reset %s (localaws was not running; removed its saved state)\n", component)
	return nil
}
