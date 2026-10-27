package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/semper-aviation/localaws/internal/server"
)

// client talks to a running server.
type client struct {
	base string
	// dataDir is this config's data directory. Another checkout's server can
	// hold the same port; its dataDir tells them apart. "" skips the check.
	dataDir string
	// stderr receives the warning a read from another checkout's server
	// gets (os.Stderr when nil).
	stderr io.Writer

	ownerChecked bool
	ownerErr     error
}

// errNotRunning is what every call answers when nothing listens on the port.
var errNotRunning = errors.New("localaws is not running")

func (c *client) do(method, path string, body io.Reader, headers map[string]string, out any) (*http.Response, error) {
	if err := c.checkOwner(method != http.MethodGet); err != nil {
		return nil, err
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := (&http.Client{Timeout: 20 * time.Minute}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w at %s (start it with `localaws serve`)", errNotRunning, c.base)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 400 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Error + e.Message
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return res, fmt.Errorf("%s", msg)
	}
	if buf, ok := out.(*[]byte); ok {
		*buf = raw
	} else if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return res, err
		}
	}
	return res, nil
}

// checkOwner refuses a change to (and warns on a read from) a server that
// keeps its state somewhere else: another checkout's localaws on this port.
func (c *client) checkOwner(mutating bool) error {
	if c.dataDir == "" {
		return nil
	}
	if !c.ownerChecked {
		c.ownerChecked = true
		if owner := serverDataDir(c.base); owner != "" && !samePath(owner, c.dataDir) {
			c.ownerErr = fmt.Errorf("the localaws at %s belongs to another checkout (its state is in %s, this config's in %s); stop it, or give this config another port", c.base, owner, c.dataDir)
			if !mutating {
				w := c.stderr
				if w == nil {
					w = os.Stderr
				}
				fmt.Fprintln(w, "localaws: warning:", c.ownerErr)
			}
		}
	}
	if mutating {
		return c.ownerErr
	}
	return nil
}

// serverDataDir is the data directory of the server at base, "" when none
// answers (the request itself then reports that).
func serverDataDir(base string) string {
	res, err := (&http.Client{Timeout: 5 * time.Second}).Get(base + "/_localaws/api/status")
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var s struct {
		DataDir string `json:"dataDir"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&s) != nil {
		return ""
	}
	return s.DataDir
}

// samePath compares two directories, following symlinks (/tmp and
// /private/tmp on macOS).
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// post sends a JSON body to the internal API.
func (c *client) post(path string, body any, out any) error {
	raw, _ := json.Marshal(body)
	_, err := c.do(http.MethodPost, path, bytes.NewReader(raw), map[string]string{"Content-Type": "application/json"}, out)
	return err
}

func (c *client) get(path string, out any) error {
	_, err := c.do(http.MethodGet, path, nil, nil, out)
	return err
}

// del sends a DELETE to the internal API.
func (c *client) del(path string, out any) error {
	_, err := c.do(http.MethodDelete, path, nil, nil, out)
	return err
}

func (c *client) status() (server.Status, error) {
	var s server.Status
	err := c.get("/_localaws/api/status", &s)
	return s, err
}

func table(header string, rows func(w *tabwriter.Writer)) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, header)
	rows(w)
	return w.Flush()
}

// readPayload reads "@file" or returns the argument itself.
func readPayload(arg string) ([]byte, error) {
	if strings.HasPrefix(arg, "@") {
		return os.ReadFile(arg[1:])
	}
	return []byte(arg), nil
}

// splitFlags separates `--name value` flags (named in withValue) and bare
// `--flag`s from positional arguments, wherever they appear.
func splitFlags(args []string, withValue ...string) (map[string]string, []string) {
	flags := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") || (strings.HasPrefix(a, "-") && len(a) == 2) {
			name := strings.TrimLeft(a, "-")
			takesValue := false
			for _, v := range withValue {
				if v == name {
					takesValue = true
				}
			}
			if takesValue && i+1 < len(args) {
				flags[name] = args[i+1]
				i++
			} else {
				flags[name] = "true"
			}
			continue
		}
		positional = append(positional, a)
	}
	return flags, positional
}

func prettyJSON(raw []byte) string {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}

func shortTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	if time.Since(t) > 20*time.Hour {
		return t.Local().Format("Jan 2 15:04")
	}
	return t.Local().Format("15:04:05")
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
