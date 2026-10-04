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
