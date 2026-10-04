// Package guard stops localaws from running functions whose environment
// points at production: a non-local database, live payment keys, production
// banking hosts. Each rule can be waived by id in localaws.json.
package guard

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// Violation is one rule a variable breaks.
type Violation struct {
	Rule     string `json:"rule"`
	Variable string `json:"variable"`
	Reason   string `json:"reason"`
}

func (v Violation) String() string {
	return fmt.Sprintf("%s: %s (%s)", v.Variable, v.Reason, v.Rule)
}

type rule struct {
	id    string
	check func(key, value string, local []string) string
}

func host(value string) string {
	u, err := url.Parse(value)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

var rules = []rule{
	{"database-not-local", func(key, value string, local []string) string {
		var hosts []string
		switch key {
		case "POSTGRES_HOST", "PGHOST":
			// libpq takes a comma-separated list of hosts.
			hosts = strings.Split(value, ",")
		case "DATABASE_URL":
			hosts = databaseURLHosts(value)
		}
		for _, h := range hosts {
			if !localDatabaseHost(strings.TrimSpace(h), local) {
				return "functions would read and write a non-local database"
			}
		}
		return ""
	}},
	{"stripe-live-key", func(key, value string, _ []string) string {
		if strings.HasPrefix(value, "sk_live_") || strings.HasPrefix(value, "rk_live_") {
			return "a live Stripe secret key"
		}
		return ""
	}},
	{"checkout-live-key", func(key, value string, _ []string) string {
		if key == "CKO_SECRET_KEY" && strings.HasPrefix(value, "sk_") && !strings.HasPrefix(value, "sk_sbox_") {
			return "a live Checkout.com secret key (sandbox keys start sk_sbox_)"
		}
		return ""
	}},
	{"increase-production", func(key, value string, _ []string) string {
		if key == "INCREASE_API_URL" && host(value) == "api.increase.com" {
			return "Increase production (sandbox is sandbox.increase.com)"
		}
		return ""
	}},
	{"plaid-production", func(key, value string, _ []string) string {
		if key == "PLAID_API_URL" && strings.HasPrefix(host(value), "production.") {
			return "Plaid production"
		}
		return ""
	}},
	{"persona-production-key", func(key, value string, _ []string) string {
		if strings.HasPrefix(key, "PERSONA_") && strings.HasPrefix(value, "persona_production_") {
			return "a Persona production key"
		}
		return ""
	}},
	{"environment-prod", func(key, value string, _ []string) string {
		if key == "ENVIRONMENT" && strings.EqualFold(value, "prod") {
			return "ENVIRONMENT=prod"
		}
		return ""
	}},
}

func localDatabaseHost(h string, local []string) bool {
	if h == "" || slices.Contains(local, h) || strings.HasPrefix(h, "/") {
		return true // empty or a path is a Unix socket on this machine
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

// databaseURLHosts are the hosts a postgres:// URL or a libpq key=value
// string names (a host query parameter overrides the URL's).
func databaseURLHosts(value string) []string {
	if u, err := url.Parse(value); err == nil && u.Scheme != "" {
		if h := u.Query().Get("host"); h != "" {
			return strings.Split(h, ",")
		}
		var hosts []string
		for _, hp := range strings.Split(u.Host, ",") {
			hosts = append(hosts, hostOnly(hp))
		}
		return hosts
	}
	for _, field := range strings.Fields(value) {
		if h, ok := strings.CutPrefix(field, "host="); ok {
			return strings.Split(strings.Trim(h, `'`), ",")
		}
	}
	return nil
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// RuleIDs lists every rule.
func RuleIDs() []string {
	ids := make([]string, 0, len(rules))
	for _, r := range rules {
		ids = append(ids, r.id)
	}
	return ids
}

// Unknown returns the ids in allow that name no rule, so a mistyped waiver
// is reported rather than silently waiving nothing.
func Unknown(allow []string) []string {
	var out []string
	for _, id := range allow {
		if !slices.Contains(RuleIDs(), id) {
			out = append(out, id)
		}
	}
	return out
}

// Check returns the violations in env, minus waived rules.
func Check(env map[string]string, localHosts, allow []string) []Violation {
	var out []Violation
	for key, value := range env {
		for _, r := range rules {
			if slices.Contains(allow, r.id) {
				continue
			}
			if reason := r.check(key, value, localHosts); reason != "" {
				out = append(out, Violation{Rule: r.id, Variable: key, Reason: reason})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Rule != out[j].Rule {
			return out[i].Rule < out[j].Rule
		}
		return out[i].Variable < out[j].Variable
	})
	return out
}

// EnvMap turns KEY=VALUE pairs into a map.
func EnvMap(pairs []string) map[string]string {
	out := map[string]string{}
	for _, kv := range pairs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}
