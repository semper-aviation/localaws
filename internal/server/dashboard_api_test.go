package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/s3"
)

// newTestServer builds a server on a scratch data directory.
func newManifestServer(t *testing.T, local *config.Local, manifest *config.Manifest) *Server {
	t.Helper()
	logx.SetQuiet(true)
	if local.DataDir == "" {
		local.DataDir = t.TempDir()
	}
	if local.Port == 0 {
		local.Port = 4670
	}
	s, err := New(local, manifest, Options{NoPostgres: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.State.Close()
		s.Lambda.Shutdown()
	})
	return s
}

func serve(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:4566"
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	s.ServeHTTP(w, r)
	return w
}

func TestTheDashboardGetsEmptyListsNotNull(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox"})

	if got := strings.TrimSpace(serve(t, s, http.MethodGet, "/_localaws/api/invocations", "").Body.String()); got != "[]" {
		t.Errorf("invocations = %s, want []", got)
	}
	if got := strings.TrimSpace(serve(t, s, http.MethodGet, "/_localaws/api/invocations?function=nobody", "").Body.String()); got != "[]" {
		t.Errorf("a function with no runs = %s, want []", got)
	}
	var status map[string]json.RawMessage
	if err := json.Unmarshal(serve(t, s, http.MethodGet, "/_localaws/api/status", "").Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"functions", "rules", "buckets", "hooks"} {
		if got := string(status[key]); got != "[]" {
			t.Errorf("status.%s = %s, want []", key, got)
		}
	}
}

func TestFunctionOverridesResolveLikeOtherFunctionReferences(t *testing.T) {
	manifest := &config.Manifest{Environment: "sandbox", Functions: []config.Function{
		{Name: "payment-notifications-sandbox", Handler: "dist/payment.handler"},
		{Name: "stripe-webhook-sandbox", Handler: "dist/stripe.handler"},
	}}
	value := "whsec_localaws"

	t.Run("a name without the environment suffix", func(t *testing.T) {
		s := newManifestServer(t, &config.Local{FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications": {Disabled: true},
			"stripe-webhook":        {Env: map[string]*string{"STRIPE_WEBHOOK_SECRET": &value}},
		}}, manifest)
		if spec, _ := s.Lambda.Spec("payment-notifications-sandbox"); !spec.Disabled {
			t.Error("payment-notifications is not disabled")
		}
		if spec, _ := s.Lambda.Spec("stripe-webhook-sandbox"); !slices.Contains(spec.Env, "STRIPE_WEBHOOK_SECRET=whsec_localaws") {
			t.Error("stripe-webhook did not get its env override")
		}
	})

	t.Run("the full deployed name", func(t *testing.T) {
		s := newManifestServer(t, &config.Local{FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications-sandbox": {Disabled: true},
		}}, manifest)
		if spec, _ := s.Lambda.Spec("payment-notifications-sandbox"); !spec.Disabled {
			t.Error("payment-notifications-sandbox is not disabled")
		}
	})

	t.Run("a key that names no function is an error", func(t *testing.T) {
		_, err := New(&config.Local{DataDir: t.TempDir(), FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notification": {Disabled: true},
		}}, manifest, Options{NoPostgres: true})
		if err == nil || !strings.Contains(err.Error(), "functionOverrides.payment-notification names no function") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("two keys for one function are an error", func(t *testing.T) {
		_, err := New(&config.Local{DataDir: t.TempDir(), FunctionOverrides: map[string]config.FunctionOverride{
			"payment-notifications":         {Disabled: true},
			"payment-notifications-sandbox": {},
		}}, manifest, Options{NoPostgres: true})
		if err == nil || !strings.Contains(err.Error(), "are the same function") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestResetEmptiesS3(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox", Buckets: []config.Bucket{{Name: "declared"}}})
	for _, bucket := range []string{"declared", "made-by-the-code"} {
		if err := s.S3.CreateBucket(bucket); err != nil {
			t.Fatal(err)
		}
		if _, err := s.S3.Put(bucket, s3.Meta{Key: "a/b.txt"}, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}

	if w := serve(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "s3"}`); w.Code != http.StatusOK {
		t.Fatalf("reset s3: %d %s", w.Code, w.Body)
	}
	buckets, _ := s.S3.Buckets()
	if !slices.Equal(buckets, []string{"declared"}) {
		t.Errorf("buckets after reset = %v, want the manifest's", buckets)
	}
	if keys, _ := s.S3.Keys("declared"); len(keys) != 0 {
		t.Errorf("declared still holds %v", keys)
	}

	if w := serve(t, s, http.MethodPost, "/_localaws/api/reset", `{"component": "bogus"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "have hooks, hubspot, invocations, outbox, replay, s3, sqs, stripe") {
		t.Errorf("reset bogus: %d %s, want 400 naming every component", w.Code, w.Body)
	}
}

func TestComponentsListsWhatResetEmpties(t *testing.T) {
	s := newManifestServer(t, &config.Local{}, &config.Manifest{Environment: "sandbox"})
	// ResetOffline knows the components by this list; it must match what
	// a running server resets.
	if got := s.components(); !slices.Equal(got, Components) {
		t.Fatalf("components = %v, Components = %v", got, Components)
	}
}
