package tui

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
)

// The HubSpot tab's sync view: GET /_localaws/api/hubspot/sync, live, with
// import and export. s opens it from the list and closes it again.

type syncStatus struct {
	Enabled        bool          `json:"enabled"`
	Reason         string        `json:"reason"`
	Connected      bool          `json:"connected"`
	ChangeLog      string        `json:"changeLog"`
	ChangeLogIssue string        `json:"changeLogProblem"`
	PollIntervalMs int64         `json:"pollIntervalMs"`
	LastError      string        `json:"lastError"`
	Tables         []syncTable   `json:"tables"`
	Queued         int           `json:"queuedToDatabase"`
	Failing        []syncFailure `json:"failing"`
	Recent         []syncOp      `json:"recent"`
}

type syncTable struct {
	Table      string `json:"table"`
	Kind       string `json:"kind"`
	ObjectType string `json:"objectType"`
	Direction  string `json:"direction"`
	UUIDColumn string `json:"uuidColumn"`
	Problem    string `json:"problem"`
	Reason     string `json:"reason"`
}

type syncFailure struct {
	Direction string    `json:"direction"`
	Key       string    `json:"key"`
	Error     string    `json:"error"`
	Attempts  int       `json:"attempts"`
	Since     time.Time `json:"since"`
	NextRetry time.Time `json:"nextRetry"`
}

type syncOp struct {
	Time      time.Time `json:"time"`
	Direction string    `json:"direction"`
	Table     string    `json:"table"`
	Action    string    `json:"action"`
	Object    string    `json:"object"`
	Row       string    `json:"row"`
	Error     string    `json:"error"`
}

// syncRecent is how many operations the view asks for; it shows up to half
// in each direction.
const syncRecent = 40

func (c *client) hubspotSync() (syncStatus, error) {
	var out syncStatus
	err := c.call(http.MethodGet, fmt.Sprintf("/hubspot/sync?limit=%d", syncRecent), nil, &out, pollTimeout)
	return out, err
}

func (c *client) hubspotSyncImport() (map[string]int, error) {
	var out struct {
		Imported map[string]int `json:"imported"`
	}
	err := c.call(http.MethodPost, "/hubspot/sync/import", map[string]any{}, &out, actionTimeout)
	return out.Imported, err
}

func (c *client) hubspotSyncExport() (int, error) {
	var out struct {
		Queued int `json:"queued"`
	}
	err := c.call(http.MethodPost, "/hubspot/sync/export", map[string]any{}, &out, actionTimeout)
	return out.Queued, err
}

var (
	syncKey       = key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "sync status"))
	syncImportKey = key.NewBinding(key.WithKeys("I"), key.WithHelp("I", "import tables → HubSpot"))
	syncExportKey = key.NewBinding(key.WithKeys("E"), key.WithHelp("E", "export HubSpot → tables"))
)

// syncKeys work in the list and in the sync view.
func syncKeys() []action {
	return []action{
		{key: syncImportKey, run: syncImport},
		{key: syncExportKey, run: syncExport},
	}
}

func openSync(m *Model, _ row) tea.Cmd {
	closeView := action{key: syncKey, run: func(m *Model, _ row) tea.Cmd {
		m.detail = nil
		m.layout()
		return nil
	}}
	return m.openDetail(&detail{title: "HubSpot sync", keys: append([]action{closeView}, syncKeys()...), load: func(c *client) (string, error) {
		st, err := c.hubspotSync()
		if err != nil {
			return "", err
		}
		return renderSync(st), nil
	}})
}

func syncImport(m *Model, _ row) tea.Cmd {
	return m.ask("Load every row with a HubSpot id from the mirror tables into the local HubSpot?", func(m *Model) tea.Cmd {
		return m.call("importing the mirror tables…", func(c *client) resultMsg {
			imported, err := c.hubspotSyncImport()
			if err != nil {
				return resultMsg{err: err}
			}
			parts := []string{}
			for _, table := range slices.Sorted(maps.Keys(imported)) {
				parts = append(parts, fmt.Sprintf("%s %d", table, imported[table]))
			}
			if len(parts) == 0 {
				return resultMsg{text: "no rows with a HubSpot id to import"}
			}
			return resultMsg{text: "imported " + strings.Join(parts, ", ")}
		})
	})
}

func syncExport(m *Model, _ row) tea.Cmd {
	return m.ask("Write every synced object and association in the local HubSpot to the mirror tables?", func(m *Model) tea.Cmd {
		return m.call("queueing the export…", func(c *client) resultMsg {
			n, err := c.hubspotSyncExport()
			if err != nil {
				return resultMsg{err: err}
			}
			return resultMsg{text: fmt.Sprintf("%d object(s) and association(s) queued for the database", n)}
		})
	})
}

func renderSync(st syncStatus) string {
	var d doc
	if !st.Enabled {
		d.fields("Sync", styleMuted.Render("off: "+st.Reason))
		d.section("How to turn it on", "Add a hubspot.sync section to localaws.json (see the README) with the postgres bridge on.")
		return d.String()
	}
	state := styleOK.Render("connected")
	if !st.Connected {
		state = styleErr.Render("not connected")
	}
	poll := ""
	if st.PollIntervalMs > 0 {
		poll = fmt.Sprintf("%d ms", st.PollIntervalMs)
	}
	lastErr := ""
	if st.LastError != "" {
		lastErr = styleErr.Render(st.LastError)
	}
	logIssue := ""
	if st.ChangeLogIssue != "" {
		logIssue = styleErr.Render(st.ChangeLogIssue)
	}
	d.fields("Sync", state, "Change log", st.ChangeLog, "Change log problem", logIssue, "Poll", poll,
		"Queued for the database", fmt.Sprint(st.Queued), "Last error", lastErr)

	var tables []string
	for _, t := range st.Tables {
		line := fmt.Sprintf("%-40s %-11s %-24s %s", t.Table, t.Kind, t.ObjectType, t.Direction)
		if t.Problem != "" {
			line = styleErr.Render("✗ ") + line + "\n    " + styleErr.Render(t.Problem)
		} else if t.Direction == "skipped" {
			line = "  " + line + "\n    " + styleMuted.Render(t.Reason)
		} else {
			line = styleOK.Render("✓ ") + line
			if t.Reason != "" {
				line += "\n    " + styleMuted.Render(t.Reason)
			}
		}
		tables = append(tables, line)
	}
	d.section(fmt.Sprintf("Tables (%d)", len(st.Tables)), strings.Join(tables, "\n"))

	var failing []string
	for _, f := range st.Failing {
		failing = append(failing, fmt.Sprintf("%s  %s  %d attempt(s) since %s, next %s\n    %s",
			syncDirection(f.Direction), f.Key, f.Attempts, clock(f.Since), clock(f.NextRetry), styleErr.Render(f.Error)))
	}
	d.section(fmt.Sprintf("Failing (%d)", len(st.Failing)), strings.Join(failing, "\n"))

	for _, dir := range []string{"toDatabase", "toHubSpot"} {
		var lines []string
		for _, op := range st.Recent {
			if op.Direction != dir || len(lines) >= syncRecent/2 {
				continue
			}
			line := fmt.Sprintf("%s  %-12s %-36s %s", clock(op.Time), op.Action, op.Table, op.Object)
			if op.Error != "" {
				line += "\n    " + styleErr.Render(op.Error)
			}
			lines = append(lines, line)
		}
		d.section("Last writes "+syncDirection(dir), strings.Join(lines, "\n"))
	}
	return d.String()
}

func syncDirection(dir string) string {
	switch dir {
	case "toDatabase":
		return "HubSpot → database"
	case "toHubSpot":
		return "database → HubSpot"
	}
	return dir
}
