// Package intercept routes a Node process's outbound HTTP to localaws by host
// name, so the code needs no base-URL overrides. Its preload (intercept.cjs)
// is required into every function process and into commands started with
// `localaws run`; this package validates the config and builds the settings
// the preload reads from LOCALAWS_INTERCEPT.
package intercept

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

//go:embed intercept.cjs
var preload []byte

// EnvVar holds the preload's settings as JSON.
const EnvVar = "LOCALAWS_INTERCEPT"

// FileName is the preload's name in the data directory's runtime folder.
const FileName = "intercept.cjs"

// Headers the preload adds to a request it sends to localaws.
const (
	HeaderOriginalHost = "X-Localaws-Original-Host"
	HeaderTarget       = "X-Localaws-Target"
	HeaderProcess      = "X-Localaws-Process"
)

// Unknown-host policies.
const (
	Allow = "allow"
	Warn  = "warn"
	Block = "block"
)

// CheckUnknown reports whether policy is one localaws knows ("" means warn).
func CheckUnknown(policy string) error {
	switch policy {
	case "", Allow, Warn, Block:
		return nil
	}
	return fmt.Errorf("unknown is %q; use allow, warn or block", policy)
}

// Rule kinds the preload acts on.
const (
	kindLocal  = "local"
	kindTwilio = "twilio"
	kindS3     = "s3"
	kindAllow  = "allow"
	kindBlock  = "block"
)

// kinds are the fakes whose requests the preload rewrites its own way,
// rather than only putting the mount before the path: Twilio's mount is
// followed by the product (the host's first label), as the fake routes it;
// S3 becomes path-style.
var kinds = map[string]string{
	"twilio": kindTwilio,
	"s3":     kindS3,
}

// Rule routes the hosts matching Host; with a Path, only requests whose path
// starts with it.
type Rule struct {
	Host   string `json:"host"`
	Path   string `json:"path,omitempty"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
	Prefix string `json:"prefix,omitempty"`
}

// Rewrite replaces From with To in the bodies of the responses a process
// serves; an empty To is From's bucket on local S3.
type Rewrite struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

// Config is what the preload reads.
type Config struct {
	Base string `json:"base"`
	// Route is false without an intercept section: the preload then only
	// keeps Env over dotenv's and sends buckets on Base's own host
	// (BaseS3Bucket) to localaws's S3.
	Route   bool      `json:"route"`
	Unknown string    `json:"unknown"`
	AWS     bool      `json:"aws"`
	Rules   []Rule    `json:"rules"`
	Rewrite []Rewrite `json:"rewrite,omitempty"`
	// Env is set again after dotenv runs; a nil value is unset.
	Env     map[string]*string `json:"env,omitempty"`
	Process string             `json:"process,omitempty"`
}

// Encode is the value of LOCALAWS_INTERCEPT.
func (c Config) Encode() string {
	sort.SliceStable(c.Rules, func(i, j int) bool { return before(c.Rules[i], c.Rules[j]) })
	raw, _ := json.Marshal(c)
	return string(raw)
}

// before orders rules as the preload tries them: an exact host before a
// pattern, more literal labels first, then the longer path prefix.
func before(a, b Rule) bool {
	wa, wb := strings.Contains(a.Host, "*"), strings.Contains(b.Host, "*")
	if wa != wb {
		return !wa
	}
	if la, lb := literalLabels(a.Host), literalLabels(b.Host); la != lb {
		return la > lb
	}
	if len(a.Path) != len(b.Path) {
		return len(a.Path) > len(b.Path)
	}
	return a.Host < b.Host
}

func literalLabels(p string) int {
	n := 0
	for _, l := range strings.Split(p, ".") {
		if l != "*" {
			n++
		}
	}
	return n
}

var label = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?|_[a-z0-9-]+)$`)

// SplitPattern splits an intercept.hosts key into its host pattern and the
// path prefix it is limited to ("www.googleapis.com/oauth2/").
func SplitPattern(key string) (host, path string, err error) {
	host, rest, scoped := strings.Cut(key, "/")
	if scoped {
		path = "/" + rest
	}
	return host, path, CheckPattern(host)
}

// CheckPattern validates a host pattern: a host name, where a "*" label
// stands for one label, or for one or more as the first label.
func CheckPattern(p string) error {
	if p == "" {
		return errors.New("a host pattern is empty")
	}
	if p != strings.ToLower(p) {
		return fmt.Errorf("host %q must be lower case", p)
	}
	labels := strings.Split(p, ".")
	if len(labels) < 2 {
		return fmt.Errorf("host %q needs a domain (example.com, *.example.com)", p)
	}
	literal := 0
	for _, l := range labels {
		if l == "*" {
			continue
		}
		if !label.MatchString(l) {
			return fmt.Errorf("host %q: %q is not a host name label (a \"*\" must be a whole label)", p, l)
		}
		literal++
	}
	if literal < 2 {
		return fmt.Errorf("host %q matches too much; name at least the domain", p)
	}
	return nil
}

// Match reports whether host matches pattern, as the preload matches it.
func Match(pattern, host string) bool {
	p := strings.Split(pattern, ".")
	h := strings.Split(strings.TrimSuffix(strings.ToLower(host), "."), ".")
	var at func(pi, hi int) bool
	at = func(pi, hi int) bool {
		if pi == len(p) {
			return hi == len(h)
		}
		if hi >= len(h) {
			return false
		}
		if p[pi] == "*" && pi == 0 {
			for k := hi + 1; k <= len(h)-(len(p)-1); k++ {
				if at(1, k) {
					return true
				}
			}
			return false
		}
		if p[pi] != "*" && p[pi] != h[hi] {
			return false
		}
		return h[hi] != "" && at(pi+1, hi+1)
	}
	return at(0, 0)
}

// Targets says which fakes, hooks and replay services exist.
type Targets struct {
	// Fakes maps each fake's name to the path the server serves it under
	// (config.FakeMounts, the one list of fakes).
	Fakes  map[string]string
	Hook   func(name string) bool
	Replay func(name string) bool
}

// ParseTarget turns a localaws.json intercept.hosts entry into a rule: key
// is a host pattern, optionally with a path prefix; target is a fake's name,
// hook:<name>, replay:<service>, allow or block.
func ParseTarget(key, target string, known Targets) (Rule, error) {
	host, path, err := SplitPattern(key)
	if err != nil {
		return Rule{}, err
	}
	r := Rule{Host: host, Path: path, Target: target}
	switch {
	case target == Allow:
		r.Kind = kindAllow
	case target == Block:
		r.Kind = kindBlock
	case strings.HasPrefix(target, "hook:"):
		name := strings.TrimPrefix(target, "hook:")
		if !validName(name) {
			return r, fmt.Errorf("%q needs a hook name (hook:<name>)", target)
		}
		if known.Hook != nil && !known.Hook(name) {
			return r, fmt.Errorf("%q names no hook; add it to hooks (\"%s\": {}) or hookUrlEnv", target, name)
		}
		r.Kind, r.Prefix = kindLocal, "/_hooks/"+name
	case strings.HasPrefix(target, "replay:"):
		name := strings.TrimPrefix(target, "replay:")
		if !validName(name) {
			return r, fmt.Errorf("%q needs a replay service (replay:<service>)", target)
		}
		if known.Replay != nil && !known.Replay(name) {
			return r, fmt.Errorf("%q names no replay service; add replay.%s", target, name)
		}
		r.Kind, r.Prefix = kindLocal, "/_replay/"+name
	default:
		mount, ok := known.Fakes[target]
		if !ok {
			names := make([]string, 0, len(known.Fakes))
			for n := range known.Fakes {
				names = append(names, n)
			}
			sort.Strings(names)
			return r, fmt.Errorf("%q is not a target; use a fake (%s), hook:<name>, replay:<service>, allow or block", target, strings.Join(names, ", "))
		}
		r.Kind, r.Prefix = kindLocal, mount
		if k, ok := kinds[target]; ok {
			r.Kind = k
		}
	}
	return r, nil
}

// ReplayRule routes a replay service's hosts to it.
func ReplayRule(pattern, service string) Rule {
	return Rule{Host: pattern, Target: "replay:" + service, Kind: kindLocal, Prefix: "/_replay/" + service}
}

var nameChars = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func validName(s string) bool { return nameChars.MatchString(s) && !strings.Contains(s, "..") }

// s3Host matches S3 hosts, with the bucket in the first group for a
// virtual-hosted one. Mirrors S3_HOST in intercept.cjs.
var s3Host = regexp.MustCompile(`^(?:(.+)\.)?s3(?:[.-][a-z0-9-]+)*\.amazonaws\.com(?:\.cn)?$`)

// S3Bucket returns the bucket a virtual-hosted S3 host names; ok is whether
// host is an S3 host at all.
func S3Bucket(host string) (bucket string, ok bool) {
	m := s3Host.FindStringSubmatch(strings.ToLower(host))
	if m == nil {
		return "", false
	}
	return m[1], true
}

// bucketName is the shape of an S3 bucket name (3 to 63 lower-case letters,
// digits, dots and hyphens).
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// BaseS3Bucket returns the bucket a request to localaws's own endpoint names
// virtual-hosted style. Given AWS_ENDPOINT_URL_S3=http://localaws:4566, the
// AWS SDK asks for <bucket>.localaws:4566 unless it is told to use path
// style, and presigned URLs have the same host. hostport is the request's
// host and port (a Host header); base is localaws's base URL. Only base's
// port counts, so another app on a .localhost name is not taken for a
// bucket. Mirrors baseS3 in intercept.cjs.
func BaseS3Bucket(hostport, base string) (string, bool) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return "", false
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = hostport, ""
	}
	if port == "" {
		port = "80"
	}
	if port != portOf(u) {
		return "", false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	bucket, ok := strings.CutSuffix(host, "."+strings.ToLower(u.Hostname()))
	if !ok || !bucketName.MatchString(bucket) {
		return "", false
	}
	return bucket, true
}

func portOf(u *url.URL) string {
	switch {
	case u.Port() != "":
		return u.Port()
	case u.Scheme == "https":
		return "443"
	}
	return "80"
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Expand replaces ${VAR} with lookup's value; ok is false when one is unset.
func Expand(s string, lookup func(string) string) (string, bool) {
	ok := true
	out := envRef.ReplaceAllStringFunc(s, func(ref string) string {
		v := lookup(envRef.FindStringSubmatch(ref)[1])
		if v == "" {
			ok = false
		}
		return v
	})
	return out, ok
}

// CheckRewrite validates a rewriteResponses entry; variables stand for a
// sample value.
func CheckRewrite(r Rewrite) error {
	from, _ := Expand(r.From, func(string) string { return "sample" })
	u, err := url.Parse(from)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("from %q must be a URL prefix (https://…)", r.From)
	}
	if r.To != "" {
		return nil
	}
	if bucket, ok := S3Bucket(u.Hostname()); !ok || (bucket == "" && strings.Trim(u.Path, "/") == "") {
		return fmt.Errorf("from %q is not an S3 bucket URL, so it needs a to", r.From)
	}
	return nil
}

// Write puts the preload in dir (the data directory's runtime folder) and
// returns its path. It is replaced atomically: running processes may be
// reading it.
func Write(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, FileName)
	if current, err := os.ReadFile(path); err == nil && string(current) == string(preload) {
		return path, nil
	}
	tmp, err := os.CreateTemp(dir, FileName+".*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(preload); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return path, nil
}

// NodeOptions appends --require <path> to NODE_OPTIONS, quoting the path
// when it has spaces (Node reads NODE_OPTIONS with shell-like quoting).
func NodeOptions(existing, path string) string {
	arg := path
	if strings.ContainsAny(path, " \t\"\\") {
		arg = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
	}
	require := "--require " + arg
	if strings.Contains(existing, require) {
		return existing
	}
	if strings.TrimSpace(existing) == "" {
		return require
	}
	return existing + " " + require
}
