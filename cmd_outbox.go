package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/sendgrid"
)

var outboxKinds = []string{outbox.Mail, outbox.Slack, outbox.SMS, outbox.Push, outbox.Webhook}

func isKind(s string) bool {
	for _, k := range outboxKinds {
		if k == s {
			return true
		}
	}
	return false
}

func (c *client) outbox(args []string) error {
	flags, positional := splitFlags(args, "n")
	if len(positional) > 0 && positional[0] == "clear" {
		kind := ""
		if len(positional) > 1 {
			kind = positional[1]
		}
		if _, err := c.do(http.MethodDelete, "/_localaws/api/outbox?kind="+kind, nil, nil, nil); err != nil {
			return err
		}
		fmt.Println("cleared", map[bool]string{true: kind, false: "everything"}[kind != ""])
		return nil
	}
	kind := ""
	if len(positional) > 0 {
		if !isKind(positional[0]) {
			return fmt.Errorf("kind must be one of %s", strings.Join(outboxKinds, ", "))
		}
		kind = positional[0]
	}
	limit := "20"
	if n := flags["n"]; n != "" {
		limit = n
	}
	var items []outbox.Item
	if err := c.get("/_localaws/api/outbox?kind="+kind+"&limit="+limit, &items); err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Println("nothing captured yet")
		return nil
	}
	return table("TIME\tID\tKIND\tFROM\tTO\tSUBJECT", func(w *tabwriter.Writer) {
		for _, it := range items {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", shortTime(it.At), it.ID, it.Kind, truncate(it.From, 28), truncate(strings.Join(it.To, ", "), 36), truncate(it.Subject, 60))
		}
	})
}

func (c *client) show(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: localaws show <id>")
	}
	var it outbox.Item
	if err := c.get("/_localaws/api/outbox/"+args[0], &it); err != nil {
		return err
	}
	fmt.Printf("%s %s  %s\n", it.Kind, it.ID, it.At.Local().Format("Jan 2 15:04:05"))
	fmt.Printf("from:    %s\nto:      %s\nsubject: %s\n", it.From, strings.Join(it.To, ", "), it.Subject)
	keys := make([]string, 0, len(it.Meta))
	for k := range it.Meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if it.Meta[k] != "" {
			fmt.Printf("%-8s %s\n", k+":", it.Meta[k])
		}
	}
	if it.Kind == outbox.Mail {
		var mail sendgrid.Mail
		if json.Unmarshal(it.Payload, &mail) == nil {
			for _, p := range mail.Personalizations {
				if len(p.DynamicTemplateData) > 0 {
					fmt.Println("\n--- template data\n" + prettyJSON(p.DynamicTemplateData))
				}
			}
			for _, part := range mail.Content {
				if part.Type == "text/plain" {
					fmt.Println("\n--- text\n" + part.Value)
				}
			}
			if mail.HTML() != "" {
				fmt.Printf("\n(HTML part on the dashboard: %s/_localaws/#Outbox)\n", c.base)
			}
		}
	}
	fmt.Println("\n--- payload\n" + prettyJSON(it.Payload))
	return nil
}
