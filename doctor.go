package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/cdk"
	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/pgbridge"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/server"
)

type checker struct {
	problems int
	out      io.Writer
}

func (c *checker) section(name string) { fmt.Fprintln(c.out, name) }
func (c *checker) ok(format string, args ...any) {
	fmt.Fprintf(c.out, "  ✓ "+format+"\n", args...)
}
func (c *checker) warn(format string, args ...any) {
	c.problems++
	fmt.Fprintf(c.out, "  ! "+format+"\n", args...)
}

// doctor checks what most often makes a local run differ from AWS. It only
// reads: the live data directory is left as it is.
func doctor(local *config.Local, manifest *config.Manifest, cl *client) error {
	return runDoctor(os.Stdout, local, manifest, cl)
}

func runDoctor(out io.Writer, local *config.Local, manifest *config.Manifest, cl *client) error {
	c := &checker{out: out}
	repo := local.RepoRoot

	// Anything that would write to the data directory (remembering a replay
	// upstream, building a server) writes to a scratch copy instead.
	scratch, err := os.MkdirTemp("", "localaws-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	upstreams := scratchUpstreams(local, scratch)

	c.section("Tooling")
	want, _ := os.ReadFile(filepath.Join(repo, ".nvmrc"))
	have, err := exec.Command(local.Node, "--version").Output()
	switch {
	case err != nil:
		c.warn("%s not found: functions cannot run", local.Node)
	case len(want) == 0:
		c.ok("node %s (no .nvmrc to compare with)", strings.TrimSpace(string(have)))
	case major(string(have)) != major(string(want)):
		c.warn("node %s, but Lambda (and .nvmrc) use %s — `nvm use` first", strings.TrimSpace(string(have)), strings.TrimSpace(string(want)))
	default:
		c.ok("node %s matches .nvmrc", strings.TrimSpace(string(have)))
	}

	c.section("Builds")
	missing := 0
	var malformed []string
	for _, fn := range manifest.Functions {
		dot := strings.LastIndex(fn.Handler, ".")
		if dot <= 0 {
			malformed = append(malformed, fmt.Sprintf("%s (%q)", fn.Name, fn.Handler))
			continue
		}
		if _, err := os.Stat(filepath.Join(repo, fn.Handler[:dot]+".js")); err != nil {
			missing++
		}
	}
	if len(malformed) > 0 {
		c.warn("handlers must be <file>.<export>, as Lambda's are: %s", strings.Join(malformed, ", "))
	}
	if missing > 0 {
		hint := ""
		if local.BuildCommand != "" {
			hint = " — run `" + local.BuildCommand + "`"
		}
		c.warn("%d of %d handlers are not built%s", missing, len(manifest.Functions), hint)
	} else if len(malformed) == 0 {
		c.ok("all %d handlers are built", len(manifest.Functions))
	}
	for _, b := range local.Doctor.Builds {
		checkFresh(c, b.Name, newest(local.RepoPath(b.Sources)), newest(local.RepoPath(b.Output)), b.Fix)
	}
	switch {
	case local.Manifest.Synth != nil:
		checkSynthManifest(c, local)
	case len(local.Doctor.ManifestSources) > 0:
		var sources time.Time
		for _, src := range local.Doctor.ManifestSources {
			if t := newest(local.RepoPath(src)); t.After(sources) {
				sources = t
			}
		}
		manifestInfo, _ := os.Stat(local.Manifest.Path)
		if manifestInfo != nil && sources.After(manifestInfo.ModTime()) {
			c.warn("the infrastructure changed after the manifest was generated — run `%s`", local.ManifestCommand)
		} else {
			c.ok("manifest is newer than its sources")
		}
	}

	c.section("Environment")
	fileEnv := server.LoadEnvFiles(local, false)
	files := map[string]map[string]string{}
	for _, f := range local.EnvFiles {
		if env, ok := readEnvFile(local, f); ok {
			files[f] = env
			c.ok("reads %s", f)
		}
	}
	if len(files) == 0 {
		c.warn("none of the env files exist (%s); functions get no secrets", strings.Join(local.EnvFiles, ", "))
	}
	services := server.ReplayServices(local, fileEnv, upstreams)
	if local.Intercept != nil {
		// `localaws run` sets the variables and routes by host, so the env
		// file may keep the real URLs (real queue URLs map by queue name).
		c.ok("start the app with `localaws run -- <command>`; its env file need not point at localaws")
	} else {
		checkAppEnv(c, local, services, files)
	}
	checkForgottenUpstreams(c, local, fileEnv, services)
	// SDK v3 sends to a QueueUrl's own host, so a real one reaches AWS
	// unless intercept routes it here.
	for _, f := range local.EnvFiles {
		if local.Intercept.RoutesAWS() {
			break
		}
		var realQueues []string
		for key, value := range files[f] {
			if _, mapped := local.QueueURLEnv[key]; !mapped && realSQSURL.MatchString(value) {
				realQueues = append(realQueues, key)
			}
		}
		sort.Strings(realQueues)
		if len(realQueues) > 0 {
			c.warn("%s: %s hold(s) a real SQS queue URL, which the SDK sends to AWS — add them to localaws.json queueUrlEnv", f, strings.Join(realQueues, ", "))
		}
	}
	declared := map[string]bool{}
	for _, q := range manifest.Queues {
		declared[q.Name] = true
	}
	var undeclared []string
	for key, queue := range local.QueueURLEnv {
		if !declared[queue] {
			undeclared = append(undeclared, key+" → "+queue)
		}
	}
	sort.Strings(undeclared)
	if len(undeclared) > 0 {
		// localaws creates these queues, so sends succeed; but no function
		// is mapped to them, which is usually a misspelt queue name.
		c.warn("queueUrlEnv names queues no stack or extraQueues declares; localaws creates them, but no function consumes what is sent there: %s", strings.Join(undeclared, ", "))
	}
	if len(local.Replay) > 0 {
		c.ok("%d of %d partner APIs can be recorded (the rest have no URL in the env files)", len(services), len(local.Replay))
	}
	checkStarts(c, local, manifest, scratch)

	c.section("Server")
	// The plain client: a server of another checkout is reported here, not
	// warned about by the client.
	status, statusErr := (&client{base: cl.base}).status()
	if statusErr != nil {
		c.warn("not running at %s — `localaws serve`", local.BaseURL())
	} else if status.DataDir != "" && !samePath(status.DataDir, local.DataDir) {
		c.warn("the localaws at %s belongs to another checkout (its state is in %s, this config's in %s): commands here would act on it — stop it, or give this config another port", status.BaseURL, status.DataDir, local.DataDir)
	} else {
		c.ok("running at %s (%d functions)", status.BaseURL, len(status.Functions))
		if status.Postgres == "" && (local.Postgres.Enabled == nil || *local.Postgres.Enabled) {
			c.warn("its postgres bridge is off, so database triggers do not invoke functions")
		}
	}

	checkOutbound(c, local, status, statusErr == nil && (status.DataDir == "" || samePath(status.DataDir, local.DataDir)))

	c.section("Database")
	url := local.Postgres.URL
	var urlErr error
	if url == "" {
		url, urlErr = pgbridge.URLFromEnv(fileEnv)
	}
	if urlErr != nil {
		c.warn("no database configured: %v", urlErr)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, url)
		if err != nil {
			c.warn("cannot connect to %s: %v", pgbridge.Redacted(url), err)
		} else {
			defer conn.Close(ctx)
			var body string
			// aws_lambda.invoke has several overloads, as on RDS.
			_ = conn.QueryRow(ctx, `SELECT coalesce(string_agg(prosrc, ' '), '') FROM pg_proc WHERE proname = 'invoke' AND pronamespace = to_regnamespace('aws_lambda')`).Scan(&body)
			switch {
			case strings.Contains(body, "localaws"):
				c.ok("%s has the trigger shim", pgbridge.Redacted(url))
			case body == "":
				c.warn("%s has no aws_lambda.invoke: payment, quote-response and flight-availability writes fail until `localaws serve` (or `localaws db install`) adds it", pgbridge.Redacted(url))
			default:
				c.warn("%s has the no-op test stub: triggers run but invoke nothing — `localaws db install`", pgbridge.Redacted(url))
			}
		}
	}

	if c.problems == 0 {
		fmt.Fprintln(out, "\nAll good.")
	} else {
		fmt.Fprintf(out, "\n%d thing(s) to look at.\n", c.problems)
	}
	return nil
}

// checkOutbound reports how outbound HTTP is routed and, with the server
// running, the hosts the code reached on the real network or was refused.
func checkOutbound(c *checker, local *config.Local, status server.Status, running bool) {
	c.section("Outbound")
	i := local.Intercept
	if i == nil {
		c.ok("no intercept section: only clients given localaws's URLs (serviceUrlEnv, AWS_ENDPOINT_URL_*) reach it; add \"intercept\" to route the rest by host")
	} else {
		aws := "AWS hosts go to localaws"
		if !i.RoutesAWS() {
			aws = "AWS hosts are not routed (intercept.aws is false)"
		}
		c.ok("%d host rule(s) route requests to localaws; %s; other hosts: %s", len(server.InterceptConfig(local).Rules), aws, i.Unknown)
	}
	if !running {
		return
	}
	var real, allowed, blocked []string
	for _, h := range status.Egress {
		entry := fmt.Sprintf("%s (%d×, %s)", h.Host, h.Count, strings.Join(h.Processes, ", "))
		switch {
		case h.Decision == intercept.Warn:
			real = append(real, entry)
		case h.Decision == intercept.Allow && h.Target == "unknown":
			allowed = append(allowed, entry)
		case h.Decision == intercept.Block:
			blocked = append(blocked, entry)
		}
	}
	if len(real) > 0 {
		c.warn("reached the real network, not mapped in intercept.hosts: %s — map each to a fake, or to \"allow\" if that is intended", strings.Join(real, "; "))
	}
	if len(allowed) > 0 {
		c.ok("reached the real network, as intercept.unknown allows: %s", strings.Join(allowed, "; "))
	}
	if len(blocked) > 0 {
		c.warn("blocked (the code got a connection error): %s", strings.Join(blocked, "; "))
	}
	if len(real) == 0 && len(blocked) == 0 && len(status.Egress) > 0 {
		c.ok("every outbound request so far went to localaws or to an allowed host")
	}
}

// scratchUpstreams loads the remembered replay upstreams from a copy, so
// what resolving them remembers lands in scratch.
func scratchUpstreams(local *config.Local, scratch string) *replay.Upstreams {
	copyPath := filepath.Join(scratch, "state", filepath.Base(server.UpstreamsFile(local)))
	if raw, err := os.ReadFile(server.UpstreamsFile(local)); err == nil {
		_ = os.MkdirAll(filepath.Dir(copyPath), 0o755)
		_ = os.WriteFile(copyPath, raw, 0o644)
	}
	return replay.LoadUpstreams(copyPath)
}

// checkAppEnv checks that the app's own env file points at localaws: the
// app reads only that file, while functions get localaws's URLs anyway.
func checkAppEnv(c *checker, local *config.Local, services []replay.Service, files map[string]map[string]string) {
	want := server.ServiceEnv(local, services, false)
	notPointed := func(env map[string]string) []string {
		var keys []string
		for _, v := range want {
			if env[v.Key] != v.Value {
				keys = append(keys, v.Key)
			}
		}
		return keys
	}
	listed := func(keys []string) string {
		if len(keys) > 3 {
			return strings.Join(keys[:3], ", ") + "…"
		}
		return strings.Join(keys, ", ")
	}
	if local.AppEnvFile == "" {
		// No app file named: each file is checked on its own, since the app
		// reads one of them, not their merge.
		for _, f := range local.EnvFiles {
			if env, ok := files[f]; ok {
				if keys := notPointed(env); len(keys) > 0 {
					c.warn("%s does not point at localaws for %d variable(s) (%s) — `localaws env` prints the lines", f, len(keys), listed(keys))
				} else {
					c.ok("%s points at localaws", f)
				}
			}
		}
		return
	}
	app, ok := files[local.AppEnvFile]
	if !ok {
		if app, ok = readEnvFile(local, local.AppEnvFile); !ok {
			c.warn("the app's env file %s does not exist — create it with `localaws env > %s`", local.AppEnvFile, local.AppEnvFile)
			return
		}
	}
	keys := notPointed(app)
	if len(keys) == 0 {
		c.ok("%s (the app's env file) points at localaws", local.AppEnvFile)
		return
	}
	elsewhere := map[string]bool{}
	for f, env := range files {
		if f == local.AppEnvFile {
			continue
		}
		for _, k := range keys {
			for _, v := range want {
				if v.Key == k && env[k] == v.Value {
					elsewhere[f] = true
				}
			}
		}
	}
	others := make([]string, 0, len(elsewhere))
	for f := range elsewhere {
		others = append(others, f)
	}
	sort.Strings(others)
	hint := ""
	if len(others) > 0 {
		hint = " (" + strings.Join(others, ", ") + " has some of them, but the app does not read it)"
	}
	c.warn("%s (the app's env file) does not point at localaws for %d variable(s) (%s)%s, so the app still calls the real services — `localaws env >> %s`", local.AppEnvFile, len(keys), listed(keys), hint, local.AppEnvFile)
}

// checkForgottenUpstreams finds replay variables whose env value already
// points at localaws while localaws no longer knows the real URL behind it
// (a reset of an older version deleted it): every request to it answers 404.
func checkForgottenUpstreams(c *checker, local *config.Local, fileEnv map[string]string, services []replay.Service) {
	known := map[string]bool{}
	for _, svc := range services {
		known[svc.Var] = true
	}
	var lost []string
	for name := range local.Replay {
		if !known[name] && replay.IsLocal(fileEnv[name]) {
			lost = append(lost, name)
		}
	}
	sort.Strings(lost)
	if len(lost) > 0 {
		c.warn("%s point(s) at localaws's /_replay/, but localaws no longer knows the real URL behind it, so every request answers 404 — put the real URL back in the env file (or set replay.<VAR>.upstream in localaws.json), start localaws once, then `localaws env` prints the replay line again", strings.Join(lost, ", "))
	}
}

// checkStarts builds a server as `localaws serve` would, against a scratch
// data directory, to catch what would stop it: the production guard, a bad
// schedule or override.
func checkStarts(c *checker, local *config.Local, manifest *config.Manifest, scratch string) {
	copied := *local
	copied.DataDir = scratch
	logx.SetQuiet(true)
	srv, err := server.New(&copied, manifest, server.Options{NoPostgres: true})
	logx.SetQuiet(false)
	switch {
	case errors.Is(err, server.ErrProduction):
		c.warn("%v", err)
	case err != nil:
		c.warn("localaws cannot start: %v", err)
	default:
		srv.State.Close()
		srv.Lambda.Shutdown()
		c.ok("no function points at production (guard)")
	}
}

func major(version string) string {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	m, _, _ := strings.Cut(v, ".")
	return m
}

// checkSynthManifest compares a manifest built from the CDK synth with its
// sources; it does not rebuild it.
func checkSynthManifest(c *checker, local *config.Local) {
	status, err := cdk.Check(local)
	switch {
	case err != nil:
		c.warn("cannot tell whether the manifest is current: %v", err)
	case !status.Built:
		c.warn("the manifest has not been built from the CDK synth yet — run `localaws manifest` (serve builds it too)")
	case status.Stale:
		c.warn("%s since the manifest was built (%s) — run `localaws manifest`, or restart serve, which rebuilds it", status.Reason, status.BuiltAt.Local().Format("Jan 2 15:04"))
	default:
		c.ok("manifest built from the CDK synth %s; its sources have not changed", status.BuiltAt.Local().Format("Jan 2 15:04"))
	}
	if len(local.Doctor.ManifestSources) == 0 {
		c.warn("doctor.manifestSources is empty, so localaws cannot tell when the infrastructure changes — list the CDK code there (or run `localaws manifest --refresh` after each change)")
	}
}

func checkFresh(c *checker, what string, source, built time.Time, fix string) {
	if fix != "" {
		fix = " — run `" + fix + "`"
	}
	switch {
	case built.IsZero():
		c.warn("%s is missing%s", what, fix)
	case source.After(built.Add(2 * time.Second)):
		c.warn("%s is older than its source (changed %s)%s", what, source.Local().Format("Jan 2 15:04"), fix)
	default:
		c.ok("%s is up to date", what)
	}
}

// newest returns the latest modification time of any file under root.
func newest(root string) time.Time {
	var latest time.Time
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	return latest
}

// realSQSURL matches a queue URL on AWS (sqs.<region>.amazonaws.com or the
// legacy <region>.queue.amazonaws.com).
var realSQSURL = regexp.MustCompile(`^https://(sqs\.[a-z0-9-]+|[a-z0-9-]+\.queue)\.amazonaws\.com(\.cn)?/\d+/`)
