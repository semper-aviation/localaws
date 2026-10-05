package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/guard"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/replay"
)

func TestFunctionEnv(t *testing.T) {
	logx.SetQuiet(true)
	t.Setenv("AWS_PROFILE", "my-sandbox")
	t.Setenv("LOCALAWS_TEST_SHELL", "from-shell")
	null := (*string)(nil)
	str := func(s string) *string { return &s }
	local := &config.Local{
		Port: 4566, AccountID: "000000000000", Region: "us-east-2", DataDir: t.TempDir(),
		FunctionEnv: map[string]*string{"APP_ENV": null, "IS_API": str("false")},
		FunctionOverrides: map[string]config.FunctionOverride{
			"twilio-fn":  {Env: map[string]*string{"TWILIO_WEBHOOK_CALLBACK_URL": str("localaws:function-url:twilio-fn")}},
			"bedrock-fn": {AWSCredentials: "inherit", Env: map[string]*string{"TZ": str("America/New_York")}},
		},
		EnvDefaults:   map[string]string{"SLACK_API_KEY": "xoxb-localaws", "STRIPE_API_KEY": "sk_test_localaws"},
		QueueURLEnv:   map[string]string{"HUBSPOT_QUEUE_URL": "goodwin-hubspot-book-trip-sandbox"},
		HookURLEnv:    map[string]string{"MAILMODO_API_URL": "mailmodo"},
		ServiceURLEnv: map[string]string{"SLACK_API_BASE_URL": "slack", "STRIPE_API_BASE_URL": "stripe"},
	}
	manager, err := lambda.NewManager(lambda.Options{DataDir: local.DataDir, Region: "us-east-2", Account: "000000000000", Environment: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown)
	s := &Server{
		Local:  local,
		Lambda: manager,
		FileEnv: map[string]string{
			"REGION": "us-east-2", "APP_ENV": "local", "IS_API": "true", "SLACK_API_KEY": "",
			"STRIPE_API_KEY": "sk_test_real", "ENVIRONMENT": "local", "AWS_ACCESS_KEY_ID": "AKIAREAL",
			"TZ": "America/Chicago",
		},
		replayServices: []replay.Service{{Var: "FLIGHTAWARE_API_URL", Upstream: "https://aeroapi.flightaware.com/aeroapi/"}},
	}

	env := guard.EnvMap(s.functionEnv("twilio-fn", map[string]string{
		"ENVIRONMENT":               "sandbox",
		"ZAPIER_DELIVERY_QUEUE_URL": "localaws:sqs-url:goodwin-zapier-integration-delivery-sandbox.fifo",
	}))

	cases := []struct{ key, want string }{
		{"LOCALAWS_TEST_SHELL", "from-shell"},
		{"ENVIRONMENT", "sandbox"},         // the stack's value beats the env file
		{"IS_API", "false"},                // functionEnv beats the env file
		{"SLACK_API_KEY", "xoxb-localaws"}, // a default fills an empty value…
		{"STRIPE_API_KEY", "sk_test_real"}, // …but not a set one
		{"ZAPIER_DELIVERY_QUEUE_URL", "http://127.0.0.1:4566/000000000000/goodwin-zapier-integration-delivery-sandbox.fifo"},
		{"HUBSPOT_QUEUE_URL", "http://127.0.0.1:4566/000000000000/goodwin-hubspot-book-trip-sandbox"},
		{"MAILMODO_API_URL", "http://127.0.0.1:4566/_hooks/mailmodo"},
		{"FLIGHTAWARE_API_URL", "http://127.0.0.1:4566/_replay/FLIGHTAWARE_API_URL/"},
		{"SLACK_API_BASE_URL", "http://127.0.0.1:4566/_slack/api/"},
		{"STRIPE_API_BASE_URL", "http://127.0.0.1:4566"},
		{"AWS_ENDPOINT_URL_KMS", "http://127.0.0.1:4566"},
		{"AWS_ENDPOINT_URL_SECRETS_MANAGER", "http://127.0.0.1:4566"},
		{"TWILIO_WEBHOOK_CALLBACK_URL", "http://127.0.0.1:4566/lambda-url/twilio-fn/"},
		{"AWS_ACCESS_KEY_ID", "localaws"}, // dummy credentials beat real ones
		{"AWS_REGION", "us-east-2"},
		{"REGION", "us-east-2"}, // only functionEnv nulls unset an env-file variable
		{"TZ", ":UTC"},          // Lambda's default, not the env file's
	}
	for _, c := range cases {
		if got := env[c.key]; got != c.want {
			t.Errorf("%s = %q, want %q", c.key, got, c.want)
		}
	}
	for _, key := range []string{"APP_ENV", "AWS_PROFILE"} {
		if v, ok := env[key]; ok {
			t.Errorf("%s should be unset, is %q", key, v)
		}
	}

	t.Run("a function that inherits credentials keeps the real ones", func(t *testing.T) {
		env := guard.EnvMap(s.functionEnv("bedrock-fn", nil))
		if env["AWS_PROFILE"] != "my-sandbox" || env["AWS_ACCESS_KEY_ID"] != "AKIAREAL" {
			t.Fatalf("AWS_PROFILE=%q AWS_ACCESS_KEY_ID=%q", env["AWS_PROFILE"], env["AWS_ACCESS_KEY_ID"])
		}
	})

	t.Run("a TZ the stack or localaws.json sets replaces Lambda's UTC, since TZ isn't reserved", func(t *testing.T) {
		if tz := guard.EnvMap(s.functionEnv("bedrock-fn", nil))["TZ"]; tz != "America/New_York" {
			t.Errorf("functionOverrides TZ = %q", tz)
		}
		if tz := guard.EnvMap(s.functionEnv("twilio-fn", map[string]string{"TZ": "Europe/London"}))["TZ"]; tz != "Europe/London" {
			t.Errorf("stack TZ = %q", tz)
		}
	})
}

func TestGoogleServiceAccountMarkers(t *testing.T) {
	str := func(s string) *string { return &s }
	s, err := newTestServer(t, func(local *config.Local) {
		local.FunctionEnv = map[string]*string{
			"FIREBASE_PROJECT_ID":    str("localaws:google-project-id"),
			"FIREBASE_CLIENT_EMAIL":  str("localaws:google-client-email"),
			"FIREBASE_PRIVATE_KEY":   str("localaws:google-private-key"),
			"FIREBASE_KEY_ONE_LINE":  str("localaws:google-private-key-escaped"),
			"GOOGLE_SERVICE_ACCOUNT": str("localaws:google-service-account"),
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	env := guard.EnvMap(s.functionEnv("fn", nil))
	if env["FIREBASE_PROJECT_ID"] != "localaws" || env["FIREBASE_CLIENT_EMAIL"] != "localaws@localaws.iam.gserviceaccount.com" {
		t.Fatalf("project %q, email %q", env["FIREBASE_PROJECT_ID"], env["FIREBASE_CLIENT_EMAIL"])
	}
	key := env["FIREBASE_PRIVATE_KEY"]
	if !strings.HasPrefix(key, "-----BEGIN PRIVATE KEY-----\n") || !strings.HasSuffix(key, "-----END PRIVATE KEY-----\n") {
		t.Fatalf("private key %q", key)
	}
	if oneLine := env["FIREBASE_KEY_ONE_LINE"]; strings.Contains(oneLine, "\n") || strings.ReplaceAll(oneLine, `\n`, "\n") != key {
		t.Fatalf("escaped key %q", oneLine)
	}
	var file map[string]string
	if err := json.Unmarshal([]byte(env["GOOGLE_SERVICE_ACCOUNT"]), &file); err != nil || file["private_key"] != key || file["client_email"] != env["FIREBASE_CLIENT_EMAIL"] {
		t.Fatalf("service account %v (%v)", file, err)
	}
	// The same account after a restart, so a warm function's token stays good.
	again, err := New(s.Local, &config.Manifest{SchemaVersion: 1, Environment: "sandbox"}, Options{NoPostgres: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Lambda.Shutdown)
	if again.expand("localaws:google-private-key") != key {
		t.Fatal("a new key after a restart")
	}
}

func TestMissingDefaults(t *testing.T) {
	local := &config.Local{EnvDefaults: map[string]string{"SLACK_API_KEY": "xoxb-localaws", "STRIPE_API_KEY": "sk_test_localaws", "X": "localaws:function-url:f"}}
	got := MissingDefaults(local, map[string]string{"STRIPE_API_KEY": "sk_test_real", "SLACK_API_KEY": ""})
	if len(got) != 1 || got[0].Key != "SLACK_API_KEY" {
		t.Fatalf("got %+v", got)
	}
}

// Functions see a replay variable as the local proxy, so the guard used to
// check that and miss the production upstream the proxy forwards to.
func TestGuardChecksReplayUpstreams(t *testing.T) {
	cases := []struct {
		name       string
		configure  func(*config.Local)
		remembered string
		refused    bool
	}{
		{"an upstream in localaws.json", func(l *config.Local) {
			l.Replay = map[string]config.ReplayService{"INCREASE_API_URL": {Upstream: "https://api.increase.com"}}
		}, "", true},
		{"an upstream remembered from an earlier run", func(l *config.Local) {
			l.Replay = map[string]config.ReplayService{"INCREASE_API_URL": {}}
		}, `{"INCREASE_API_URL": "https://api.increase.com"}`, true},
		{"an upstream from the env files", func(l *config.Local) {
			_ = os.WriteFile(filepath.Join(l.DataDir, "app.env"), []byte("PLAID_API_URL=https://production.plaid.com\n"), 0o644)
			l.RepoRoot, l.EnvFiles = l.DataDir, []string{"app.env"}
			l.Replay = map[string]config.ReplayService{"PLAID_API_URL": {}}
		}, "", true},
		{"a waived rule", func(l *config.Local) {
			l.Replay = map[string]config.ReplayService{"INCREASE_API_URL": {Upstream: "https://api.increase.com"}}
			l.Guard.Allow = []string{"increase-production"}
		}, "", false},
		{"a sandbox upstream", func(l *config.Local) {
			l.Replay = map[string]config.ReplayService{"INCREASE_API_URL": {Upstream: "https://sandbox.increase.com"}}
		}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := newTestServer(t, func(l *config.Local) {
				if c.remembered != "" {
					_ = os.MkdirAll(filepath.Dir(UpstreamsFile(l)), 0o755)
					_ = os.WriteFile(UpstreamsFile(l), []byte(c.remembered), 0o644)
				}
				c.configure(l)
			})
			// doctor reports a guard refusal by the word "production".
			if refused := err != nil && strings.Contains(err.Error(), "production"); refused != c.refused {
				t.Fatalf("refused = %v, want %v: %v", refused, c.refused, err)
			}
		})
	}
}

func TestUnknownGuardWaiverIsRefused(t *testing.T) {
	_, err := newTestServer(t, func(l *config.Local) { l.Guard.Allow = []string{"database-not-locl"} })
	if err == nil || !strings.Contains(err.Error(), "database-not-locl") {
		t.Fatalf("err = %v, want the unknown rule named", err)
	}
	if _, err := newTestServer(t, func(l *config.Local) { l.Guard.Allow = []string{"database-not-local"} }); err != nil {
		t.Fatal(err)
	}
}
