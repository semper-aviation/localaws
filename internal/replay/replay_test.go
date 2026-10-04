package replay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
