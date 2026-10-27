package cdk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
)

// importerSources is what the files that turn a synth into a manifest hashed
// to when importerVersion was last considered. A cached manifest is rebuilt
// only when importerVersion changes, so an importer fix that is not bumped
// leaves every upgraded project on the old manifest (b8a7fcf was).
var importerSources = struct{ version, sha string }{"2", "39465fbfdd983e4bcf6994960c4836a5ac31f1b89f5c4b2e1674171b735e01e6"}

func TestImporterChangesAreWeighedForAVersionBump(t *testing.T) {
	h := sha256.New()
	for _, name := range []string{"assembly.go", "importer.go"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s %d\n", name, len(raw))
		h.Write(raw)
	}
	sha := hex.EncodeToString(h.Sum(nil))
	if sha != importerSources.sha || importerVersion != importerSources.version {
		t.Fatalf("the importer changed since importerVersion %q was last weighed. If it now writes a different manifest "+
			"from the same templates, bump importerVersion in build.go (and say why there), so caches from older releases "+
			"rebuild. Then set importerSources in build_test.go to {%q, %q}.", importerSources.version, importerVersion, sha)
	}
}

const appTemplate = `{"Resources": {
	"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn-sandbox",
		"Environment": {"Variables": {"H": "dist/fn.handler", "DD_SITE": "x"}}}}}}`

// synthProject writes a repository with infrastructure code, a template
// for the synth command to copy, and a localaws.json using synth.
func synthProject(t *testing.T, synth string) *config.Local {
	t.Helper()
	repo := t.TempDir()
	for name, content := range map[string]string{
		"infra/app.ts":                  "new App()",
		"fixture/app.template.json":     appTemplate,
		"tools/localaws/localaws.json":  `{"repoRoot": "../..", "dataDir": "it's data", "doctor": {"manifestSources": ["infra"]}, "manifest": {"synth": ` + synth + `}}`,
		"infra/node_modules/dep/dep.js": "ignored",
	} {
		path := filepath.Join(repo, name)
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	local, err := config.LoadLocal(filepath.Join(repo, "tools", "localaws", "localaws.json"))
	if err != nil {
		t.Fatal(err)
	}
	return local
}

const copySynth = `{"command": "cp fixture/*.template.json {out}/", "handlerEnv": "H", "dropEnv": "^DD_", "environment": "sandbox"}`

func touch(t *testing.T, path string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, local *config.Local) Status {
	t.Helper()
	status, err := Check(local)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestBuildCachesTheManifestUntilItsSourcesChange(t *testing.T) {
	local := synthProject(t, copySynth)
	if s := check(t, local); s.Built || !s.Stale || s.Reason != "it has not been built yet" {
		t.Fatalf("before building: %+v", s)
	}

	// The data directory's name needs quoting in the command.
	if _, err := Build(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	m, err := config.LoadManifest(local)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Functions) != 1 || m.Functions[0].Handler != "dist/fn.handler" || m.Environment != "sandbox" || len(m.Functions[0].Environment) != 1 {
		t.Fatalf("manifest %+v", m)
	}
	if s := check(t, local); !s.Built || s.Stale {
		t.Fatalf("just built: %+v", s)
	}
	if entries, _ := filepath.Glob(filepath.Join(local.DataDir, "cdk.out.tmp-*")); len(entries) != 0 {
		t.Errorf("left %v behind", entries)
	}
	if _, err := os.Stat(filepath.Join(local.DataDir, "cdk.out", "app.template.json")); err != nil {
		t.Errorf("the synth output is not kept: %v", err)
	}

	touch(t, filepath.Join(local.RepoRoot, "infra", "node_modules", "dep", "dep.js"))
	if s := check(t, local); s.Stale {
		t.Fatalf("node_modules counted as infrastructure code: %+v", s)
	}
	touch(t, filepath.Join(local.RepoRoot, "infra", "app.ts"))
	if s := check(t, local); !s.Stale || s.Reason != "the infrastructure code changed" {
		t.Fatalf("after editing the stacks: %+v", s)
	}
	if _, err := Build(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	if s := check(t, local); s.Stale {
		t.Fatalf("rebuilt: %+v", s)
	}

	local.Manifest.Synth.Environment = "prod"
	if s := check(t, local); !s.Stale || s.Reason != "manifest.synth (or this localaws) changed" {
		t.Fatalf("after changing the settings: %+v", s)
	}
}

func TestFailedBuildKeepsTheLastGoodManifest(t *testing.T) {
	local := synthProject(t, copySynth)
	if _, err := Build(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	good, _ := os.ReadFile(local.Manifest.Path)

	cases := []struct {
		name, command, want string
	}{
		{"a command that fails", `echo "compiling" ; echo "TSError: stacks/app.ts(3,1): cannot find name 'Stak'" >&2; exit 3`,
			"the synth command failed (exit status 3): echo \"compiling\""},
		{"a command that writes nothing", `true {out}`, "has no stack templates"},
		{"a template that does not parse", `echo '{"Resources": [' > {out}/app.template.json`, "app.template.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local.Manifest.Synth.Command = tc.command
			_, err := Build(context.Background(), local)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if now, _ := os.ReadFile(local.Manifest.Path); string(now) != string(good) {
				t.Fatalf("manifest replaced by a failed build:\n%s", now)
			}
			if s := check(t, local); !s.Built {
				t.Fatalf("status %+v", s)
			}
		})
	}

	t.Run("the error ends with the command's stderr", func(t *testing.T) {
		local.Manifest.Synth.Command = `for i in $(seq 1 40); do echo "line $i" >&2; done; exit 1`
		_, err := Build(context.Background(), local)
		var buildErr *BuildError
		if !errors.As(err, &buildErr) {
			t.Fatalf("error %v", err)
		}
		if !strings.HasPrefix(buildErr.Tail, "line 21\n") || !strings.HasSuffix(buildErr.Tail, "line 40") {
			t.Fatalf("tail %q, want the last 20 lines", buildErr.Tail)
		}
	})
}

func TestCancellingBuildStopsTheWholeCommand(t *testing.T) {
	local := synthProject(t, copySynth)
	marker := filepath.Join(t.TempDir(), "finished")
	// The work happens in a grandchild, as with yarn running node: killing
	// only the shell would leave it running, holding the output pipe open.
	local.Manifest.Synth.Command = `sh -c 'sleep 1; touch ` + marker + `'; true {out}`
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Build(ctx, local)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s to stop", d)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command kept running after the build was cancelled")
	}
}

func TestTemplatesWithoutACommand(t *testing.T) {
	local := synthProject(t, `{"dir": "fixture", "handlerEnv": "H"}`)
	if _, err := Build(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	if s := check(t, local); s.Stale {
		t.Fatalf("just built: %+v", s)
	}
	// With nothing to run, the templates are the source.
	touch(t, filepath.Join(local.RepoRoot, "fixture", "app.template.json"))
	if s := check(t, local); !s.Stale {
		t.Fatalf("template changed: %+v", s)
	}
}

func TestWatchReportsEachChangeOnce(t *testing.T) {
	local := synthProject(t, copySynth)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := make(chan struct{}, 10)
	go Watch(ctx, local, 20*time.Millisecond, func() { changes <- struct{}{} })
	time.Sleep(100 * time.Millisecond)

	touch(t, filepath.Join(local.RepoRoot, "infra", "app.ts"))
	select {
	case <-changes:
	case <-time.After(2 * time.Second):
		t.Fatal("no hint after the stacks changed")
	}
	select {
	case <-changes:
		t.Fatal("the same change reported twice")
	case <-time.After(200 * time.Millisecond):
	}
	_ = os.WriteFile(filepath.Join(local.RepoRoot, "infra", "queue.ts"), []byte("new Queue()"), 0o644)
	select {
	case <-changes:
	case <-time.After(2 * time.Second):
		t.Fatal("no hint after a new file")
	}
}

func TestSynthSeesOnlyLocalawsAWS(t *testing.T) {
	t.Setenv("AWS_PROFILE", "prod-admin")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAREALKEY")
	t.Setenv("AWS_SESSION_TOKEN", "real-session")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "true")
	local := synthProject(t, `{"command": "env > {out}/env.txt && cp fixture/*.template.json {out}/", "handlerEnv": "H"}`)
	if _, err := Build(context.Background(), local); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(local.DataDir, "cdk.out", "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	for _, gone := range []string{"AWS_PROFILE", "AWS_SESSION_TOKEN", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS"} {
		if v, ok := env[gone]; ok {
			t.Errorf("the synth saw %s=%s", gone, v)
		}
	}
	if env["AWS_ACCESS_KEY_ID"] != "localaws" || env["AWS_REGION"] != "us-east-2" || env["AWS_CONFIG_FILE"] != os.DevNull {
		t.Errorf("credentials %q, region %q, config file %q", env["AWS_ACCESS_KEY_ID"], env["AWS_REGION"], env["AWS_CONFIG_FILE"])
	}
	if u := env["AWS_ENDPOINT_URL"]; !strings.HasPrefix(u, "http://127.0.0.1:") || env["AWS_ENDPOINT_URL_SECRETS_MANAGER"] != u {
		t.Errorf("endpoints %q and %q, want both on localaws's guard", u, env["AWS_ENDPOINT_URL_SECRETS_MANAGER"])
	}
}

func TestAWSGuard(t *testing.T) {
	local := &config.Local{AccountID: "000000000000", Region: "us-east-2",
		Secrets: map[string]json.RawMessage{"project-lambda-sandbox": json.RawMessage(`{}`)}}
	g, err := startAWSGuard(local)
	if err != nil {
		t.Fatal(err)
	}
	defer g.close()
	call := func(target, contentType, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, g.url+"/", strings.NewReader(body))
		if target != "" {
			req.Header.Set("X-Amz-Target", target)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=localaws/20261005/us-east-2/"+map[bool]string{true: "dynamodb", false: "sts"}[target != ""]+"/aws4_request")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if status, body := call("secretsmanager.GetSecretValue", "application/x-amz-json-1.1", `{"SecretId": "project-lambda-sandbox"}`); status != 200 || !strings.Contains(body, `"SecretString":"{}"`) {
		t.Errorf("GetSecretValue: %d %s", status, body)
	}
	if status, body := call("", "application/x-www-form-urlencoded", "Action=GetCallerIdentity&Version=2011-06-15"); status != 200 || !strings.Contains(body, "<Account>000000000000</Account>") {
		t.Errorf("GetCallerIdentity: %d %s", status, body)
	}
	if status, _ := call("DynamoDB_20120810.Scan", "application/x-amz-json-1.0", `{}`); status != http.StatusForbidden {
		t.Errorf("DynamoDB Scan answered %d, want it refused", status)
	}
	if status, _ := call("", "application/x-www-form-urlencoded", "Action=AssumeRole&RoleArn=arn:aws:iam::1:role/deploy"); status != http.StatusForbidden {
		t.Errorf("AssumeRole answered %d, want it refused", status)
	}
	if got := g.refusedCalls(); !slices.Equal(got, []string{"DynamoDB_20120810.Scan", "sts POST /"}) {
		t.Errorf("refused %q", got)
	}
}
