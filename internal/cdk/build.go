package cdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/semper-aviation/localaws/internal/config"
)

// importerVersion changes when the importer would write a different
// manifest from the same templates, so an upgrade rebuilds the cache.
// TestImporterChangesAreWeighedForAVersionBump fails on any change to
// importer.go or assembly.go until it is weighed here.
// 2: an image's command falls back to the repository when its asset lacks it (#2).
const importerVersion = "2"

// buildRecord is what the last successful build was made from, kept next
// to the manifest it wrote.
type buildRecord struct {
	Settings string    `json:"settings"`
	Sources  string    `json:"sources"`
	BuiltAt  time.Time `json:"builtAt"`
}

func recordPath(local *config.Local) string {
	return filepath.Join(local.DataDir, "manifest.build.json")
}

// assemblyPath is where the last successful synth's output is kept: a zip
// asset staged into it may hold the handlers.
func assemblyPath(local *config.Local) string {
	return filepath.Join(local.DataDir, "cdk.out")
}

// Status is how the built manifest compares with what it was built from.
type Status struct {
	Built   bool
	BuiltAt time.Time
	Stale   bool
	// Reason says why it is stale.
	Reason string
}

// Check compares the built manifest with the settings and the
// infrastructure code (doctor.manifestSources) as they are now.
func Check(local *config.Local) (Status, error) {
	if local.Manifest.Synth == nil {
		return Status{}, errors.New("the manifest is a file, not built from a synth")
	}
	if _, err := os.Stat(local.Manifest.Path); err != nil {
		return Status{Stale: true, Reason: "it has not been built yet"}, nil
	}
	var record buildRecord
	raw, err := os.ReadFile(recordPath(local))
	if err == nil {
		err = json.Unmarshal(raw, &record)
	}
	if err != nil {
		return Status{Built: true, Stale: true, Reason: "there is no record of what it was built from"}, nil
	}
	status := Status{Built: true, BuiltAt: record.BuiltAt}
	if settings(local) != record.Settings {
		status.Stale, status.Reason = true, "manifest.synth (or this localaws) changed"
		return status, nil
	}
	sources, err := SourcesFingerprint(local)
	if err != nil {
		return status, err
	}
	if sources != record.Sources {
		status.Stale, status.Reason = true, "the infrastructure code changed"
	}
	return status, nil
}

// settings fingerprints everything besides the sources that decides what
// the manifest holds.
func settings(local *config.Local) string {
	s, _ := json.Marshal(local.Manifest.Synth)
	// The synth reads the secrets, so they can change what it writes.
	secrets, _ := json.Marshal(local.Secrets)
	h := sha256.New()
	for _, part := range []string{importerVersion, string(s), string(secrets), local.RepoRoot, local.AccountID, local.Region} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SourcesFingerprint fingerprints the files under doctor.manifestSources
// (and, with no command, the templates themselves) by path, size and
// modification time: cheap enough to poll, and any edit, checkout or pull
// changes it.
func SourcesFingerprint(local *config.Local) (string, error) {
	roots := append([]string{}, local.Doctor.ManifestSources...)
	if s := local.Manifest.Synth; s.Command == "" {
		roots = append(roots, s.Dir)
	}
	h := sha256.New()
	for _, src := range roots {
		root := local.RepoPath(src)
		fmt.Fprintf(h, "root %s\n", src)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == root && errors.Is(err, fs.ErrNotExist) {
					fmt.Fprintf(h, "missing\n")
					return nil
				}
				return err
			}
			if d.IsDir() {
				if name := d.Name(); p != root && (name == "node_modules" || name == ".git" || p == local.DataDir) {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil // removed while walking
			}
			rel, _ := filepath.Rel(root, p)
			fmt.Fprintf(h, "%s\x00%d\x00%d\n", rel, info.Size(), info.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// BuildError is a synth command that failed, with the end of its output
// and the AWS calls it was refused.
type BuildError struct {
	Command string
	Err     error
	Tail    string
	Refused []string
}

func (e *BuildError) Error() string {
	msg := fmt.Sprintf("the synth command failed (%v): %s", e.Err, e.Command)
	if e.Tail != "" {
		msg += "\n" + e.Tail
	}
	if len(e.Refused) > 0 {
		msg += "\n(localaws refused its calls to AWS: " + strings.Join(e.Refused, ", ") + ")"
	}
	return msg
}

func (e *BuildError) Unwrap() error { return e.Err }

// Build runs the synth command, reads its templates and writes the
// manifest (and a record of its sources) to the data directory. Nothing is
// replaced unless every step succeeds, so a failed build leaves the last
// good manifest in place.
func Build(ctx context.Context, local *config.Local) (*Manifest, error) {
	s := local.Manifest.Synth
	if s == nil {
		return nil, errors.New("the manifest is a file, not built from a synth")
	}
	dropEnv, err := regexp.Compile(s.DropEnv)
	if err != nil {
		return nil, err
	}
	if s.DropEnv == "" {
		dropEnv = nil
	}
	// Fingerprinted first: a change made while the synth runs makes the
	// next check rebuild rather than go unnoticed.
	sources, err := SourcesFingerprint(local)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(local.DataDir, 0o755); err != nil {
		return nil, err
	}
	usesOut := strings.Contains(s.Dir, config.SynthOut)
	var out string
	if usesOut {
		// A fresh directory per build: stale templates cannot be read, and two
		// builds at once (serve and `localaws manifest`) do not collide.
		if out, err = os.MkdirTemp(local.DataDir, "cdk.out.tmp-"); err != nil {
			return nil, err
		}
		defer os.RemoveAll(out)
	}
	var refused []string
	if s.Command != "" {
		if refused, err = runSynth(ctx, local, strings.ReplaceAll(s.Command, config.SynthOut, shellQuote(out))); err != nil {
			return nil, err
		}
	}
	generatedBy := "localaws, from " + s.Dir
	if s.Command != "" {
		generatedBy = "localaws, from `" + s.Command + "`"
	}
	opts := Options{
		HandlerEnv:  s.HandlerEnv,
		DropEnv:     dropEnv,
		Environment: s.Environment,
		Stacks:      s.Stacks,
		RepoRoot:    local.RepoRoot,
		AccountID:   local.AccountID,
		Region:      local.Region,
		GeneratedBy: generatedBy,
	}
	dir := local.RepoPath(strings.ReplaceAll(s.Dir, config.SynthOut, out))
	if usesOut {
		opts.AssemblyDir = local.RepoPath(strings.ReplaceAll(s.Dir, config.SynthOut, assemblyPath(local)))
	}
	m, err := Import(dir, opts)
	if err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		m.Warnings = append(m.Warnings, "the synth called AWS, and localaws refused: "+strings.Join(refused, ", "))
	}
	data, err := m.Marshal()
	if err != nil {
		return nil, err
	}
	if usesOut {
		_ = os.RemoveAll(assemblyPath(local))
		if err := os.Rename(out, assemblyPath(local)); err != nil {
			return nil, err
		}
	}
	if err := writeFileAtomic(local.Manifest.Path, data); err != nil {
		return nil, err
	}
	record, _ := json.Marshal(buildRecord{Settings: settings(local), Sources: sources, BuiltAt: time.Now().UTC()})
	if err := writeFileAtomic(recordPath(local), record); err != nil {
		return nil, err
	}
	return m, nil
}

// runSynth runs the command in its own process group, so cancelling stops
// the whole tree (yarn, then node, then cdk), and keeps the end of its output
// for the error. It sees only localaws's AWS (awsGuard).
func runSynth(ctx context.Context, local *config.Local, command string) (refused []string, err error) {
	guard, err := startAWSGuard(local)
	if err != nil {
		return nil, err
	}
	defer guard.close()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = local.RepoRoot
	cmd.Env = guard.environ(local)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr tailBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tail := stderr.lines(20)
		if tail == "" {
			tail = stdout.lines(20)
		}
		return nil, &BuildError{Command: command, Err: err, Tail: tail, Refused: guard.refusedCalls()}
	}
	return guard.refusedCalls(), nil
}

// tailBuffer keeps the last 64 KiB written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	const keep = 64 << 10
	t.b = append(t.b, p...)
	if len(t.b) > keep {
		t.b = append([]byte{}, t.b[len(t.b)-keep:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) lines(n int) string {
	lines := strings.Split(strings.TrimRight(string(bytes.ToValidUTF8(t.b, nil)), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Watch calls changed when the infrastructure code changes while serving,
// once the files have settled (a checkout touches many). Rebuilding is left
// to the developer: a synth takes a while and the server does not swap its
// functions, queues and rules mid-run.
func Watch(ctx context.Context, local *config.Local, every time.Duration, changed func()) {
	if len(local.Doctor.ManifestSources) == 0 {
		return
	}
	baseline, _ := SourcesFingerprint(local)
	last := baseline
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		now, err := SourcesFingerprint(local)
		if err != nil {
			continue
		}
		if now != baseline && now == last {
			changed()
			baseline = now
		}
		last = now
	}
}
