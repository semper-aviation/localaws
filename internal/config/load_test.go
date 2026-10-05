package config

import (
	"os"
	"path/filepath"
	"reflect"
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
		if !reflect.DeepEqual(local.Webhooks["stripe"], WebhookTarget{Function: "stripe-webhook", SecretEnv: "STRIPE_WEBHOOK_SECRET"}) {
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
		{"a variable both a service fake and a replay", `{"manifest": "m.json", "serviceUrlEnv": {"NYLAS_API_URI": "nylas"}, "replay": {"NYLAS_API_URI": {"mode": "auto"}}}`, manifestV1, "NYLAS_API_URI is in both serviceUrlEnv and replay"},
		{"a Nylas grant with no email", `{"manifest": "m.json", "nylas": {"grants": [{"grantId": "g1"}]}}`, manifestV1, "nylas.grants[0] needs a grantId and an email"},
		{"a Nylas grant listed twice", `{"manifest": "m.json", "nylas": {"grants": [{"grantId": "g1", "email": "a@x.test"}, {"grantId": "g2", "email": "A@x.test"}]}}`, manifestV1, "nylas.grants lists a@x.test twice"},
		{"a Nylas grant of an unknown provider", `{"manifest": "m.json", "nylas": {"grants": [{"grantId": "g1", "email": "a@x.test", "provider": "yahoo"}]}}`, manifestV1, "nylas.grants[0].provider must be google, microsoft or imap"},
		{"a HubSpot association pair with no default type", `{"manifest": "m.json", "hubspot": {"associationTypes": {"deals/p1_legs": {"inverseDefaultTypeId": 9}}}}`, manifestV1, `hubspot.associationTypes.deals/p1_legs needs a "<fromType>/<toType>" key and a defaultTypeId`},
		{"a HubSpot label with no type id", `{"manifest": "m.json", "hubspot": {"associationTypes": {"deals/p1_legs": {"labels": [{"label": "Operator"}]}}}}`, manifestV1, `hubspot.associationTypes.deals/p1_legs.labels[0] needs a typeId and a label`},
		{"a sync table with no object type", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"hs_deals": {}}}}}`, manifestV1, `hubspot.sync.objects.hs_deals needs a type`},
		{"a sync direction that is not one", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"hs_deals": {"type": "deals", "direction": "up"}}}}}`, manifestV1, `hubspot.sync.objects.hs_deals.direction is "up"; use both, toDatabase, toHubSpot`},
		{"a sync association with no columns", `{"manifest": "m.json", "hubspot": {"sync": {"associations": {"hs_associations_deal_flight_legs": {"from": "deals", "to": "p1_legs"}}}}}`, manifestV1, `hubspot.sync.associations.hs_associations_deal_flight_legs needs from, to, fromColumn and toColumn`},
		{"a sync table that is both kinds", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"t": {"type": "deals"}}, "associations": {"t": {"from": "a", "to": "b", "fromColumn": "a_id", "toColumn": "b_id"}}}}}`, manifestV1, `hubspot.sync.t is in both objects and associations`},
		{"a change log that is not schema.table", `{"manifest": "m.json", "hubspot": {"sync": {"changeLog": "change_history"}}}`, manifestV1, `hubspot.sync.changeLog "change_history" must be "schema.table"`},
		{"an unknown replay mode", `{"manifest": "m.json", "replay": {"X_URL": {"mode": "replay-only"}}}`, manifestV1, `replay.X_URL.mode "replay-only" must be auto, replay, record or passthrough`},
		{"a hook status out of range", `{"manifest": "m.json", "hooks": {"zapier": {"status": 700}}}`, manifestV1, `hooks.zapier.status 700 must be 200-599`},
		{"a hook status that is not final", `{"manifest": "m.json", "hooks": {"zapier": {"status": 100}}}`, manifestV1, `hooks.zapier.status 100 must be 200-599`},
		{"an unknown key in a scenario step", `{"manifest": "m.json", "scenarios": {"settle": {"steps": [{"sql": "SELECT 1", "dryRun": true}]}}}`, manifestV1, `settle: json: unknown field "dryRun"`},
		{"a scenario using a parameter it lacks", `{"manifest": "m.json", "scenarios": {"settle": {"steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE id = :paymentId"}]}}}`, manifestV1, `scenarios.settle: steps[0]: sql[0]: :paymentId: the scenario has no parameter "paymentId"`},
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

func TestLoadHubSpotSync(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(`{"schemaVersion": 1, "environment": "dev"}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(`{"manifest": "m.json", "hubspot": {
		"associationTypes": {"p1_legs/companies": {"labels": [{"typeId": 253, "inverseTypeId": 254, "label": "Operator"}]}},
		"sync": {"objects": {"hs_deals": {"type": "deals"}},
		         "associations": {"hs_associations_deal_flight_legs": {"from": "deals", "to": "p1_legs", "fromColumn": "deal_id", "toColumn": "flight_legs_id"}}}}}`), 0o644)
	local, _, err := Load(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	sync := local.HubSpot.Sync
	if sync.PollIntervalMs != 500 {
		t.Errorf("pollIntervalMs = %d, want the 500 default", sync.PollIntervalMs)
	}
	if a := sync.Associations["hs_associations_deal_flight_legs"]; a.TypeColumn != "association_type_id" || a.LabelColumn != "association_label" {
		t.Errorf("association columns = %q, %q, want StackSync's names", a.TypeColumn, a.LabelColumn)
	}
}
