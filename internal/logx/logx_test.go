package logx

import (
	"io"
	"os"
	"strings"
	"testing"
)

// A value from a request (a key, a path, a header) could carry escape
// sequences that retitle or rewrite the terminal localaws logs to.
func TestRequestValuesCannotDriveTheTerminal(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout, colour = write, false
	Printf("s3", "PUT %s", "k\x1b]0;pwned\x07\x1b[2J\rfake line\n\u009b31m\tend")
	Warnf("s3", "%s", "\x1b[1A")
	os.Stdout = stdout
	write.Close()
	out, _ := io.ReadAll(read)

	if strings.ContainsAny(string(out), "\x1b\x07\r\u009b") || strings.Count(string(out), "\n") != 2 {
		t.Fatalf("control characters reached the terminal: %q", out)
	}
	for _, want := range []string{`k\x1b]0;pwned\x07\x1b[2J\x0dfake line\x0a\x9b31m` + "\tend", `WARNING \x1b[1A`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
}
