package secrets

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semper-aviation/localaws/internal/logx"
)

func TestGetSecretValue(t *testing.T) {
	logx.SetQuiet(true)
	api := &API{Region: "us-east-2", Account: "000000000000", Values: map[string]string{"project-lambda-sandbox": "{}"}}
	call := func(target, body string) (*httptest.ResponseRecorder, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("X-Amz-Target", target)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out
	}

	cases := []struct {
		name, target, body, wantType, wantSecret string
	}{
		{"by name", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox"}`, "", "{}"},
		{"by ARN", "secretsmanager.GetSecretValue", `{"SecretId":"arn:aws:secretsmanager:us-east-2:1:secret:project-lambda-sandbox"}`, "", "{}"},
		{"unknown secret", "secretsmanager.GetSecretValue", `{"SecretId":"other"}`, "ResourceNotFoundException", ""},
		{"other operation", "secretsmanager.ListSecrets", `{}`, "InvalidRequestException", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, out := call(c.target, c.body)
			if c.wantType != "" {
				if rec.Code != http.StatusBadRequest || out["__type"] != c.wantType {
					t.Fatalf("got %d %v", rec.Code, out)
				}
				return
			}
			if rec.Code != http.StatusOK || out["SecretString"] != c.wantSecret || out["Name"] != "project-lambda-sandbox" {
				t.Fatalf("got %d %v", rec.Code, out)
			}
		})
	}
}
