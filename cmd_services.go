package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/server"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

func (c *client) webhook(args []string) error {
	if len(args) > 0 && args[0] == "ls" {
		return c.webhookList(args[1:])
	}
	if len(args) > 0 && args[0] == "run" {
		return c.webhookRun(args[1:])
	}
	flags, positional := splitFlags(args, "body")
	if len(positional) == 0 {
		return fmt.Errorf("usage: localaws webhook <%s> [event] [ref] [--body @file] | ls [provider] | run <provider> <action> [field=value…]", strings.Join(webhooks.Providers, "|"))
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
	printWebhookResult(req.Provider, res)
	return nil
}

// printWebhookResult shows where a webhook went, the answer, and how to see
// the invocation it started.
func printWebhookResult(provider string, res webhooks.Result) {
	to := res.Function
	if to == "" {
		to = res.Target
	}
	fmt.Printf("%s %s → %s answered %d\n", provider, res.Event, to, res.Status)
	if strings.TrimSpace(res.Response) != "" {
		fmt.Println(prettyJSON([]byte(res.Response)))
	}
	switch {
	case res.Invocation != "":
		fmt.Println("see the invocation with `localaws logs " + res.Invocation + "`")
	case res.Function != "":
		fmt.Println("see the invocation with `localaws logs " + res.Function + "`")
	}
}

// webhookList prints each configured provider's actions and their fields.
func (c *client) webhookList(args []string) error {
	var catalog []webhooks.ProviderEvents
	if err := c.get("/_localaws/api/events", &catalog); err != nil {
		return err
	}
	if len(catalog) == 0 {
		fmt.Println("localaws.json configures no webhooks")
		return nil
	}
	for _, p := range catalog {
		if len(args) > 0 && p.Provider != args[0] {
			continue
		}
		fmt.Printf("%s → %s\n", p.Provider, orDash(p.Target))
		if p.Error != "" {
			fmt.Printf("  (cannot send: %s)\n", p.Error)
		}
		for _, a := range p.Actions {
			fmt.Printf("  %-14s %s\n", a.Name, a.Label)
			for _, f := range a.Fields {
				choices := ""
				if len(f.Options) > 0 && len(f.Options) <= 12 {
					values := make([]string, len(f.Options))
					for i, o := range f.Options {
						values[i] = orDash(o.Value)
					}
					choices = " [" + strings.Join(values, "|") + "]"
				}
				value := ""
				if f.Value != "" {
					value = " =" + f.Value
				}
				fmt.Printf("      %s%s%s\n", f.Name, value, choices)
			}
		}
	}
	fmt.Println("run one with `localaws webhook run <provider> <action> field=value…` (unset fields take the value shown)")
	return nil
}

// webhookRun runs one action; fields not given take the form's defaults.
func (c *client) webhookRun(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: localaws webhook run <provider> <action> [field=value…]  (see `localaws webhook ls`)")
	}
	var catalog []webhooks.ProviderEvents
	if err := c.get("/_localaws/api/events", &catalog); err != nil {
		return err
	}
	req := webhooks.ActRequest{Provider: args[0], Action: args[1], Fields: webhooks.FormDefaults(catalog, args[0], args[1])}
	for _, kv := range args[2:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("%q is not field=value", kv)
		}
		if strings.HasPrefix(v, "@") {
			raw, err := readPayload(v)
			if err != nil {
				return err
			}
			v = string(raw)
		}
		req.Fields[k] = v
	}
	var res webhooks.ActResult
	if err := c.post("/_localaws/api/events/send", req, &res); err != nil {
		return err
	}
	fmt.Println(res.Summary)
	for _, r := range res.Results {
		printWebhookResult(req.Provider, r)
	}
	if res.Object != nil {
		raw, _ := json.Marshal(res.Object)
		fmt.Println(prettyJSON(raw))
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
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
		return errors.New("usage: localaws hooks ls | respond <name> <status> [json-body]  (status 0: back to the configured answer)")
	}
	status, err := strconv.Atoi(args[2])
	if err != nil || hooks.CheckStatus(status) != nil {
		return fmt.Errorf("status must be an HTTP status from 200 to 599, or 0 for the configured answer, not %q", args[2])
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

const hubspotUsage = `usage: localaws hubspot ls [type [search]] | show <type> <id> | links <type> <id> | schema
       localaws hubspot new <type> [id] [key=value…]        create, checked like HubSpot's API
       localaws hubspot set <type> <id> key=value…          update; key= clears a property
       localaws hubspot archive <type> <id>
       localaws hubspot associate <type> <id> <to-type> <to-id> [association type…]   an id or a label; none: the unlabelled one
       localaws hubspot unassociate <type> <id> <to-type> <to-id> [association type…] none: the whole association
       localaws hubspot put <type> <id> key=value…          seed: create or update, unchecked
       localaws hubspot sync [status] | import | export     HubSpot ↔ the database's mirror tables`

func (c *client) hubspot(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		return c.hubspotList(args)
	}
	objectPath := func(typ, id string) string {
		return "/_localaws/api/hubspot/objects/" + url.PathEscape(typ) + "/" + url.PathEscape(id)
	}
	jsonHeader := map[string]string{"Content-Type": "application/json"}
	switch {
	case args[0] == "sync":
		return c.hubspotSync(args[1:])
	case args[0] == "show" && len(args) == 3:
		var raw []byte
		if _, err := c.do("GET", objectPath(args[1], args[2]), nil, nil, &raw); err != nil {
			return err
		}
		fmt.Println(prettyJSON(raw))
		return nil
	case args[0] == "schema" && len(args) == 1:
		var raw []byte
		if _, err := c.do("GET", "/_localaws/api/hubspot/schema", nil, nil, &raw); err != nil {
			return err
		}
		fmt.Println(prettyJSON(raw))
		return nil
	case args[0] == "links" && len(args) == 3:
		var links []hubspot.Link
		if err := c.get(objectPath(args[1], args[2])+"/associations", &links); err != nil {
			return err
		}
		return printLinks(links)
	case args[0] == "put" && len(args) >= 4:
		props, err := keyValues(args[3:])
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(props)
		var out hubspot.Object
		if _, err := c.do("PUT", objectPath(args[1], args[2]), bytes.NewReader(raw), jsonHeader, &out); err != nil {
			return err
		}
		fmt.Printf("%s %s: %s\n", out.Type, out.ID, summarizeProps(out.Properties))
		return nil
	case args[0] == "new" && len(args) >= 2:
		rest, id := args[2:], ""
		if len(rest) > 0 && !strings.Contains(rest[0], "=") {
			id, rest = rest[0], rest[1:]
		}
		props, err := keyValues(rest)
		if err != nil {
			return err
		}
		var out hubspot.Object
		if err := c.post("/_localaws/api/hubspot/objects", map[string]any{"type": args[1], "id": id, "properties": props}, &out); err != nil {
			return err
		}
		fmt.Printf("created %s %s: %s\n", out.Type, out.ID, summarizeProps(out.Properties))
		return nil
	case args[0] == "set" && len(args) >= 4:
		props, err := keyValues(args[3:])
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(map[string]any{"properties": props})
		var out hubspot.Object
		if _, err := c.do("PATCH", objectPath(args[1], args[2]), bytes.NewReader(raw), jsonHeader, &out); err != nil {
			return err
		}
		var cleared []string
		for k, v := range props {
			if v == "" {
				cleared = append(cleared, k)
			}
		}
		sort.Strings(cleared)
		line := fmt.Sprintf("updated %s %s: %s", out.Type, out.ID, summarizeProps(out.Properties))
		if len(cleared) > 0 {
			line += " (cleared " + strings.Join(cleared, ", ") + ")"
		}
		fmt.Println(line)
		return nil
	case args[0] == "archive" && len(args) == 3:
		var out hubspot.Object
		if _, err := c.do("DELETE", objectPath(args[1], args[2]), nil, nil, &out); err != nil {
			return err
		}
		fmt.Printf("archived %s %s, and its associations\n", out.Type, out.ID)
		return nil
	case (args[0] == "associate" || args[0] == "unassociate") && len(args) >= 5:
		req := map[string]any{"fromType": args[1], "fromId": args[2], "toType": args[3], "toId": args[4], "types": args[5:]}
		path := "/_localaws/api/hubspot/associations"
		if args[0] == "unassociate" {
			path += "/remove"
		}
		var links []hubspot.Link
		if err := c.post(path, req, &links); err != nil {
			return err
		}
		for _, l := range links {
			// The server names the type in full ("company" → "companies").
			if l.ID == args[4] {
				fmt.Printf("%s %s → %s %s: %s\n", args[1], args[2], l.Type, l.ID, linkTypes(l.Types))
				return nil
			}
		}
		fmt.Printf("%s %s and %s %s are no longer associated\n", args[1], args[2], args[3], args[4])
		return nil
	}
	return errors.New(hubspotUsage)
}

func (c *client) hubspotList(args []string) error {
	if len(args) <= 1 {
		s, err := c.status()
		if err != nil {
			return err
		}
		if len(s.HubSpotTypes) == 0 {
			fmt.Println("the local HubSpot is empty; create a record with `localaws hubspot new deals dealname=…`")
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
	if len(args) > 3 {
		return errors.New(hubspotUsage)
	}
	q := url.Values{"type": {args[1]}}
	if len(args) == 3 {
		q.Set("q", args[2])
	}
	var objects []hubspot.Object
	if err := c.get("/_localaws/api/hubspot/objects?"+q.Encode(), &objects); err != nil {
		return err
	}
	return table("ID\tUPDATED\tPROPERTIES", func(w *tabwriter.Writer) {
		for _, o := range objects {
			props := summarizeProps(o.Properties)
			if o.Archived {
				props = "(archived) " + props
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", o.ID, shortTime(o.UpdatedAt), truncate(props, 100))
		}
	})
}

// keyValues reads key=value arguments; key= is an empty value.
func keyValues(args []string) (map[string]any, error) {
	props := map[string]any{}
	for _, kv := range args {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%q is not key=value", kv)
		}
		props[k] = v
	}
	return props, nil
}

func printLinks(links []hubspot.Link) error {
	if len(links) == 0 {
		fmt.Println("no associations")
		return nil
	}
	return table("TYPE\tID\tNAME\tASSOCIATION TYPES (this way / back)", func(w *tabwriter.Writer) {
		for _, l := range links {
			name := l.Name
			if !l.Exists {
				name = "(not in the local HubSpot)"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", l.Type, l.ID, truncate(name, 40), linkTypes(l.Types))
		}
	})
}

// linkTypes shows each type as "id label", with its inverse after a slash.
func linkTypes(types []hubspot.LinkType) string {
	parts := make([]string, 0, len(types))
	for _, t := range types {
		part := strconv.Itoa(t.TypeID)
		if t.Label != "" {
			part += " " + t.Label
		} else if t.Default {
			part += " (unlabelled)"
		}
		if t.InverseTypeID != 0 {
			part += fmt.Sprintf(" / %d", t.InverseTypeID)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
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
	if !errors.Is(err, errNotRunning) {
		return err
	}
	if err := server.ResetOffline(local, component); err != nil {
		return err
	}
	fmt.Printf("reset %s (localaws was not running; removed its saved state)\n", component)
	return nil
}
