package pgbridge

import "testing"

func TestCheckLocal(t *testing.T) {
	allowed := []string{"localhost", "127.0.0.1", "::1"}
	cases := []struct {
		url string
		ok  bool
	}{
		{"postgres://u:p@localhost:5433/db", true},
		{"postgres://u:p@127.0.0.1:5433/db", true},
		{"postgres://u:p@[::1]:5433/db", true},
		{"postgres://u:p@127.0.0.2:5433/db", true}, // loopback range
		{"postgres://u:p@goodwin-postgres-sandbox.ctiggowopy8z.us-east-2.rds.amazonaws.com:5432/db", false},
		{"postgres://u:p@10.0.6.12:5432/db", false},
	}
	for _, c := range cases {
		if err := CheckLocal(c.url, allowed); (err == nil) != c.ok {
			t.Errorf("CheckLocal(%q) = %v, want ok=%v", c.url, err, c.ok)
		}
	}
}

func TestURLFromEnv(t *testing.T) {
	got, err := URLFromEnv(map[string]string{
		"POSTGRES_HOST": "localhost", "POSTGRES_PORT": "5433", "POSTGRES_USERNAME": "goodwin",
		"POSTGRES_PASSWORD": "p@ss word", "POSTGRES_DATABASE_NAME": "postgres_local", "POSTGRES_SSL": "false",
	})
	want := "postgres://goodwin:p%40ss%20word@localhost:5433/postgres_local?sslmode=disable"
	if err != nil || got != want {
		t.Fatalf("URLFromEnv = %q, %v; want %q", got, err, want)
	}
}

func TestFunctionName(t *testing.T) {
	cases := map[string]string{
		"payment-update-notifications-sandbox:us-east-2":                          "payment-update-notifications-sandbox",
		"arn:aws:lambda:us-east-2:776188173690:function:quote-response-approvals": "quote-response-approvals",
		"arn:aws:lambda:us-east-2:776188173690:function:fn:live":                  "fn",
		"bare-name": "bare-name",
	}
	for in, want := range cases {
		if got := FunctionName(in); got != want {
			t.Errorf("FunctionName(%q) = %q, want %q", in, got, want)
		}
	}
}
