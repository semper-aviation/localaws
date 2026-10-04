package guard

import (
	"reflect"
	"testing"
)

func TestCheck(t *testing.T) {
	local := []string{"localhost", "127.0.0.1", "::1"}
	cases := []struct {
		name  string
		env   map[string]string
		allow []string
		want  []string
	}{
		{"local setup passes", map[string]string{
			"POSTGRES_HOST": "localhost", "STRIPE_API_KEY": "sk_test_abc", "CKO_SECRET_KEY": "sk_sbox_abc",
			"INCREASE_API_URL": "https://sandbox.increase.com", "PLAID_API_URL": "https://sandbox.plaid.com",
			"PERSONA_API_KEY": "persona_sandbox_abc", "ENVIRONMENT": "sandbox",
		}, nil, nil},
		{"remote database", map[string]string{"POSTGRES_HOST": "goodwin-postgres-sandbox.ctiggowopy8z.us-east-2.rds.amazonaws.com"}, nil, []string{"database-not-local"}},
		{"loopback range is local", map[string]string{"POSTGRES_HOST": "127.0.0.2"}, nil, nil},
		{"stripe live key in any variable", map[string]string{"SOME_KEY": "sk_live_123"}, nil, []string{"stripe-live-key"}},
		{"checkout live key", map[string]string{"CKO_SECRET_KEY": "sk_9f8e"}, nil, []string{"checkout-live-key"}},
		{"increase production", map[string]string{"INCREASE_API_URL": "https://api.increase.com"}, nil, []string{"increase-production"}},
		{"plaid production", map[string]string{"PLAID_API_URL": "https://production.plaid.com"}, nil, []string{"plaid-production"}},
		{"persona production key", map[string]string{"PERSONA_API_KEY": "persona_production_1"}, nil, []string{"persona-production-key"}},
		{"prod environment", map[string]string{"ENVIRONMENT": "prod"}, nil, []string{"environment-prod"}},
		{"a waived rule is skipped", map[string]string{"POSTGRES_HOST": "db.internal"}, []string{"database-not-local"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, v := range Check(c.env, local, c.allow) {
				got = append(got, v.Rule)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("rules %v, want %v", got, c.want)
			}
		})
	}
}

func TestDatabaseVariables(t *testing.T) {
	local := []string{"localhost", "127.0.0.1", "::1"}
	cases := []struct {
		key, value string
		violates   bool
	}{
		{"PGHOST", "localhost", false},
		{"PGHOST", "/var/run/postgresql", false},
		{"PGHOST", "db.prod.internal", true},
		{"PGHOST", "localhost,db.prod.internal", true},
		{"DATABASE_URL", "postgres://u:p@localhost:5432/app", false},
		{"DATABASE_URL", "postgresql://u:p@[::1]:5432/app", false},
		{"DATABASE_URL", "postgres:///app?host=/tmp", false},
		{"DATABASE_URL", "postgres://u:p@prod.rds.amazonaws.com:5432/app", true},
		{"DATABASE_URL", "postgres://u:p@localhost/app?host=prod.rds.amazonaws.com", true},
		{"DATABASE_URL", "host=prod.rds.amazonaws.com dbname=app", true},
		{"DATABASE_URL", "host=127.0.0.1 dbname=app", false},
	}
	for _, c := range cases {
		got := len(Check(map[string]string{c.key: c.value}, local, nil)) > 0
		if got != c.violates {
			t.Errorf("%s=%s: violation %v, want %v", c.key, c.value, got, c.violates)
		}
	}
}

func TestUnknown(t *testing.T) {
	if got := Unknown([]string{"database-not-local", "stripe-live", "environment-prod"}); !reflect.DeepEqual(got, []string{"stripe-live"}) {
		t.Fatalf("Unknown = %v, want [stripe-live]", got)
	}
}
