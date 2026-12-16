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
		if local.Manifest.Path != filepath.Join(examples, "manifest.json") || local.RepoRoot != examples || local.DataDir != filepath.Join(examples, ".localaws") {
			t.Fatalf("paths not resolved against the config's directory: %s %s %s", local.Manifest.Path, local.RepoRoot, local.DataDir)
		}
		if local.Port != 4566 || local.Region != "us-east-2" || local.FunctionConcurrency != 1 ||
			local.IdleEnvironmentMinutes == nil || *local.IdleEnvironmentMinutes != DefaultIdleEnvironmentMinutes {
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
		{"a Nylas grant of an unknown status", `{"manifest": "m.json", "nylas": {"grants": [{"grantId": "g1", "email": "a@x.test", "grantStatus": "expired"}]}}`, manifestV1, "nylas.grants[0].grantStatus must be valid or invalid"},
		{"a Nylas grant of an unknown application", `{"manifest": "m.json", "nylas": {"grants": [{"grantId": "g1", "email": "a@x.test", "applicationId": "app-broker"}]}}`, manifestV1, `nylas.grants[0].applicationId "app-broker" is neither nylas.applicationId nor in nylas.applications`},
		{"a Nylas application with a function and no secret", `{"manifest": "m.json", "nylas": {"applications": {"app-broker": {"function": "nylas-app-webhook-callback"}}}}`, manifestV1, "nylas.applications.app-broker needs both function and secretEnv, or neither"},
		{"a negative Nylas send latency", `{"manifest": "m.json", "nylas": {"send": {"latencySeconds": -1}}}`, manifestV1, "nylas.send.latencySeconds cannot be negative"},
		{"a HubSpot association pair with no default type", `{"manifest": "m.json", "hubspot": {"associationTypes": {"deals/p1_legs": {"inverseDefaultTypeId": 9}}}}`, manifestV1, `hubspot.associationTypes.deals/p1_legs needs a "<fromType>/<toType>" key and a defaultTypeId`},
		{"a HubSpot label with no type id", `{"manifest": "m.json", "hubspot": {"associationTypes": {"deals/p1_legs": {"labels": [{"label": "Operator"}]}}}}`, manifestV1, `hubspot.associationTypes.deals/p1_legs.labels[0] needs a typeId and a label`},
		{"a sync table with no object type", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"hs_deals": {}}}}}`, manifestV1, `hubspot.sync.objects.hs_deals needs a type`},
		{"a sync direction that is not one", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"hs_deals": {"type": "deals", "direction": "up"}}}}}`, manifestV1, `hubspot.sync.objects.hs_deals.direction is "up"; use both, toDatabase, toHubSpot`},
		{"a sync association with no columns", `{"manifest": "m.json", "hubspot": {"sync": {"associations": {"hs_associations_deal_flight_legs": {"from": "deals", "to": "p1_legs"}}}}}`, manifestV1, `hubspot.sync.associations.hs_associations_deal_flight_legs needs from, to, fromColumn and toColumn`},
		{"a sync table that is both kinds", `{"manifest": "m.json", "hubspot": {"sync": {"objects": {"t": {"type": "deals"}}, "associations": {"t": {"from": "a", "to": "b", "fromColumn": "a_id", "toColumn": "b_id"}}}}}`, manifestV1, `hubspot.sync.t is in both objects and associations`},
		{"a change log that is not schema.table", `{"manifest": "m.json", "hubspot": {"sync": {"changeLog": "change_history"}}}`, manifestV1, `hubspot.sync.changeLog "change_history" must be "schema.table"`},
		{"sync types with no prefix to find tables by", `{"manifest": "m.json", "hubspot": {"sync": {"types": {"flight_legs": "p1_legs"}}}}`, manifestV1, `hubspot.sync.tables: types, properties and skip apply to the tables found by prefix`},
		{"a sync prefix that is not one", `{"manifest": "m.json", "hubspot": {"sync": {"tables": "crm."}}}`, manifestV1, `hubspot.sync.tables "crm." must be a table-name prefix`},
		{"sync properties for a listed table", `{"manifest": "m.json", "hubspot": {"sync": {"tables": "hs_", "properties": {"hs_deals": {"a": "b"}}, "objects": {"hs_deals": {"type": "deals"}}}}}`, manifestV1, `hubspot.sync.properties.hs_deals: objects.hs_deals is listed`},
		{"scenarios as an empty string", `{"manifest": "m.json", "scenarios": ""}`, manifestV1, `scenarios: an empty string names no files`},
		{"an unknown replay mode", `{"manifest": "m.json", "replay": {"X_URL": {"mode": "replay-only"}}}`, manifestV1, `replay.X_URL.mode "replay-only" must be auto, replay, record or passthrough`},
		{"a hook status out of range", `{"manifest": "m.json", "hooks": {"zapier": {"status": 700}}}`, manifestV1, `hooks.zapier.status 700 must be 200-599`},
		{"a hook status that is not final", `{"manifest": "m.json", "hooks": {"zapier": {"status": 100}}}`, manifestV1, `hooks.zapier.status 100 must be 200-599`},
		{"an unknown key in a scenario step", `{"manifest": "m.json", "scenarios": {"settle": {"steps": [{"sql": "SELECT 1", "dryRun": true}]}}}`, manifestV1, `settle: json: unknown field "dryRun"`},
		{"a scenario using a parameter it lacks", `{"manifest": "m.json", "scenarios": {"settle": {"steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE id = :paymentId"}]}}}`, manifestV1, `scenarios.settle: steps[0]: sql[0]: :paymentId: the scenario has no parameter "paymentId"`},
		{"a manifest of another schema", `{"manifest": "m.json"}`, `{"schemaVersion": 2}`, "has manifest schema 2; this localaws reads schema 1"},
		{"a manifest with no schema", `{"manifest": "m.json"}`, `{"functions": []}`, "has manifest schema 0"},
		{"an unknown intercept policy", `{"manifest": "m.json", "intercept": {"unknown": "deny"}}`, manifestV1, `intercept.unknown is "deny"; use allow, warn or block`},
		{"an intercept target that is no fake", `{"manifest": "m.json", "intercept": {"hosts": {"api.mailgun.net": "mailgun"}}}`, manifestV1, `intercept.hosts.api.mailgun.net: "mailgun" is not a target`},
		{"an intercept hook nobody declares", `{"manifest": "m.json", "intercept": {"hosts": {"hooks.zapier.com": "hook:zapier"}}}`, manifestV1, `"hook:zapier" names no hook`},
		{"an intercept replay service that is not configured", `{"manifest": "m.json", "intercept": {"hosts": {"api.example.com": "replay:partner"}}}`, manifestV1, `"replay:partner" names no replay service`},
		{"an intercept host pattern that matches too much", `{"manifest": "m.json", "intercept": {"hosts": {"*.com": "allow"}}}`, manifestV1, `host "*.com" matches too much`},
		{"a rewrite with no to that is not a bucket", `{"manifest": "m.json", "intercept": {"rewriteResponses": [{"from": "https://cdn.example.com/"}]}}`, manifestV1, `rewriteResponses[0]: from "https://cdn.example.com/" is not an S3 bucket URL`},
		{"replay hosts without intercept", `{"manifest": "m.json", "replay": {"bedrock": {"upstream": "https://bedrock-runtime.us-east-2.amazonaws.com", "hosts": ["bedrock-runtime.us-east-2.amazonaws.com"]}}}`, manifestV1, "replay.bedrock.hosts needs an intercept section"},
		{"replay hosts without an upstream", `{"manifest": "m.json", "intercept": {}, "replay": {"bedrock": {"hosts": ["bedrock-runtime.us-east-2.amazonaws.com"]}}}`, manifestV1, "replay.bedrock has hosts, so it needs an upstream"},
		{"a host routed twice", `{"manifest": "m.json", "intercept": {"hosts": {"api.example.com": "allow"}}, "replay": {"p": {"upstream": "https://api.example.com", "hosts": ["api.example.com"]}}}`, manifestV1, "replay.p.hosts and intercept.hosts both route api.example.com"},
		{"an S3 fallback that is not a URL", `{"manifest": "m.json", "s3": {"fallback": {"images": "images.example.com"}}}`, manifestV1, "s3.fallback.images must be the bucket's public URL"},
		{"a missing manifest, naming the command that makes it", `{"manifest": "gone.json", "manifestCommand": "make manifest"}`, manifestV1, "generate it with `make manifest`"},
		{"a manifest that is neither a path nor a synth", `{"manifest": {"command": "cdk synth"}}`, manifestV1, `manifest must be a path or { "synth"`},
		{"an unknown key in manifest.synth", `{"manifest": {"synth": {"command": "cdk synth -o {out}", "output": "cdk.out"}}}`, manifestV1, `unknown field "output"`},
		{"a synth with nothing to run or read", `{"manifest": {"synth": {"handlerEnv": "H"}}}`, manifestV1, "manifest.synth needs a command"},
		{"a synth command that does not write to {out}", `{"manifest": {"synth": {"command": "cdk synth"}}}`, manifestV1, "manifest.synth.command must write its output to {out}"},
		{"a synth dropEnv that is not a regular expression", `{"manifest": {"synth": {"command": "cdk synth -o {out}", "dropEnv": "^(DD_"}}}`, manifestV1, "manifest.synth.dropEnv: error parsing regexp"},
		{"a synth stacks glob that is not one", `{"manifest": {"synth": {"command": "cdk synth -o {out}", "stacks": "app-["}}}`, manifestV1, `manifest.synth.stacks "app-[": syntax error in pattern`},
		{"a synth and a manifestCommand", `{"manifest": {"synth": {"command": "cdk synth -o {out}"}}, "manifestCommand": "make manifest"}`, manifestV1, "manifestCommand is for a manifest file"},
		{"a synth manifest not built yet", `{"manifest": {"synth": {"command": "cdk synth -o {out}"}}}`, manifestV1, "has not been built yet: run `localaws manifest`"},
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

func TestLoadIntercept(t *testing.T) {
	dir := t.TempDir()
	config := `{"manifest": "m.json",
	  "hooks": {"zapier": {}},
	  "intercept": {"hosts": {"*.twilio.com": "twilio", "hooks.zapier.com": "hook:zapier", "www.googleapis.com/oauth2/": "google-oauth"},
	    "rewriteResponses": [{"from": "https://${PUBLIC_IMAGE_BUCKET_NAME}.s3.us-east-2.amazonaws.com/"}]},
	  "replay": {"bedrock": {"upstream": "https://bedrock-runtime.us-east-2.amazonaws.com", "sigv4": "bedrock", "hosts": ["bedrock-runtime.*.amazonaws.com"]}},
	  "s3": {"fallback": {"${PUBLIC_IMAGE_BUCKET_NAME}": "https://${PUBLIC_IMAGE_BUCKET_NAME}.s3.us-east-2.amazonaws.com"}}}`
	_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(config), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(`{"schemaVersion": 1, "environment": "dev"}`), 0o644)
	local, _, err := Load(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	if local.Intercept.Unknown != "warn" || !local.Intercept.RoutesAWS() {
		t.Fatalf("defaults not applied: %+v", local.Intercept)
	}
}

func TestLoadSynthManifest(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(`{"dataDir": ".data", "manifest": {"synth": {"command": "cdk synth -o {out}", "handlerEnv": "H"}}}`), 0o644)
	local, err := LoadLocal(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	if local.Manifest.Path != filepath.Join(dir, ".data", "manifest.json") {
		t.Errorf("manifest path %q, want the copy built in the data directory", local.Manifest.Path)
	}
	if s := local.Manifest.Synth; s.Dir != "{out}" || s.HandlerEnv != "H" {
		t.Errorf("synth %+v, want dir defaulting to {out}", s)
	}
	// Once built, it loads like any manifest.
	_ = os.MkdirAll(filepath.Join(dir, ".data"), 0o755)
	_ = os.WriteFile(local.Manifest.Path, []byte(`{"schemaVersion": 1, "environment": "sandbox", "functions": [{"name": "f"}]}`), 0o644)
	if _, m, err := Load(filepath.Join(dir, "localaws.json")); err != nil || len(m.Functions) != 1 {
		t.Fatalf("load after build: %v %+v", err, m)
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

func TestLoadHubSpotSyncByConvention(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(`{"schemaVersion": 1, "environment": "dev"}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(`{"manifest": "m.json", "hubspot": {"sync": {
		"tables": "hs_", "types": {"flight_legs": "p1_legs"}, "properties": {"hs_flight_legs": {"operator_trip_id": "operator_trip_number"}},
		"skip": ["hs_owners"], "associations": {"hs_associations_emails_company": {"from": "emails", "to": "companies", "fromColumn": "emails_id", "toColumn": "company_id", "direction": "toDatabase"}}}}}`), 0o644)
	local, _, err := Load(filepath.Join(dir, "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	sync := local.HubSpot.Sync
	if sync.Tables != "hs_" || sync.Types["flight_legs"] != "p1_legs" || sync.Properties["hs_flight_legs"]["operator_trip_id"] != "operator_trip_number" || !reflect.DeepEqual(sync.Skip, []string{"hs_owners"}) {
		t.Errorf("sync = %+v", sync)
	}
	if a := sync.Associations["hs_associations_emails_company"]; a.Direction != "toDatabase" || a.TypeColumn != "association_type_id" {
		t.Errorf("override = %+v", a)
	}
}

func TestLoadScenarioFiles(t *testing.T) {
	const manifest = `{"schemaVersion": 1, "environment": "dev"}`
	settle := `// a comment line
{"title": "Settle", "params": {"id": {"required": true}}, "steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE id = :id"}]}`
	approve := `{"steps": [{"sql": "SELECT 1"}]}`
	cases := []struct {
		name      string
		scenarios string
		files     map[string]string
		want      []string // scenario names in order
		error     string
	}{
		{"a directory's JSON files, by file name", `"scenarios"`, map[string]string{"scenarios/settle.json": settle, "scenarios/approve.json": approve, "scenarios/notes.txt": "not JSON"}, []string{"approve", "settle"}, ""},
		{"a glob", `"scenarios/s*.json"`, map[string]string{"scenarios/settle.json": settle, "scenarios/approve.json": approve}, []string{"settle"}, ""},
		{"an empty directory", `"scenarios"`, map[string]string{"scenarios/.keep": ""}, nil, ""},
		{"the inline map still", `{"approve": ` + approve + `}`, nil, []string{"approve"}, ""},
		{"a glob matching nothing", `"scenarios/*.json"`, nil, nil, `scenarios "scenarios/*.json" matches no files`},
		{"a missing directory", `"scenario"`, nil, nil, `scenarios "scenario" matches no files`},
		{"a file that is not a scenario, naming it", `"scenarios"`, map[string]string{"scenarios/settle.json": `{"steps": [{"sql": "SELECT 1", "dryRun": true}]}`}, nil, `scenario file scenarios/settle.json: json: unknown field "dryRun"`},
		{"a scenario that does not validate, naming its file", `"scenarios"`, map[string]string{"scenarios/settle.json": `{"steps": [{"sql": "UPDATE payments SET status = 'settled' WHERE id = :id"}]}`}, nil, `scenario file scenarios/settle.json: steps[0]: sql[0]: :id: the scenario has no parameter "id"`},
		{"a file name that is not a scenario name", `"scenarios"`, map[string]string{"scenarios/settle payment.json": approve}, nil, `scenario file scenarios/settle payment.json: a scenario's name is letters`},
		{"two files of one name", `"*/*.json"`, map[string]string{"banking/settle.json": settle, "payments/settle.json": approve}, nil, `scenario files banking/settle.json and payments/settle.json are both called settle`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(manifest), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(`{"manifest": "m.json", "scenarios": `+tc.scenarios+`}`), 0o644)
			for name, content := range tc.files {
				path := filepath.Join(dir, name)
				_ = os.MkdirAll(filepath.Dir(path), 0o755)
				_ = os.WriteFile(path, []byte(content), 0o644)
			}
			local, _, err := Load(filepath.Join(dir, "localaws.json"))
			if tc.error != "" {
				if err == nil || !strings.Contains(err.Error(), tc.error) {
					t.Fatalf("error %v, want %q", err, tc.error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, s := range local.Scenarios {
				names = append(names, s.Name)
			}
			if !reflect.DeepEqual(names, tc.want) {
				t.Fatalf("scenarios %v, want %v", names, tc.want)
			}
		})
	}
	t.Run("a file's scenario is read in full", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(manifest), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(`{"manifest": "m.json", "scenarios": "scenarios"}`), 0o644)
		_ = os.MkdirAll(filepath.Join(dir, "scenarios"), 0o755)
		_ = os.WriteFile(filepath.Join(dir, "scenarios", "settle.json"), []byte(settle), 0o644)
		local, _, err := Load(filepath.Join(dir, "localaws.json"))
		if err != nil {
			t.Fatal(err)
		}
		s, ok := local.Scenarios.Find("settle")
		if !ok || s.Title != "Settle" || len(s.Params) != 1 || !s.Params[0].Required || len(s.Steps) != 1 {
			t.Fatalf("settle = %+v", s)
		}
	})
}

func TestLoadContainerSettings(t *testing.T) {
	write := func(t *testing.T, config string) string {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "localaws.json"), []byte(config), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "m.json"), []byte(`{"schemaVersion": 1, "environment": "dev", "functions": []}`), 0o644)
		return filepath.Join(dir, "localaws.json")
	}

	t.Run("on the host, binds and is reached at 127.0.0.1", func(t *testing.T) {
		local, _, err := Load(write(t, `{"manifest": "m.json"}`))
		if err != nil {
			t.Fatal(err)
		}
		if local.Listen != "127.0.0.1" || local.BaseURL() != "http://127.0.0.1:4566" || local.QueueURL("q") != "http://127.0.0.1:4566/000000000000/q" {
			t.Fatalf("listen %q, base %q, queue %q", local.Listen, local.BaseURL(), local.QueueURL("q"))
		}
	})

	t.Run("the environment overrides the config for a container", func(t *testing.T) {
		t.Setenv("LOCALAWS_LISTEN", "0.0.0.0")
		t.Setenv("LOCALAWS_URL", "http://localaws:4566/")
		t.Setenv("LOCALAWS_POSTGRES_URL", "postgres://goodwin@postgres:5432/db")
		t.Setenv("LOCALAWS_LOCAL_HOSTS", " API , web")
		local, _, err := Load(write(t, `{"manifest": "m.json", "listen": "127.0.0.1", "url": "http://127.0.0.1:4566", "localHosts": ["worker"], "postgres": {"url": "postgres://localhost/db"}}`))
		if err != nil {
			t.Fatal(err)
		}
		if local.Listen != "0.0.0.0" || local.BaseURL() != "http://localaws:4566" || local.QueueURL("q") != "http://localaws:4566/000000000000/q" {
			t.Fatalf("listen %q, base %q, queue %q", local.Listen, local.BaseURL(), local.QueueURL("q"))
		}
		if local.Postgres.URL != "postgres://goodwin@postgres:5432/db" || !reflect.DeepEqual(local.LocalHosts, []string{"worker", "api", "web"}) {
			t.Fatalf("postgres %q, local hosts %v", local.Postgres.URL, local.LocalHosts)
		}
	})

	for _, bad := range []string{"localaws:4566", "https://localaws:4566", "http://localaws:4566/base"} {
		t.Run("refuses url "+bad, func(t *testing.T) {
			t.Setenv("LOCALAWS_URL", bad)
			_, _, err := Load(write(t, `{"manifest": "m.json"}`))
			if err == nil || !strings.Contains(err.Error(), "must be http://<host>:<port>") {
				t.Fatalf("error %v", err)
			}
		})
	}
}
