package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
