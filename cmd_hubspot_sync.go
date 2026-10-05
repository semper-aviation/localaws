package main

import (
	"errors"
	"fmt"
	"sort"
	"text/tabwriter"

	"github.com/semper-aviation/localaws/internal/stacksync"
)

const hubspotSyncUsage = "usage: localaws hubspot sync [status [-n 20]] | import | export"

// hubspotSync is `localaws hubspot sync`: the HubSpot ↔ database sync.
func (c *client) hubspotSync(args []string) error {
	if len(args) == 0 || args[0] == "status" {
		limit := 20
		if len(args) > 0 {
			flags, _ := splitFlags(args[1:], "n")
			if n, ok := flags["n"]; ok {
				if _, err := fmt.Sscan(n, &limit); err != nil {
					return errors.New(hubspotSyncUsage)
				}
			}
		}
		var st stacksync.Status
		if err := c.get(fmt.Sprintf("/_localaws/api/hubspot/sync?limit=%d", limit), &st); err != nil {
			return err
		}
		printSyncStatus(st)
		return nil
	}
	switch args[0] {
	case "import":
		var out struct {
			Imported stacksync.Imported `json:"imported"`
		}
		if err := c.post("/_localaws/api/hubspot/sync/import", map[string]any{}, &out); err != nil {
			return err
		}
		tables := make([]string, 0, len(out.Imported))
		for t := range out.Imported {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		if len(tables) == 0 {
			fmt.Println("no rows with a HubSpot id to import")
		}
		for _, t := range tables {
			fmt.Printf("%s: %d row(s) loaded into the local HubSpot\n", t, out.Imported[t])
		}
		return nil
	case "export":
		var out struct {
			Queued int `json:"queued"`
		}
		if err := c.post("/_localaws/api/hubspot/sync/export", map[string]any{}, &out); err != nil {
			return err
		}
		fmt.Printf("%d object(s) and association(s) queued for the database; `localaws hubspot sync` shows progress\n", out.Queued)
		return nil
	}
	return errors.New(hubspotSyncUsage)
}

func printSyncStatus(st stacksync.Status) {
	if !st.Enabled {
		fmt.Printf("the HubSpot sync is off: %s\n", st.Reason)
		return
	}
	state := "connected"
	if !st.Connected {
		state = "not connected"
		if st.LastError != "" {
			state += " (" + st.LastError + ")"
		}
	}
	fmt.Printf("HubSpot sync: %s · change log %s · polled every %dms · %d HubSpot change(s) waiting for the database\n", state, orDash(st.ChangeLog), st.PollIntervalMs, st.Queued)
	if st.ChangeLogIssue != "" {
		fmt.Printf("database changes are not sent to HubSpot: %s\n", st.ChangeLogIssue)
	}
	if st.Discover != "" {
		fmt.Printf("tables found by the prefix %s (WHY says what was decided)\n", st.Discover)
	}
	fmt.Println()
	_ = table("TABLE\tKIND\tHUBSPOT\tDIRECTION\tWHY", func(w *tabwriter.Writer) {
		for _, t := range st.Tables {
			why := t.Reason
			if t.Problem != "" {
				why = "problem: " + t.Problem
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.Table, t.Kind, t.ObjectType, t.Direction, why)
		}
	})
	if len(st.Failing) > 0 {
		fmt.Println("\nfailing (retried):")
		_ = table("DIRECTION\tKEY\tATTEMPTS\tNEXT\tERROR", func(w *tabwriter.Writer) {
			for _, f := range st.Failing {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", f.Direction, f.Key, f.Attempts, shortTime(f.NextRetry), truncate(f.Error, 100))
			}
		})
	}
	if len(st.Recent) > 0 {
		fmt.Println("\nrecent:")
		_ = table("TIME\tDIRECTION\tTABLE\tACTION\tOBJECT\tERROR", func(w *tabwriter.Writer) {
			for _, op := range st.Recent {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", shortTime(op.Time), op.Direction, op.Table, op.Action, op.Object, truncate(op.Error, 80))
			}
		})
	}
}
