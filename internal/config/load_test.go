package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	t.Run("loads the README's example config and manifest", func(t *testing.T) {
		local, manifest, err := Load("../../examples/localaws.json")
		if err != nil {
			t.Fatal(err)
		}
		examples, _ := filepath.Abs("../../examples")
		if local.Manifest != filepath.Join(examples, "manifest.json") || local.RepoRoot != examples || local.DataDir != filepath.Join(examples, ".localaws") {
			t.Fatalf("paths not resolved against the config's directory: %s %s %s", local.Manifest, local.RepoRoot, local.DataDir)
		}
		if local.Port != 4566 || local.Region != "us-east-2" || local.FunctionConcurrency != 1 {
			t.Fatalf("defaults not applied: %+v", local)
		}
		if local.Webhooks["stripe"] != (WebhookTarget{Function: "stripe-webhook", SecretEnv: "STRIPE_WEBHOOK_SECRET"}) {
			t.Fatalf("webhooks %+v", local.Webhooks)
		}
		if manifest.Environment != "sandbox" || len(manifest.Functions) != 3 || len(manifest.EventSourceMappings) != 1 || len(manifest.Rules) != 2 {
			t.Fatalf("manifest %+v", manifest)
		}
		if !manifest.Functions[2].FunctionURL || manifest.Queues[0].DeadLetterQueue != "orders-dlq-sandbox" || !manifest.Buckets[0].EventBridge {
			t.Fatalf("manifest fields not read: %+v", manifest)
		}
	})

	const manifestV1 = `{"schemaVersion": 1, "environment": "dev", "functions": []}`
	cases := []struct {
		name     string
		config   string
		manifest string
		want     string
	}{
		{"an unknown key", `{"manifest": "m.json", "prot": 1}`, manifestV1, `unknown field "prot"`},
		{"a serviceUrlEnv naming no fake", `{"manifest": "m.json", "serviceUrlEnv": {"X_URL": "paypal"}}`, manifestV1, `serviceUrlEnv.X_URL names unknown fake "paypal"`},
		{"a HubSpot association pair with no default type", `{"manifest": "m.json", "hubspot": {"associationTypes": {"deals/p1_legs": {"inverseDefaultTypeId": 9}}}}`, manifestV1, `hubspot.associationTypes.deals/p1_legs needs a "<fromType>/<toType>" key and a defaultTypeId`},
		{"an unknown replay mode", `{"manifest": "m.json", "replay": {"X_URL": {"mode": "replay-only"}}}`, manifestV1, `replay.X_URL.mode "replay-only" must be auto, replay, record or passthrough`},
		{"a hook status out of range", `{"manifest": "m.json", "hooks": {"zapier": {"status": 700}}}`, manifestV1, `hooks.zapier.status 700 must be 200-599`},
		{"a hook status that is not final", `{"manifest": "m.json", "hooks": {"zapier": {"status": 100}}}`, manifestV1, `hooks.zapier.status 100 must be 200-599`},
		{"a manifest of another schema", `{"manifest": "m.json"}`, `{"schemaVersion": 2}`, "has manifest schema 2; this localaws reads schema 1"},
		{"a manifest with no schema", `{"manifest": "m.json"}`, `{"functions": []}`, "has manifest schema 0"},
		{"a missing manifest, naming the command that makes it", `{"manifest": "gone.json", "manifestCommand": "make manifest"}`, manifestV1, "generate it with `make manifest`"},
	}
	for _, tc := range cases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte("// comment lines are fine\n"+tc.config), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(tc.manifest), 0o644)
			_, _, err := Load(filepath.Join(dir, "localaws.json"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}
