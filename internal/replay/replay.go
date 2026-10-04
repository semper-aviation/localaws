// Package replay records partner API responses and plays them back, so
// lookups (flight times, pricing partners, FlightAware) are repeatable and
// work offline. Each proxied service is an env var holding its base URL;
// functions and the API get http://127.0.0.1:<port>/_replay/<VAR> instead.
//
// Modes: auto (play back, record what is missing), replay (play back only),
// record (always call the service and save), passthrough (call, don't save).
package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/semper-aviation/localaws/internal/logx"
)

// Modes.
const (
	Auto        = "auto"
	Replay      = "replay"
	Record      = "record"
	Passthrough = "passthrough"
)

// Service is one proxied env var.
type Service struct {
	Var       string `json:"var"`
	Upstream  string `json:"upstream"`
	Mode      string `json:"mode"`
	MatchBody bool   `json:"matchBody"`
}

// Cassette is one recorded exchange.
type Cassette struct {
	RecordedAt time.Time         `json:"recordedAt"`
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Query      string            `json:"query,omitempty"`
	Body       string            `json:"requestBody,omitempty"`
	Status     int               `json:"status"`
	Headers    map[string]string `json:"headers"`
	Response   string            `json:"response"`
	Base64     bool              `json:"base64,omitempty"`
}

// Proxy serves /_replay/<VAR>/...
type Proxy struct {
	dir      string
	client   *http.Client
	mu       sync.Mutex
	services map[string]*Service
	defaults map[string]string
	OnChange func()
}

// New returns a proxy storing cassettes under dir.
func New(dir string) (*Proxy, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Proxy{dir: dir, client: &http.Client{Timeout: 2 * time.Minute}, services: map[string]*Service{}, defaults: map[string]string{}}, nil
}

// Add registers a service.
func (p *Proxy) Add(s Service) {
	if s.Mode == "" {
		s.Mode = Auto
	}
	p.mu.Lock()
	p.services[s.Var] = &s
	p.defaults[s.Var] = s.Mode
	p.mu.Unlock()
}

// Services lists registered services with their recording counts.
func (p *Proxy) Services() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.services))
	for n := range p.services {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		s := p.services[n]
		entries, _ := os.ReadDir(filepath.Join(p.dir, n))
		out = append(out, map[string]any{"var": n, "upstream": s.Upstream, "mode": s.Mode, "matchBody": s.MatchBody, "recordings": len(entries)})
	}
	return out
}

// SetMode changes one service's mode ("all" for every one).
func (p *Proxy) SetMode(name, mode string) error {
	switch mode {
	case Auto, Replay, Record, Passthrough:
	default:
		return fmt.Errorf("mode must be auto, replay, record or passthrough")
	}
	p.mu.Lock()
	if name == "all" {
		for _, s := range p.services {
			s.Mode = mode
		}
	} else if s, ok := p.services[name]; ok {
		s.Mode = mode
	} else {
		p.mu.Unlock()
		return fmt.Errorf("no replay service %s", name)
	}
	p.mu.Unlock()
	if p.OnChange != nil {
		p.OnChange()
	}
	return nil
}

// Snapshot persists modes changed at runtime.
func (p *Proxy) Snapshot() any {
	p.mu.Lock()
	defer p.mu.Unlock()
	modes := map[string]string{}
	for n, s := range p.services {
		modes[n] = s.Mode
	}
	return modes
}

// Restore loads modes saved by Snapshot.
func (p *Proxy) Restore(raw []byte) error {
	var modes map[string]string
	if err := json.Unmarshal(raw, &modes); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for n, m := range modes {
		if s, ok := p.services[n]; ok {
			s.Mode = m
		}
	}
	return nil
}

// Reset deletes every recording and restores the configured modes.
func (p *Proxy) Reset() {
	_ = p.Clear("all")
	p.mu.Lock()
	for n, s := range p.services {
		s.Mode = p.defaults[n]
	}
	p.mu.Unlock()
	if p.OnChange != nil {
		p.OnChange()
	}
}

// Clear deletes a service's recordings ("all" for every one).
func (p *Proxy) Clear(name string) error {
	if name == "all" {
		return os.RemoveAll(p.dir)
	}
	if strings.ContainsAny(name, `/\.`) {
		return fmt.Errorf("bad service name")
	}
	return os.RemoveAll(filepath.Join(p.dir, name))
}

// URL is what a function or the API should use for a service.
func URL(base, name, upstream string) string {
	u := base + "/_replay/" + name
	if strings.HasSuffix(upstream, "/") {
		u += "/"
	}
	return u
}

// IsLocal reports whether a URL already points at localaws (so it cannot
// be the upstream).
func IsLocal(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := u.Hostname()
	ip := net.ParseIP(h)
	return (h == "localhost" || (ip != nil && ip.IsLoopback())) && strings.Contains(u.Path, "/_replay/")
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/_replay/")
	name, path, _ := strings.Cut(rest, "/")
	p.mu.Lock()
	svc, ok := p.services[name]
	var s Service
	if ok {
		s = *svc
	}
	p.mu.Unlock()
	if !ok {
		http.Error(w, "localaws: no replay service "+name, http.StatusNotFound)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 20*1024*1024))
	path = "/" + path
	if path == "/" && !strings.HasSuffix(r.URL.Path, "/") {
		path = ""
	}
	key := cassetteKey(r.Method, path, r.URL.RawQuery, body, s.MatchBody)
	file := filepath.Join(p.dir, name, key+".json")

	if s.Mode == Auto || s.Mode == Replay {
		if c, err := load(file); err == nil {
			logx.Printf("replay", "%s %s%s → %d (recorded %s)", r.Method, name, path, c.Status, c.RecordedAt.Format("Jan 2"))
			writeCassette(w, c)
			return
		}
		if s.Mode == Replay {
			msg := fmt.Sprintf("localaws replay: no recording of %s %s%s; set the mode to auto or record to fetch it", r.Method, name, path)
			logx.Warnf("replay", "%s", msg)
			http.Error(w, msg, http.StatusBadGateway)
			return
		}
	}
	if s.Upstream == "" {
		msg := fmt.Sprintf("localaws replay: %s has no upstream URL; set it in localaws.json replay.%s.upstream", name, name)
		http.Error(w, msg, http.StatusBadGateway)
		return
	}
	c, err := p.forward(r, s, path, body)
	if err != nil {
		logx.Errorf("replay", "%s %s%s: %v", r.Method, name, path, err)
		http.Error(w, "localaws replay: "+err.Error(), http.StatusBadGateway)
		return
	}
	if s.Mode != Passthrough && c.Status < 500 {
		if err := save(file, c); err != nil {
			logx.Warnf("replay", "saving recording: %v", err)
		}
	}
	logx.Printf("replay", "%s %s%s → %d (%s from %s)", r.Method, name, path, c.Status, s.Mode, s.Upstream)
	writeCassette(w, c)
}

func (p *Proxy) forward(r *http.Request, s Service, path string, body []byte) (Cassette, error) {
	target := strings.TrimSuffix(s.Upstream, "/") + path
	if path == "" {
		target = s.Upstream
	}
	if r.URL.RawQuery != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
	if err != nil {
		return Cassette{}, err
	}
	for k, v := range r.Header {
		switch strings.ToLower(k) {
		case "host", "connection", "content-length", "accept-encoding", "keep-alive", "transfer-encoding":
			continue
		}
		req.Header[k] = v
	}
	res, err := p.client.Do(req)
	if err != nil {
		return Cassette{}, err
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(res.Body, 50*1024*1024))
	if err != nil {
		return Cassette{}, err
	}
	c := Cassette{
		RecordedAt: time.Now(),
		Method:     r.Method,
		Path:       path,
		Query:      r.URL.RawQuery,
		Status:     res.StatusCode,
		Headers:    map[string]string{},
	}
	if len(body) > 0 {
		c.Body = truncate(string(body), 64*1024)
	}
	for _, h := range []string{"Content-Type", "Cache-Control", "Etag", "Last-Modified", "Location"} {
		if v := res.Header.Get(h); v != "" {
			c.Headers[h] = v
		}
	}
	if utf8.Valid(respBody) {
		c.Response = string(respBody)
	} else {
		c.Response, c.Base64 = base64.StdEncoding.EncodeToString(respBody), true
	}
	return c, nil
}

// cassetteKey identifies a request; credentials in headers never are part
// of it, so a recording is shared by anyone with the same request.
func cassetteKey(method, path, query string, body []byte, matchBody bool) string {
	values, _ := url.ParseQuery(query)
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%s\n", method, path, values.Encode())
	if matchBody {
		h.Write(canonicalJSON(body))
	}
	sum := h.Sum(nil)
	return strings.ToLower(method) + "-" + hex.EncodeToString(sum[:10])
}

// canonicalJSON re-encodes JSON with sorted keys so key order does not
// change the cassette; other bodies are used as they are.
func canonicalJSON(body []byte) []byte {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return body
	}
	out, _ := json.Marshal(v)
	return out
}

func load(file string) (Cassette, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return Cassette{}, err
	}
	var c Cassette
	if err := json.Unmarshal(raw, &c); err != nil {
		return Cassette{}, err
	}
	if c.Status == 0 {
		return Cassette{}, errors.New("empty cassette")
	}
	return c, nil
}

func save(file string, c Cassette) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, raw, 0o644)
}

func writeCassette(w http.ResponseWriter, c Cassette) {
	for k, v := range c.Headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("X-Localaws-Replay", c.RecordedAt.Format(time.RFC3339))
	w.WriteHeader(c.Status)
	if c.Base64 {
		raw, _ := base64.StdEncoding.DecodeString(c.Response)
		_, _ = w.Write(raw)
		return
	}
	_, _ = io.WriteString(w, c.Response)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Upstreams remembers each service's real URL, because once the API's env
// file points a variable at localaws the original is gone from it.
type Upstreams struct {
	path string
	mu   sync.Mutex
	urls map[string]string
}

// LoadUpstreams reads (or starts) the remembered upstreams.
func LoadUpstreams(path string) *Upstreams {
	u := &Upstreams{path: path, urls: map[string]string{}}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &u.urls)
	}
	return u
}

// Get returns a remembered upstream.
func (u *Upstreams) Get(name string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.urls[name]
}

// Remember saves a real (non-local) upstream.
func (u *Upstreams) Remember(name, upstream string) {
	if upstream == "" || IsLocal(upstream) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.urls[name] == upstream {
		return
	}
	u.urls[name] = upstream
	_ = os.MkdirAll(filepath.Dir(u.path), 0o755)
	raw, _ := json.MarshalIndent(u.urls, "", "  ")
	_ = os.WriteFile(u.path, raw, 0o644)
}
