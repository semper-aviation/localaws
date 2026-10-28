package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseDotenv(t *testing.T) {
	content := "# comment\n" +
		"PLAIN=value\n" +
		"export EXPORTED=yes\n" +
		"SPACED = padded  \n" +
		"INLINE=kept # dropped\n" +
		"SINGLE='a # not a comment'\n" +
		"DOUBLE=\"line1\\nline2\"\n" +
		"MULTI=\"-----BEGIN KEY-----\nabc\n-----END KEY-----\"\n" +
		"EMPTY=\n" +
		"URL=postgres://u:p@h:5432/db?sslmode=disable\n"
	want := map[string]string{
		"PLAIN":    "value",
		"EXPORTED": "yes",
		"SPACED":   "padded",
		"INLINE":   "kept",
		"SINGLE":   "a # not a comment",
		"DOUBLE":   "line1\nline2",
		"MULTI":    "-----BEGIN KEY-----\nabc\n-----END KEY-----",
		"EMPTY":    "",
		"URL":      "postgres://u:p@h:5432/db?sslmode=disable",
	}
	if got := ParseDotenv(content); !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseDotenv =\n%q\nwant\n%q", got, want)
	}
}

// Find walked to / so a localaws.json planted in /tmp (it runs node and
// build commands) was used from any directory below it.
func TestFindStopsAtTheRepositoryOrHome(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	write := func(path string) {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, []byte("{}"), 0o644)
	}
	write(filepath.Join(root, "localaws.json")) // planted above everything
	write(filepath.Join(root, "repo", ".git", "HEAD"))
	write(filepath.Join(root, "repo", "tools", "localaws", "localaws.json"))
	_ = os.MkdirAll(filepath.Join(root, "repo", "apps", "api"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "bare", "sub"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "bare", ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "home", "me", "work"), 0o755)
	write(filepath.Join(root, "home", "me", "localaws.json"))
	_ = os.MkdirAll(filepath.Join(root, "other"), 0o755)
	t.Setenv("HOME", filepath.Join(root, "home", "me"))

	cases := []struct {
		name, cwd, want string
	}{
		{"a repository's own config, from below", "repo/apps/api", "repo/tools/localaws/localaws.json"},
		{"not past the repository root", "bare/sub", ""},
		{"up to the home directory outside a repository", "home/me/work", "home/me/localaws.json"},
		{"only the working directory outside both", "other", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Chdir(filepath.Join(root, c.cwd))
			got, err := Find()
			switch {
			case c.want == "" && err == nil:
				t.Fatalf("found %s", got)
			case c.want != "" && got != filepath.Join(root, c.want):
				t.Fatalf("found %q (%v), want %s", got, err, c.want)
			}
		})
	}
}

func TestOverlaysMergeOntoLocalawsJSON(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	main := write("localaws.json", `{
  // the repository's own
  "port": 4566,
  "envDefaults": {"TZ": "UTC", "DROP": "x"},
  "intercept": {"unknown": "warn", "hosts": {"api.stripe.com": "stripe"}},
  "localHosts": ["api"]
}`)
	first := write("one.json", `{
  // the workspace's
  "envDefaults": {"CKO_SUBDOMAIN": "localaws", "DROP": null},
  "intercept": {"hosts": {"*.api.sandbox.checkout.com": "allow"}},
  "localHosts": ["web"]
}`)
	second := write("two.json", `{"intercept": {"hosts": {"*.api.sandbox.checkout.com": "stripe"}}}`)
	t.Setenv("LOCALAWS_OVERLAY", first+string(filepath.ListSeparator)+second)

	local, err := LoadLocal(main)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(local.EnvDefaults, map[string]string{"TZ": "UTC", "CKO_SUBDOMAIN": "localaws"}) {
		t.Errorf("envDefaults = %v", local.EnvDefaults)
	}
	if local.Intercept.Hosts["api.stripe.com"] != "stripe" || local.Intercept.Hosts["*.api.sandbox.checkout.com"] != "stripe" || local.Intercept.Unknown != "warn" {
		t.Errorf("intercept = %+v", local.Intercept)
	}
	if !reflect.DeepEqual(local.LocalHosts, []string{"web"}) {
		t.Errorf("localHosts = %v, want the overlay's array in place of the file's", local.LocalHosts)
	}
	if local.Port != 4566 {
		t.Errorf("port = %d", local.Port)
	}

	t.Setenv("LOCALAWS_OVERLAY", filepath.Join(dir, "missing.json"))
	if _, err := LoadLocal(main); err == nil || !strings.Contains(err.Error(), "overlay") {
		t.Errorf("a missing overlay: %v", err)
	}
	t.Setenv("LOCALAWS_OVERLAY", write("bad.json", `{"intercept": {"hosts": {"x.test": "nosuchfake"}}}`))
	if _, err := LoadLocal(main); err == nil {
		t.Error("an overlay naming an unknown fake was accepted")
	}
}
