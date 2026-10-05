package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/semper-aviation/localaws/internal/scenarios"
)

const scenarioUsage = "usage: localaws scenario ls | show <name> | run <name> [key=value]... [--dry-run] [--json] | runs [name]"

// scenarioInfo is a scenario as /api/scenarios describes it.
type scenarioInfo struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Params      []struct {
		Name         string             `json:"name"`
		Label        string             `json:"label"`
		Default      string             `json:"default"`
		Required     bool               `json:"required"`
		Choices      []scenarios.Choice `json:"choices"`
		HasQuery     bool               `json:"hasQuery"`
		ChoicesError string             `json:"choicesError"`
	} `json:"params"`
	Steps []struct {
		Index int    `json:"index"`
		Title string `json:"title"`
	} `json:"steps"`
}

// scenarioPoll is how often `scenario run` reads the run's progress.
var scenarioPoll = 300 * time.Millisecond

func (c *client) scenario(args []string) error {
	if len(args) == 0 {
		return errors.New(scenarioUsage)
	}
	switch args[0] {
	case "ls":
		var list []scenarioInfo
		if err := c.get("/_localaws/api/scenarios", &list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("no scenarios: add them to localaws.json's scenarios section")
			return nil
		}
		return table("SCENARIO\tPARAMETERS\tSTEPS\tTITLE", func(w *tabwriter.Writer) {
			for _, s := range list {
				var params []string
				for _, p := range s.Params {
					switch {
					case p.Required:
						params = append(params, p.Name+"*")
					case p.Default != "":
						params = append(params, p.Name+"="+p.Default)
					default:
						params = append(params, p.Name)
					}
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", s.Name, orNone(strings.Join(params, " ")), len(s.Steps), s.Title)
			}
		})
	case "show":
		if len(args) != 2 {
			return errors.New("usage: localaws scenario show <name>")
		}
		var s scenarioInfo
		if err := c.get("/_localaws/api/scenarios/"+url.PathEscape(args[1]), &s); err != nil {
			return err
		}
		printScenario(os.Stdout, s)
		return nil
	case "run":
		flags, positional := splitFlags(args[1:])
		if len(positional) < 1 {
			return errors.New("usage: localaws scenario run <name> [key=value]... [--dry-run] [--json]")
		}
		params := map[string]string{}
		for _, kv := range positional[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("parameters are key=value, not %q", kv)
			}
			params[k] = v
		}
		return c.runScenario(positional[0], params, flags["dry-run"] == "true", flags["json"] == "true", os.Stdout)
	case "runs":
		path := "/_localaws/api/scenarios/runs?limit=20"
		if len(args) > 1 {
			path += "&scenario=" + url.QueryEscape(args[1])
		}
		var runs []scenarios.Run
		if err := c.get(path, &runs); err != nil {
			return err
		}
		return table("STARTED\tRUN\tSCENARIO\tSTATUS\tERROR", func(w *tabwriter.Writer) {
			for _, r := range runs {
				status := r.Status
				if r.DryRun {
					status += " (dry run)"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", shortTime(r.StartedAt), r.ID, r.Scenario, status, truncate(r.Error, 70))
			}
		})
	}
	return fmt.Errorf("unknown scenario command %q\n%s", args[0], scenarioUsage)
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printScenario(w io.Writer, s scenarioInfo) {
	if s.Title != "" {
		fmt.Fprintln(w, s.Name+" — "+s.Title)
	} else {
		fmt.Fprintln(w, s.Name)
	}
	if s.Description != "" {
		fmt.Fprintln(w, s.Description)
	}
	if len(s.Params) > 0 {
		fmt.Fprintln(w, "\nParameters")
	}
	for _, p := range s.Params {
		line := "  " + p.Name
		if p.Label != "" {
			line += " (" + p.Label + ")"
		}
		if p.Required {
			line += ", required"
		}
		if p.Default != "" {
			line += ", default " + p.Default
		}
		fmt.Fprintln(w, line)
		for _, c := range p.Choices {
			fmt.Fprintln(w, "      "+strings.TrimRight(c.Value+"  "+c.Label, " "))
		}
		if p.ChoicesError != "" {
			fmt.Fprintln(w, "      (choices query failed: "+p.ChoicesError+")")
		}
	}
	fmt.Fprintln(w, "\nSteps")
	for _, step := range s.Steps {
		fmt.Fprintf(w, "  %d  %s\n", step.Index, step.Title)
	}
}

// runScenario starts a run and follows it, printing each step as it ends.
// Interrupting cancels the run on the server.
func (c *client) runScenario(name string, params map[string]string, dryRun, asJSON bool, out io.Writer) error {
	var run scenarios.Run
	body := map[string]any{"params": params, "dryRun": dryRun}
	if err := c.post("/_localaws/api/scenarios/"+url.PathEscape(name)+"/run", body, &run); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	printed := 0
	for {
		if !asJSON {
			for printed < len(run.Steps) && finalStep(run.Steps[printed].Status) {
				printStep(out, run.Steps[printed])
				printed++
			}
		}
		if run.Status != scenarios.StatusRunning {
			break
		}
		select {
		case <-ctx.Done():
			stop()
			if err := c.post("/_localaws/api/scenarios/runs/"+run.ID+"/cancel", map[string]any{}, &run); err != nil {
				return err
			}
			// Let the step in progress stop, so the report is final.
			time.Sleep(scenarioPoll)
		case <-time.After(scenarioPoll):
		}
		if err := c.getRun(run.ID, &run); err != nil {
			return err
		}
	}
	if asJSON {
		raw, _ := json.MarshalIndent(run, "", "  ")
		fmt.Fprintln(out, string(raw))
	} else if len(run.Invocations) > 0 {
		fmt.Fprintln(out, "Invocations (localaws logs <request-id>)")
		for _, inv := range run.Invocations {
			by := ""
			if inv.Step >= 0 {
				by = fmt.Sprintf("step %d", inv.Step)
			}
			fmt.Fprintf(out, "  %s  %-8s %-7s %s  %s\n", inv.ID, by, inv.Status, inv.Function, inv.Source)
		}
	}
	label := "scenario " + run.Scenario
	if run.DryRun {
		label += " (dry run)"
	}
	if run.Status != scenarios.StatusSucceeded {
		return fmt.Errorf("%s %s: %s", label, run.Status, run.Error)
	}
	if !asJSON {
		fmt.Fprintln(out, label, "succeeded")
	}
	return nil
}

// getRun reads a run keeping numbers as written (125.50, not 125.5).
func (c *client) getRun(id string, run *scenarios.Run) error {
	var raw []byte
	if err := c.get("/_localaws/api/scenarios/runs/"+url.PathEscape(id), &raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(run)
}

func finalStep(status string) bool {
	return status != scenarios.StepPending && status != scenarios.StepRunning
}

func printStep(w io.Writer, s scenarios.StepResult) {
	line := fmt.Sprintf("%-8s %d  %s", "["+s.Status+"]", s.Index, s.Title)
	if s.Summary != "" {
		line += " — " + s.Summary
	}
	if s.Status == scenarios.StepOK || s.Status == scenarios.StepFailed {
		line += fmt.Sprintf(" (%d ms)", s.DurationMS)
	}
	fmt.Fprintln(w, line)
	if s.Error != "" {
		fmt.Fprintln(w, "         "+s.Error)
	}
	// What the SQL returned is the point of most SQL steps.
	if o, ok := s.Output.(map[string]any); ok && s.Kind == scenarios.KindSQL {
		if rows, ok := o["rows"].([]any); ok && len(rows) > 0 {
			raw, _ := json.Marshal(rows)
			fmt.Fprintln(w, "         rows "+truncate(string(raw), 300))
		}
	}
}
