// Package replay records partner API responses and plays them back, so
// lookups (flight times, pricing partners, FlightAware) are repeatable and
// work offline. Each proxied service is an env var holding its base URL;
// functions and the API get http://127.0.0.1:<port>/_replay/<VAR> instead.
//
// Modes: auto (play back, record what is missing), replay (play back only),
// record (always call the service and save), passthrough (call, don't save).
//
// An AWS service (sigv4) is re-signed on the way out with the credentials
// localaws itself runs with: the caller signed for 127.0.0.1, and only
// localaws needs real credentials, and only to record.
package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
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

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/semper-aviation/localaws/internal/logx"
)

// Modes.
const (
	Auto        = "auto"
	Replay      = "replay"
	Record      = "record"
	Passthrough = "passthrough"
)

// CheckMode reports whether mode is one localaws knows ("" means auto).
func CheckMode(mode string) error {
	switch mode {
	case "", Auto, Replay, Record, Passthrough:
		return nil
	}
	return fmt.Errorf("mode %q must be auto, replay, record or passthrough", mode)
}

// Size limits: a body over them is refused rather than forwarded or
// recorded cut short.
var (
	maxRequestBody  = 20 << 20
	maxResponseBody = 50 << 20
)

// headerTimeout bounds the wait for an upstream's response headers only, so
// a long Bedrock generation or a stream can take as long as it needs.
var headerTimeout = 2 * time.Minute

// Service is one proxied env var.
type Service struct {
	Var       string `json:"var"`
	Upstream  string `json:"upstream"`
	Mode      string `json:"mode"`
	MatchBody bool   `json:"matchBody"`
	// SigV4 is the AWS signing name (e.g. "bedrock") for an AWS service.
	SigV4 string `json:"sigv4,omitempty"`
}

// failure is a scripted answer for a service's next requests.
type failure struct {
	Status    int `json:"status"`
	Remaining int `json:"remaining"`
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
	// Region signs AWS services whose upstream host does not name one.
	Region string
	// Credentials signs AWS services; nil loads the default chain (env,
	// profile, SSO) on first use.
	Credentials aws.CredentialsProvider
	OnChange    func()

	dir      string
	client   *http.Client
	mu       sync.Mutex
	services map[string]*Service
	defaults map[string]string
	failures map[string]*failure
	flights  map[string]*flight
}

// flight is one upstream call that concurrent identical requests in auto
// mode wait for instead of each calling the service.
type flight struct {
	done   chan struct{}
	answer answer
	err    error
}

// New returns a proxy storing cassettes under dir.
func New(dir string) (*Proxy, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	return &Proxy{
		dir:      dir,
		client:   &http.Client{Transport: transport},
		services: map[string]*Service{},
		defaults: map[string]string{},
		failures: map[string]*failure{},
		flights:  map[string]*flight{},
	}, nil
}

// Fail makes a service's next count requests answer status without
// reaching the recording or the service; status 0 stops it.
func (p *Proxy) Fail(name string, status, count int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.services[name]; !ok {
		return fmt.Errorf("no replay service %s", name)
	}
	if status == 0 {
		delete(p.failures, name)
		return nil
	}
	if status < 400 || status > 599 {
		return fmt.Errorf("status must be 400-599")
	}
	if count < 1 {
		count = 1
	}
	p.failures[name] = &failure{Status: status, Remaining: count}
	return nil
}

// takeFailure uses up one scripted failure.
func (p *Proxy) takeFailure(name string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.failures[name]
	if !ok {
		return 0, false
	}
	f.Remaining--
	if f.Remaining <= 0 {
		delete(p.failures, name)
	}
	return f.Status, true
}

// awsErrorTypes are what AWS services answer for each scripted status.
var awsErrorTypes = map[int]string{
	400: "ValidationException",
	403: "AccessDeniedException",
	404: "ResourceNotFoundException",
	408: "ModelTimeoutException",
	424: "ModelErrorException",
	429: "ThrottlingException",
	500: "InternalServerException",
	503: "ServiceUnavailableException",
}

func writeFailure(w http.ResponseWriter, s Service, status int) {
	message := fmt.Sprintf("localaws: scripted %d for %s", status, s.Var)
	if s.SigV4 == "" {
		http.Error(w, message, status)
		return
	}
	errorType := awsErrorTypes[status]
	if errorType == "" {
		errorType = "InternalServerException"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-Errortype", errorType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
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
		entry := map[string]any{"var": n, "upstream": s.Upstream, "mode": s.Mode, "matchBody": s.MatchBody, "recordings": countRecordings(filepath.Join(p.dir, n))}
		if f, ok := p.failures[n]; ok {
			entry["failing"] = *f
		}
		out = append(out, entry)
	}
	return out
}

// SetMode changes one service's mode ("all" for every one).
func (p *Proxy) SetMode(name, mode string) error {
	if mode == "" || CheckMode(mode) != nil {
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

// modeOverride is a mode set at runtime and the configured mode it
// replaced, so an edit to localaws.json since then wins over it.
type modeOverride struct {
	Mode       string `json:"mode"`
	Configured string `json:"configured"`
}

// Snapshot persists modes changed at runtime (only those).
func (p *Proxy) Snapshot() any {
	p.mu.Lock()
	defer p.mu.Unlock()
	overrides := map[string]modeOverride{}
	for n, s := range p.services {
		if s.Mode != p.defaults[n] {
			overrides[n] = modeOverride{Mode: s.Mode, Configured: p.defaults[n]}
		}
	}
	return overrides
}

// Restore applies overrides saved by Snapshot while the configured mode
// each replaced is still the configured one. Entries in the old format (a
// bare mode, with no record of what it overrode) are dropped.
func (p *Proxy) Restore(raw []byte) error {
	var saved map[string]json.RawMessage
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for n, entry := range saved {
		var o modeOverride
		if json.Unmarshal(entry, &o) != nil || o.Mode == "" || CheckMode(o.Mode) != nil {
			continue
		}
		if s, ok := p.services[n]; ok && p.defaults[n] == o.Configured {
			s.Mode = o.Mode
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

// Clear deletes a service's recordings; "all" (and nothing else, an empty
// name included) deletes every service's.
func (p *Proxy) Clear(name string) error {
	switch {
	case name == "all":
		return os.RemoveAll(p.dir)
	case name == "":
		return fmt.Errorf("name a replay service, or all")
	case strings.ContainsAny(name, `/\.`):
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
	// The escaped path, so %2F, %3F, %23 and %25 in an id reach the service
	// as the caller sent them.
	escaped := r.URL.EscapedPath()
	rest := strings.TrimPrefix(escaped, "/_replay/")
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
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(maxRequestBody)+1))
	if err != nil {
		http.Error(w, "localaws replay: reading the request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body) > maxRequestBody {
		msg := fmt.Sprintf("localaws replay: the request body to %s is over %d MiB; it is not forwarded or recorded cut short", name, maxRequestBody>>20)
		logx.Warnf("replay", "%s", msg)
		http.Error(w, msg, http.StatusRequestEntityTooLarge)
		return
	}
	path = "/" + path
	if path == "/" && !strings.HasSuffix(escaped, "/") {
		path = ""
	}
	if status, failing := p.takeFailure(name); failing {
		logx.Warnf("replay", "%s %s%s → %d (scripted failure)", r.Method, name, path, status)
		writeFailure(w, s, status)
		return
	}
	key := cassetteKey(r.Method, path, r.URL.RawQuery, r.Header.Get("Content-Type"), body, s.MatchBody)
	file := filepath.Join(p.dir, name, key+".json")

	if s.Mode == Auto || s.Mode == Replay {
		if c, err := load(file); err == nil {
			logx.Printf("replay", "%s %s%s → %d (recorded %s)", r.Method, name, path, c.Status, c.RecordedAt.Format("Jan 2"))
			writeAnswer(w, cassetteAnswer(c))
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
	var a answer
	switch s.Mode {
	case Auto:
		a, err = p.fetchOnce(file, r, s, path, body)
	case Passthrough:
		a, err = p.forward(r, s, path, body)
	default:
		a, err = p.fetch(file, r, s, path, body)
	}
	if err != nil {
		logx.Errorf("replay", "%s %s%s: %v", r.Method, name, path, err)
		http.Error(w, "localaws replay: "+err.Error(), http.StatusBadGateway)
		return
	}
	logx.Printf("replay", "%s %s%s → %d (%s from %s)", r.Method, name, path, a.cassette.Status, s.Mode, s.Upstream)
	writeAnswer(w, a)
}

// unrecorded are statuses that say nothing lasting about the request: a
// throttle, a timeout or a credentials problem would otherwise be played
// back for good (and, in record mode, replace a good recording).
var unrecorded = map[int]bool{
	http.StatusUnauthorized:      true,
	http.StatusForbidden:         true,
	http.StatusProxyAuthRequired: true,
	http.StatusRequestTimeout:    true,
	http.StatusTooManyRequests:   true,
}

func recordable(status int) bool { return status < 500 && !unrecorded[status] }

// fetch calls the service and records the answer when it is worth keeping;
// otherwise any existing recording stays.
func (p *Proxy) fetch(file string, r *http.Request, s Service, path string, body []byte) (answer, error) {
	a, err := p.forward(r, s, path, body)
	if err != nil {
		return answer{}, err
	}
	if !recordable(a.cassette.Status) {
		logx.Warnf("replay", "%s %s%s answered %d; not recorded", r.Method, s.Var, path, a.cassette.Status)
		return a, nil
	}
	if err := save(file, a.cassette); err != nil {
		logx.Warnf("replay", "saving recording: %v", err)
	}
	return a, nil
}

// fetchOnce is fetch for auto mode, where concurrent identical requests
// share one upstream call.
func (p *Proxy) fetchOnce(file string, r *http.Request, s Service, path string, body []byte) (answer, error) {
	p.mu.Lock()
	if f, ok := p.flights[file]; ok {
		p.mu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			return answer{}, r.Context().Err()
		}
		if f.err == nil {
			return f.answer, nil
		}
		// The first caller's failure may be its own (it went away); try
		// for this one.
		return p.fetch(file, r, s, path, body)
	}
	f := &flight{done: make(chan struct{})}
	p.flights[file] = f
	p.mu.Unlock()
	// A call that finished between this request's lookup and now has
	// recorded it already.
	if c, err := load(file); err == nil {
		f.answer = cassetteAnswer(c)
	} else {
		f.answer, f.err = p.fetch(file, r, s, path, body)
	}
	p.mu.Lock()
	delete(p.flights, file)
	p.mu.Unlock()
	close(f.done)
	return f.answer, f.err
}

// answer is a response to pass back: the cassette that records it, every
// header to send and the body.
type answer struct {
	cassette Cassette
	header   http.Header
	body     []byte
}

// hopHeaders describe one connection or a body localaws re-frames, so
// they are never passed on.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length"}

// recordedHeaders are the response headers a recording keeps: those callers
// act on, without cookies or per-response noise. Every X-Amzn-* header is
// kept too (error type, request id, Bedrock metadata the SDKs read).
var recordedHeaders = []string{"Content-Type", "Content-Encoding", "Content-Disposition", "Cache-Control", "Etag", "Last-Modified", "Location", "Link", "Retry-After"}

func (p *Proxy) forward(r *http.Request, s Service, path string, body []byte) (answer, error) {
	target, err := upstreamURL(s.Upstream, path, r.URL.RawQuery)
	if err != nil {
		return answer{}, fmt.Errorf("%s: %w", s.Var, err)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	for k, v := range r.Header {
		switch strings.ToLower(k) {
		case "host", "connection", "content-length", "accept-encoding", "keep-alive", "transfer-encoding":
			continue
		case "authorization", "x-amz-date", "x-amz-security-token", "x-amz-content-sha256":
			if s.SigV4 != "" {
				continue // signed for 127.0.0.1 with dummy credentials
			}
		}
		req.Header[k] = v
	}
	if s.SigV4 != "" {
		if err := p.sign(req, s, body); err != nil {
			return answer{}, err
		}
	}
	res, err := p.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(res.Body, int64(maxResponseBody)+1))
	if err != nil {
		return answer{}, err
	}
	if len(respBody) > maxResponseBody {
		return answer{}, fmt.Errorf("the response from %s is over %d MiB; it is not passed on or recorded cut short", s.Var, maxResponseBody>>20)
	}
	header := res.Header.Clone()
	for _, h := range header.Values("Connection") {
		for _, name := range strings.Split(h, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, h := range hopHeaders {
		header.Del(h)
	}
	// The transport asked for gzip itself and decoded it; any encoding
	// left is the one the stored body is in.
	if res.Uncompressed {
		header.Del("Content-Encoding")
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
	for k := range header {
		if strings.HasPrefix(k, "X-Amzn-") {
			c.Headers[k] = header.Get(k)
		}
	}
	for _, h := range recordedHeaders {
		if v := header.Get(h); v != "" {
			c.Headers[h] = v
		}
	}
	if utf8.Valid(respBody) {
		c.Response = string(respBody)
	} else {
		c.Response, c.Base64 = base64.StdEncoding.EncodeToString(respBody), true
	}
	return answer{cassette: c, header: header, body: respBody}, nil
}

// upstreamURL joins the upstream URL, the escaped path after the service
// name and the query.
func upstreamURL(upstream, path, query string) (*url.URL, error) {
	u, err := url.Parse(upstream)
	if err != nil {
		return nil, errors.New("the upstream is not a URL")
	}
	if path != "" {
		raw := strings.TrimSuffix(u.EscapedPath(), "/") + path
		decoded, err := url.PathUnescape(raw)
		if err != nil {
			return nil, err
		}
		u.Path, u.RawPath = decoded, raw
	}
	if query != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&" + query
		} else {
			u.RawQuery = query
		}
	}
	return u, nil
}

// sign signs a request for an AWS service with localaws's own credentials.
func (p *Proxy) sign(req *http.Request, s Service, body []byte) error {
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	p.mu.Lock()
	provider := p.Credentials
	p.mu.Unlock()
	if provider == nil {
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return fmt.Errorf("loading AWS credentials to record %s: %w", s.Var, err)
		}
		p.mu.Lock()
		if p.Credentials == nil {
			p.Credentials = cfg.Credentials
		}
		provider = p.Credentials
		p.mu.Unlock()
	}
	creds, err := provider.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("%s needs AWS credentials to record (sign in, e.g. `aws sso login`, and restart localaws): %w", s.Var, err)
	}
	region := p.Region
	if host := strings.Split(req.URL.Hostname(), "."); len(host) >= 4 && host[len(host)-2] == "amazonaws" {
		region = host[len(host)-3]
	}
	sum := sha256.Sum256(body)
	return v4.NewSigner().SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), s.SigV4, region, time.Now())
}

// cassetteKey identifies a request; credentials in headers never are part
// of it, so a recording is shared by anyone with the same request.
func cassetteKey(method, path, query, contentType string, body []byte, matchBody bool) string {
	values, _ := url.ParseQuery(query)
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%s\n", method, path, values.Encode())
	if matchBody {
		h.Write(canonicalBody(contentType, body))
	}
	sum := h.Sum(nil)
	return strings.ToLower(method) + "-" + hex.EncodeToString(sum[:10])
}

// canonicalBody makes equal requests hash equally: JSON is re-encoded with
// sorted keys, and a multipart body's random boundary is replaced. Other
// bodies are used as they are.
func canonicalBody(contentType string, body []byte) []byte {
	if mediaType, params, err := mime.ParseMediaType(contentType); err == nil && strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" {
		return bytes.ReplaceAll(body, []byte(params["boundary"]), []byte("localaws-boundary"))
	}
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
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(file, raw)
}

// writeFile replaces a file in one step, readable only by its owner:
// recordings hold request bodies and responses, which may be secret, and a
// reader must never see half of one.
func writeFile(file string, raw []byte) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(file)+"-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// countRecordings counts a service's recordings, not files being written.
func countRecordings(dir string) int {
	entries, _ := os.ReadDir(dir)
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			n++
		}
	}
	return n
}

func cassetteAnswer(c Cassette) answer {
	header := http.Header{}
	for k, v := range c.Headers {
		header.Set(k, v)
	}
	body := []byte(c.Response)
	if c.Base64 {
		body, _ = base64.StdEncoding.DecodeString(c.Response)
	}
	return answer{cassette: c, header: header, body: body}
}

func writeAnswer(w http.ResponseWriter, a answer) {
	for k, v := range a.header {
		w.Header()[k] = append([]string(nil), v...)
	}
	w.Header().Set("X-Localaws-Replay", a.cassette.RecordedAt.Format(time.RFC3339))
	w.WriteHeader(a.cassette.Status)
	_, _ = w.Write(a.body)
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
	raw, _ := json.MarshalIndent(u.urls, "", "  ")
	_ = writeFile(u.path, raw)
}
