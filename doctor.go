package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/pgbridge"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/server"
)

type checker struct{ problems int }

func (c *checker) ok(format string, args ...any) { fmt.Printf("  ✓ "+format+"\n", args...) }
func (c *checker) warn(format string, args ...any) {
	c.problems++
	fmt.Printf("  ! "+format+"\n", args...)
}

// doctor checks what most often makes a local run differ from AWS.
func doctor(local *config.Local, manifest *config.Manifest, cl *client) error {
	c := &checker{}
	repo := local.RepoRoot

	fmt.Println("Tooling")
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

	fmt.Println("Builds")
	missing := 0
	for _, fn := range manifest.Functions {
		module := fn.Handler[:strings.LastIndex(fn.Handler, ".")]
		if _, err := os.Stat(filepath.Join(repo, module+".js")); err != nil {
			missing++
		}
	}
	if missing > 0 {
		hint := ""
		if local.BuildCommand != "" {
			hint = " — run `" + local.BuildCommand + "`"
		}
		c.warn("%d of %d handlers are not built%s", missing, len(manifest.Functions), hint)
	} else {
		c.ok("all %d handlers are built", len(manifest.Functions))
	}
	for _, b := range local.Doctor.Builds {
		checkFresh(c, b.Name, newest(local.RepoPath(b.Sources)), newest(local.RepoPath(b.Output)), b.Fix)
	}
	if len(local.Doctor.ManifestSources) > 0 {
		var sources time.Time
		for _, src := range local.Doctor.ManifestSources {
			if t := newest(local.RepoPath(src)); t.After(sources) {
				sources = t
			}
		}
		manifestInfo, _ := os.Stat(local.Manifest)
		if manifestInfo != nil && sources.After(manifestInfo.ModTime()) {
			c.warn("the infrastructure changed after the manifest was generated — run `%s`", local.ManifestCommand)
		} else {
			c.ok("manifest is newer than its sources")
		}
	}

	fmt.Println("Environment")
	fileEnv := server.LoadEnvFiles(local, false)
	found := 0
	for _, f := range local.EnvFiles {
		if _, err := os.Stat(local.RepoPath(f)); err == nil {
			found++
			c.ok("reads %s", f)
		}
	}
	if found == 0 {
		c.warn("none of the env files exist (%s); functions get no secrets", strings.Join(local.EnvFiles, ", "))
	}
	services := server.ReplayServices(local, fileEnv, replay.LoadUpstreams(server.UpstreamsFile(local)))
	var notPointed []string
	for _, v := range server.ServiceEnv(local, services, false) {
		if fileEnv[v.Key] != v.Value {
			notPointed = append(notPointed, v.Key)
		}
	}
	if len(notPointed) > 0 {
		c.warn("the env files do not point at localaws for %d variable(s) (%s…) — `localaws env` prints the lines", len(notPointed), strings.Join(notPointed[:min(3, len(notPointed))], ", "))
	} else {
		c.ok("the env files point at localaws")
	}
	// SDK v3 sends to a QueueUrl's own host, so a real one reaches AWS.
	var realQueues []string
	for key, value := range fileEnv {
		if _, mapped := local.QueueURLEnv[key]; !mapped && realSQSURL.MatchString(value) {
			realQueues = append(realQueues, key)
		}
	}
	sort.Strings(realQueues)
	if len(realQueues) > 0 {
		c.warn("%s hold(s) a real SQS queue URL, which the SDK sends to AWS — add them to localaws.json queueUrlEnv", strings.Join(realQueues, ", "))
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
		c.warn("queueUrlEnv names queues no stack or extraQueues declares, so sends to them fail: %s", strings.Join(undeclared, ", "))
	}
	if len(local.Replay) > 0 {
		c.ok("%d of %d partner APIs can be recorded (the rest have no URL in the env files)", len(services), len(local.Replay))
	}
	if _, err := server.New(local, manifest, server.Options{NoPostgres: true}); err != nil {
		if strings.Contains(err.Error(), "production") {
			c.warn("%v", err)
		} else {
			c.warn("localaws cannot start: %v", err)
		}
	} else {
		c.ok("no function points at production (guard)")
	}

	fmt.Println("Server")
	status, err := cl.status()
	if err != nil {
		c.warn("not running at %s — `localaws serve`", local.BaseURL())
	} else {
		c.ok("running at %s (%d functions)", status.BaseURL, len(status.Functions))
		if status.Postgres == "" {
			c.warn("its postgres bridge is off, so database triggers do not invoke functions")
		}
	}

	fmt.Println("Database")
	url := local.Postgres.URL
	if url == "" {
		url, err = pgbridge.URLFromEnv(fileEnv)
	}
	if err != nil {
		c.warn("no database configured: %v", err)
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
		fmt.Println("\nAll good.")
	} else {
		fmt.Printf("\n%d thing(s) to look at.\n", c.problems)
	}
	return nil
}

func major(version string) string {
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	m, _, _ := strings.Cut(v, ".")
	return m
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
