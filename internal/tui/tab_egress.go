package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// egressHost is a host the intercepted processes contacted and what became
// of the requests: local (a fake answered), allow or warn (the real
// network), block, or fallback (local S3 sent a missing key to its public URL).
type egressHost struct {
	Host      string    `json:"host"`
	Decision  string    `json:"decision"`
	Target    string    `json:"target"`
	Count     int       `json:"count"`
	Last      time.Time `json:"last"`
	Method    string    `json:"method"`
	Path      string    `json:"path"`
	Processes []string  `json:"processes"`
}

// egressTab lists the outbound hosts, so a request that slipped past the
// fakes shows up.
type egressTab struct{}

func (egressTab) name() string { return "Egress" }
func (egressTab) empty() string {
	return "No outbound requests yet: functions, and commands started with `localaws run`, report theirs."
}

func (egressTab) columns() []column {
	return []column{
		{title: "When", width: 8, tone: mutedTone},
		{title: "Decision", width: 8, tone: decisionTone},
		{title: "Target", width: 12, flex: 1},
		{title: "Host", width: 20, flex: 3},
		{title: "Count", width: 5, right: true},
		{title: "Last request", width: 16, flex: 3, tone: mutedTone},
	}
}

// decisionTone marks what reached, or was kept from, the real network.
func decisionTone(d string) lipgloss.Style {
	switch d {
	case "local":
		return styleOK
	case "warn", "allow", "fallback":
		return styleWarn
	case "block":
		return styleErr
	}
	return stylePlain
}

func (egressTab) fromStatus(st *serverStatus) []row {
	rows := make([]row, len(st.Egress))
	for i, h := range st.Egress {
		rows[i] = row{id: h.Decision + " " + h.Host + " " + h.Target, item: h, cells: []string{
			clock(h.Last), h.Decision, orDash(h.Target), h.Host, fmt.Sprint(h.Count), h.Method + " " + h.Path,
		}}
	}
	return rows
}

func (egressTab) open(r row) *detail {
	h := r.item.(egressHost)
	var d doc
	d.fields("Host", h.Host, "Decision", decisionTone(h.Decision).Render(h.Decision), "Target", orDash(h.Target),
		"Requests", fmt.Sprint(h.Count), "Last", stamp(h.Last), "Last request", h.Method+" "+h.Path,
		"Processes", orDash(strings.Join(h.Processes, ", ")))
	d.section("Decisions", fieldLines(
		"local", "routed to localaws (intercept.hosts, or an AWS service host)",
		"allow", "reached the real network: mapped to allow, or unknown with intercept.unknown allow",
		"warn", "reached the real network: not mapped, and intercept.unknown is warn",
		"block", "failed with a connection error: blocked, or unknown with intercept.unknown block",
		"fallback", "local S3 lacked the key and sent the read to the bucket's public URL",
	))
	return &detail{title: h.Host, row: r, body: d.String()}
}

func (egressTab) keys() []action { return nil }
