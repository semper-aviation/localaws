package main

import (
	"errors"
	"fmt"
	"net/url"
	"text/tabwriter"

	"github.com/semper-aviation/localaws/internal/config"
)

func (c *client) sqs(local *config.Local, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: localaws sqs ls|send|peek|purge|redrive")
	}
	switch args[0] {
	case "ls":
		s, err := c.status()
		if err != nil {
			return err
		}
		return table("QUEUE\tVISIBLE\tIN FLIGHT\tDELAYED\tDEAD-LETTER QUEUE", func(w *tabwriter.Writer) {
			for _, q := range s.Queues {
				fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\n", q.Name, q.Visible, q.InFlight, q.Delayed, q.DLQ)
			}
		})
	case "send":
		flags, positional := splitFlags(args[1:], "group", "dedup")
		if len(positional) < 1 {
			return errors.New("usage: localaws sqs send <queue> [json|@file] [--group id] [--dedup id]")
		}
		body := []byte("{}")
		if len(positional) > 1 {
			var err error
			if body, err = readPayload(positional[1]); err != nil {
				return err
			}
		}
		var out struct {
			MessageID string `json:"messageId"`
		}
		err := c.post("/_localaws/api/sqs/send", map[string]string{"queue": positional[0], "body": string(body), "groupId": flags["group"], "dedupId": flags["dedup"]}, &out)
		if err != nil {
			return err
		}
		fmt.Println("sent", out.MessageID)
		return nil
	case "peek":
		if len(args) != 2 {
			return errors.New("usage: localaws sqs peek <queue>")
		}
		var raw []byte
		if _, err := c.do("GET", "/_localaws/api/sqs/peek?queue="+url.QueryEscape(args[1]), nil, nil, &raw); err != nil {
			return err
		}
		fmt.Println(prettyJSON(raw))
		return nil
	case "purge", "redrive":
		if len(args) != 2 {
			return fmt.Errorf("usage: localaws sqs %s <queue>", args[0])
		}
		var out []byte
		if err := c.post("/_localaws/api/sqs/"+args[0], map[string]string{"queue": args[1]}, &out); err != nil {
			return err
		}
		fmt.Println(prettyJSON(out))
		return nil
	}
	return fmt.Errorf("unknown sqs command %q", args[0])
}
