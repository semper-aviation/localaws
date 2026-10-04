package config

import (
	"os"
	"path/filepath"
	"reflect"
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
