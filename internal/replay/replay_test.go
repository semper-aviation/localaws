package replay

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/semper-aviation/localaws/internal/logx"
)

func TestProxy(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	var lastPath atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastPath.Store(r.URL.RequestURI())
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"minutes":135,"echo":"` + string(body) + `"}`))
	}))
	defer upstream.Close()

	newProxy := func(mode string, matchBody bool) *Proxy {
		p, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p.Add(Service{Var: "FLIGHT_TIME_URL", Upstream: upstream.URL + "/api/v2", Mode: mode, MatchBody: matchBody})
		return p
	}
	call := func(p *Proxy, method, path, body string) (int, string) {
		req := httptest.NewRequest(method, "/_replay/FLIGHT_TIME_URL"+path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	t.Run("auto records once, then plays back", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(Auto, true)
		_, first := call(p, "POST", "/estimate?aircraft=CL35", `{"from":"KTEB","to":"KPBI"}`)
		code, second := call(p, "POST", "/estimate?aircraft=CL35", `{"to":"KPBI","from":"KTEB"}`) // same JSON, other key order
		if hits.Load() != 1 || code != 200 || first != second {
			t.Fatalf("hits %d, %q vs %q", hits.Load(), first, second)
		}
		if lastPath.Load() != "/api/v2/estimate?aircraft=CL35" {
			t.Fatalf("upstream saw %v", lastPath.Load())
		}
	})

	t.Run("a different body is a different recording", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(Auto, true)
		call(p, "POST", "/estimate", `{"from":"KTEB"}`)
		call(p, "POST", "/estimate", `{"from":"KVNY"}`)
		if hits.Load() != 2 {
			t.Fatalf("hits %d", hits.Load())
		}
	})

	t.Run("matchBody false ignores the body", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(Auto, false)
		call(p, "POST", "/estimate", `{"requestedAt":1}`)
		call(p, "POST", "/estimate", `{"requestedAt":2}`)
		if hits.Load() != 1 {
			t.Fatalf("hits %d", hits.Load())
		}
	})

	t.Run("replay mode never calls the service", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(Replay, true)
		code, body := call(p, "GET", "/estimate", "")
		if hits.Load() != 0 || code != http.StatusBadGateway || !strings.Contains(body, "no recording") {
			t.Fatalf("%d %q", code, body)
		}
	})

	t.Run("record mode always calls the service", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(Record, true)
		call(p, "GET", "/estimate", "")
		call(p, "GET", "/estimate", "")
		if hits.Load() != 2 {
			t.Fatalf("hits %d", hits.Load())
		}
	})
}

func TestMultipartBodies(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"passport":"X1234567"}`))
	}))
	defer upstream.Close()
	p, _ := New(t.TempDir())
	p.Add(Service{Var: "EXTRACTOR_URL", Upstream: upstream.URL, Mode: Auto, MatchBody: true})
	upload := func(content string) {
		var body bytes.Buffer
		form := multipart.NewWriter(&body) // a new random boundary each time, like axios
		part, _ := form.CreateFormFile("file", "passport.jpg")
		_, _ = part.Write([]byte(content))
		_ = form.Close()
		req := httptest.NewRequest("POST", "/_replay/EXTRACTOR_URL/extract", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		p.ServeHTTP(httptest.NewRecorder(), req)
	}

	upload("jpeg-bytes-1")
	upload("jpeg-bytes-1")
	if hits.Load() != 1 {
		t.Fatalf("the same upload under a new boundary was recorded again (%d calls)", hits.Load())
	}
	upload("jpeg-bytes-2")
	if hits.Load() != 2 {
		t.Fatalf("a different upload played back the first one's answer (%d calls)", hits.Load())
	}
}

func TestAWSServices(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	var seen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seen.Store(r.Header.Clone())
		_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}}}`))
	}))
	defer upstream.Close()
	newProxy := func() *Proxy {
		p, _ := New(t.TempDir())
		p.Region = "us-east-2"
		p.Credentials = credentials.NewStaticCredentialsProvider("AKIDLOCALAWS", "secret", "")
		p.Add(Service{Var: "BEDROCK_RUNTIME_URL", Upstream: upstream.URL, Mode: Auto, MatchBody: true, SigV4: "bedrock"})
		return p
	}
	converse := func(p *Proxy) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/_replay/BEDROCK_RUNTIME_URL/model/us.anthropic.claude-sonnet-4-6/converse", strings.NewReader(`{"messages":[]}`))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=localaws/20261004/us-east-2/bedrock/aws4_request, SignedHeaders=host, Signature=abc")
		req.Header.Set("X-Amz-Security-Token", "dummy-session")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}

	t.Run("re-signs the request with localaws's own credentials", func(t *testing.T) {
		hits.Store(0)
		if rec := converse(newProxy()); rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		headers := seen.Load().(http.Header)
		auth := headers.Get("Authorization")
		if !strings.Contains(auth, "Credential=AKIDLOCALAWS/") || !strings.Contains(auth, "/us-east-2/bedrock/aws4_request") || headers.Get("X-Amz-Date") == "" {
			t.Fatalf("Authorization %q", auth)
		}
		if headers.Get("X-Amz-Security-Token") != "" {
			t.Fatal("forwarded the caller's dummy session token")
		}
	})

	t.Run("scripted failures answer like AWS without calling it, then stop", func(t *testing.T) {
		hits.Store(0)
		p := newProxy()
		if err := p.Fail("BEDROCK_RUNTIME_URL", 429, 2); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			rec := converse(p)
			if rec.Code != 429 || rec.Header().Get("X-Amzn-Errortype") != "ThrottlingException" || !strings.Contains(rec.Body.String(), `"message"`) {
				t.Fatalf("attempt %d: %d %v %s", i+1, rec.Code, rec.Header(), rec.Body)
			}
		}
		if rec := converse(p); rec.Code != 200 || hits.Load() != 1 {
			t.Fatalf("after the failures: %d, %d calls", rec.Code, hits.Load())
		}
	})

	// The error each status stands for in Converse's documented errors
	// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html).
	for status, errorType := range map[int]string{
		400: "ValidationException",
		403: "AccessDeniedException",
		404: "ResourceNotFoundException",
		408: "ModelTimeoutException",
		424: "ModelErrorException",
		429: "ThrottlingException",
		500: "InternalServerException",
		503: "ServiceUnavailableException",
	} {
		t.Run(fmt.Sprintf("a scripted %d answers %s", status, errorType), func(t *testing.T) {
			p := newProxy()
			if err := p.Fail("BEDROCK_RUNTIME_URL", status, 1); err != nil {
				t.Fatal(err)
			}
			rec := converse(p)
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != status || rec.Header().Get("X-Amzn-Errortype") != errorType || body["message"] == "" || rec.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("%d %v %s", rec.Code, rec.Header(), rec.Body)
			}
		})
	}
}

func TestURL(t *testing.T) {
	cases := map[string]string{
		"https://calc.example.com/api":  "http://127.0.0.1:4566/_replay/X",
		"https://calc.example.com/api/": "http://127.0.0.1:4566/_replay/X/",
	}
	for upstream, want := range cases {
		if got := URL("http://127.0.0.1:4566", "X", upstream); got != want {
			t.Errorf("URL(%q) = %q, want %q", upstream, got, want)
		}
	}
	if !IsLocal("http://127.0.0.1:4566/_replay/X") || IsLocal("http://localhost:5000/api") {
		t.Error("IsLocal must only match localaws's own replay URLs")
	}
}

// serve sends one request through the proxy.
func serve(p *Proxy, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(method, target, strings.NewReader(body)))
	return rec
}

func TestSavedModes(t *testing.T) {
	logx.SetQuiet(true)
	newProxy := func(configured string) *Proxy {
		p, _ := New(t.TempDir())
		p.Add(Service{Var: "X", Upstream: "https://example.com", Mode: configured})
		return p
	}
	snapshot := func(p *Proxy) []byte {
		raw, _ := json.Marshal(p.Snapshot())
		return raw
	}
	mode := func(p *Proxy) string { return p.Services()[0]["mode"].(string) }

	running := newProxy(Auto)
	if got := string(snapshot(running)); got != "{}" {
		t.Fatalf("configured modes were saved: %s", got)
	}
	_ = running.SetMode("X", Record)
	saved := snapshot(running)

	t.Run("a runtime mode survives a restart while the config is unchanged", func(t *testing.T) {
		p := newProxy(Auto)
		if err := p.Restore(saved); err != nil || mode(p) != Record {
			t.Fatalf("mode %s, %v", mode(p), err)
		}
	})
	t.Run("a config edit since the runtime change wins", func(t *testing.T) {
		p := newProxy(Replay)
		_ = p.Restore(saved)
		if mode(p) != Replay {
			t.Fatalf("mode %s; the saved override pinned it", mode(p))
		}
	})
	t.Run("an old snapshot of every mode pins nothing", func(t *testing.T) {
		p := newProxy(Replay)
		_ = p.Restore([]byte(`{"X":"record"}`))
		if mode(p) != Replay {
			t.Fatalf("mode %s", mode(p))
		}
	})
	t.Run("reset leaves nothing to save", func(t *testing.T) {
		p := newProxy(Auto)
		_ = p.SetMode("X", Passthrough)
		p.Reset()
		if got := string(snapshot(p)); got != "{}" || mode(p) != Auto {
			t.Fatalf("after reset: %s, mode %s", got, mode(p))
		}
	})
}

func TestUnrecordedStatuses(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	var status atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
		fmt.Fprintf(w, `{"status":%d}`, status.Load())
	}))
	defer upstream.Close()
	newProxy := func(mode string) *Proxy {
		p, _ := New(t.TempDir())
		p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: mode})
		return p
	}

	for _, tc := range []struct {
		status    int
		wantCalls int32
	}{
		{401, 2}, {403, 2}, {407, 2}, {408, 2}, {429, 2}, {500, 2}, {503, 2},
		{200, 1}, {404, 1}, {400, 1},
	} {
		t.Run(fmt.Sprintf("auto mode and a %d", tc.status), func(t *testing.T) {
			hits.Store(0)
			status.Store(int32(tc.status))
			p := newProxy(Auto)
			for i := 0; i < 2; i++ {
				if rec := serve(p, "GET", "/_replay/X/quote", ""); rec.Code != tc.status {
					t.Fatalf("answered %d", rec.Code)
				}
			}
			if hits.Load() != tc.wantCalls {
				t.Fatalf("%d upstream calls, want %d", hits.Load(), tc.wantCalls)
			}
		})
	}

	t.Run("record mode keeps the good recording when the service throttles", func(t *testing.T) {
		p := newProxy(Record)
		status.Store(200)
		serve(p, "GET", "/_replay/X/quote", "")
		status.Store(429)
		if rec := serve(p, "GET", "/_replay/X/quote", ""); rec.Code != 429 {
			t.Fatalf("the caller got %d, not the live 429", rec.Code)
		}
		_ = p.SetMode("X", Replay)
		if rec := serve(p, "GET", "/_replay/X/quote", ""); rec.Code != 200 || rec.Body.String() != `{"status":200}` {
			t.Fatalf("the recording became %d %s", rec.Code, rec.Body)
		}
	})
}

func TestResponseHeaders(t *testing.T) {
	logx.SetQuiet(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("X-Amzn-ErrorType", "ThrottlingException")
		h.Set("x-amzn-RequestId", "req-1")
		h.Set("Retry-After", "7")
		h.Add("Set-Cookie", "a=1")
		h.Add("Set-Cookie", "b=2")
		h.Set("X-Ratelimit-Remaining", "0")
		h.Set("Connection", "X-Hop")
		h.Set("X-Hop", "per-connection")
		switch r.URL.Path {
		case "/gzip":
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				t.Errorf("the transport did not ask for gzip")
			}
			h.Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = zw.Write([]byte(`{"zipped":true}`))
			_ = zw.Close()
		case "/br":
			h.Set("Content-Encoding", "br")
			_, _ = w.Write([]byte{0x8b, 0xff, 0x01, 0x02})
		default:
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"message":"slow down"}`))
		}
	}))
	defer upstream.Close()
	newProxy := func(mode string) *Proxy {
		p, _ := New(t.TempDir())
		p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: mode})
		return p
	}

	t.Run("passthrough passes every end-to-end header", func(t *testing.T) {
		rec := serve(newProxy(Passthrough), "POST", "/_replay/X/converse", "{}")
		h := rec.Header()
		if rec.Code != 429 || h.Get("X-Amzn-Errortype") != "ThrottlingException" || h.Get("X-Amzn-Requestid") != "req-1" || h.Get("Retry-After") != "7" || h.Get("X-Ratelimit-Remaining") != "0" || len(h.Values("Set-Cookie")) != 2 {
			t.Fatalf("%d %v", rec.Code, h)
		}
		if h.Get("X-Hop") != "" || h.Get("Connection") != "" {
			t.Fatalf("passed on hop-by-hop headers: %v", h)
		}
	})

	t.Run("a recording keeps the headers callers act on, not cookies", func(t *testing.T) {
		p := newProxy(Record)
		serve(p, "GET", "/_replay/X/br", "")
		_ = p.SetMode("X", Replay)
		rec := serve(p, "GET", "/_replay/X/br", "")
		h := rec.Header()
		if h.Get("X-Amzn-Errortype") != "ThrottlingException" || h.Get("X-Amzn-Requestid") != "req-1" || h.Get("Retry-After") != "7" || h.Get("Content-Type") != "application/json" {
			t.Fatalf("replayed headers %v", h)
		}
		if h.Get("Set-Cookie") != "" {
			t.Fatalf("recorded a cookie: %v", h)
		}
		if h.Get("Content-Encoding") != "br" || !bytes.Equal(rec.Body.Bytes(), []byte{0x8b, 0xff, 0x01, 0x02}) {
			t.Fatalf("an encoded body lost its encoding: %v %x", h, rec.Body.Bytes())
		}
	})

	t.Run("a body the transport decoded is not labelled gzip", func(t *testing.T) {
		rec := serve(newProxy(Passthrough), "GET", "/_replay/X/gzip", "")
		if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != `{"zipped":true}` {
			t.Fatalf("%v %q", rec.Header(), rec.Body)
		}
	})

	t.Run("an old recording still plays back", func(t *testing.T) {
		dir := t.TempDir()
		p, _ := New(dir)
		p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: Replay})
		old := `{"recordedAt":"2026-01-02T00:00:00Z","method":"GET","path":"/old","status":200,"headers":{"Content-Type":"text/plain","Etag":"\"v1\""},"response":"hello"}`
		file := filepath.Join(dir, "X", cassetteKey("GET", "/old", "", "", nil, true)+".json")
		_ = os.MkdirAll(filepath.Dir(file), 0o755)
		_ = os.WriteFile(file, []byte(old), 0o644)
		rec := serve(p, "GET", "/_replay/X/old", "")
		if rec.Code != 200 || rec.Body.String() != "hello" || rec.Header().Get("Etag") != `"v1"` {
			t.Fatalf("%d %v %q", rec.Code, rec.Header(), rec.Body)
		}
	})
}

func TestUpstreamURLs(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	var seen atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seen.Store(r.RequestURI)
		_, _ = w.Write([]byte(r.RequestURI))
	}))
	defer upstream.Close()
	newProxy := func(base string) *Proxy {
		p, _ := New(t.TempDir())
		p.Add(Service{Var: "X", Upstream: base, Mode: Auto})
		return p
	}

	t.Run("escaped characters in the path reach the service as sent", func(t *testing.T) {
		rec := serve(newProxy(upstream.URL+"/v3"), "GET", "/_replay/X/files/a%2Fb%3Fc%23d%25e?q=1", "")
		if rec.Code != 200 || seen.Load() != "/v3/files/a%2Fb%3Fc%23d%25e?q=1" {
			t.Fatalf("%d, upstream saw %v", rec.Code, seen.Load())
		}
	})
	t.Run("an escaped slash is a different recording from a slash", func(t *testing.T) {
		hits.Store(0)
		p := newProxy(upstream.URL)
		serve(p, "GET", "/_replay/X/files/a%2Fb", "")
		serve(p, "GET", "/_replay/X/files/a/b", "")
		if hits.Load() != 2 {
			t.Fatalf("%d upstream calls", hits.Load())
		}
	})
	t.Run("an upstream with a query keeps the path before it", func(t *testing.T) {
		serve(newProxy(upstream.URL+"/api?key=k"), "GET", "/_replay/X/estimate?a=1", "")
		if seen.Load() != "/api/estimate?key=k&a=1" {
			t.Fatalf("upstream saw %v", seen.Load())
		}
	})
}

func TestRecordingFiles(t *testing.T) {
	logx.SetQuiet(true)
	var hits atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	dir := t.TempDir()
	p, _ := New(dir)
	p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: Auto})

	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = serve(p, "GET", "/_replay/X/quote", "").Code
		}(i)
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("request %d answered %d", i, code)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("concurrent identical requests made %d upstream calls", hits.Load())
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "X"))
	if len(entries) != 1 {
		t.Fatalf("files left: %v", entries)
	}
	info, _ := entries[0].Info()
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("recording mode %v", info.Mode().Perm())
	}
}

func TestSizeLimits(t *testing.T) {
	logx.SetQuiet(true)
	defer func(req, res int) { maxRequestBody, maxResponseBody = req, res }(maxRequestBody, maxResponseBody)
	maxRequestBody, maxResponseBody = 16, 16
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(strings.Repeat("x", len(r.URL.Path))))
	}))
	defer upstream.Close()
	dir := t.TempDir()
	p, _ := New(dir)
	p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: Auto})

	if rec := serve(p, "POST", "/_replay/X/a", strings.Repeat("b", 17)); rec.Code != http.StatusRequestEntityTooLarge || hits.Load() != 0 {
		t.Fatalf("an oversized request: %d, %d upstream calls", rec.Code, hits.Load())
	}
	if rec := serve(p, "POST", "/_replay/X/a", strings.Repeat("b", 16)); rec.Code != 200 {
		t.Fatalf("a request at the limit: %d %s", rec.Code, rec.Body)
	}
	rec := serve(p, "GET", "/_replay/X/a-path-over-16-chars", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "over") {
		t.Fatalf("an oversized response: %d %s", rec.Code, rec.Body)
	}
	if n := countRecordings(filepath.Join(dir, "X")); n != 1 {
		t.Fatalf("%d recordings; the oversized response was recorded", n)
	}
}

func TestHeaderTimeout(t *testing.T) {
	logx.SetQuiet(true)
	defer func(d time.Duration) { headerTimeout = d }(headerTimeout)
	headerTimeout = 100 * time.Millisecond
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow-headers" {
			time.Sleep(300 * time.Millisecond)
		}
		_, _ = w.Write([]byte("first "))
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("last"))
	}))
	defer upstream.Close()
	p, _ := New(t.TempDir())
	p.Add(Service{Var: "X", Upstream: upstream.URL, Mode: Passthrough})

	if rec := serve(p, "GET", "/_replay/X/stream", ""); rec.Code != 200 || rec.Body.String() != "first last" {
		t.Fatalf("a slow body was cut off: %d %q", rec.Code, rec.Body)
	}
	if rec := serve(p, "GET", "/_replay/X/slow-headers", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("slow headers: %d", rec.Code)
	}
}

func TestClear(t *testing.T) {
	dir := t.TempDir()
	p, _ := New(dir)
	p.Add(Service{Var: "X", Upstream: "https://example.com"})
	file := filepath.Join(dir, "X", "get-1.json")
	_ = save(file, Cassette{Status: 200})
	if err := p.Clear(""); err == nil {
		t.Fatal("an empty name was accepted")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("an empty name deleted recordings: %v", err)
	}
	if err := p.Clear("all"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("all kept %s", file)
	}
}
