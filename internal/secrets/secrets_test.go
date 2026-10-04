package secrets

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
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

	_, current := call("secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox"}`)
	versionID, _ := current["VersionId"].(string)

	cases := []struct {
		name, target, body, wantType, wantSecret string
	}{
		{"by name", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox"}`, "", "{}"},
		{"by partial ARN", "secretsmanager.GetSecretValue", `{"SecretId":"arn:aws:secretsmanager:us-east-2:1:secret:project-lambda-sandbox"}`, "", "{}"},
		{"by complete ARN", "secretsmanager.GetSecretValue", `{"SecretId":"arn:aws:secretsmanager:us-east-2:1:secret:project-lambda-sandbox-AbC1dE"}`, "", "{}"},
		{"the AWSCURRENT stage", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox","VersionStage":"AWSCURRENT"}`, "", "{}"},
		{"the current version id", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox","VersionId":"` + versionID + `"}`, "", "{}"},
		{"another stage", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox","VersionStage":"AWSPREVIOUS"}`, "ResourceNotFoundException", ""},
		{"another version id", "secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox","VersionId":"EXAMPLE1-90ab-cdef-fedc-ba987SECRET1"}`, "ResourceNotFoundException", ""},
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

	t.Run("the response has a complete ARN and a stable version", func(t *testing.T) {
		_, again := call("secretsmanager.GetSecretValue", `{"SecretId":"project-lambda-sandbox"}`)
		arn, _ := current["ARN"].(string)
		if !regexp.MustCompile(`^arn:aws:secretsmanager:us-east-2:000000000000:secret:project-lambda-sandbox-[A-Za-z0-9]{6}$`).MatchString(arn) {
			t.Errorf("ARN %q has no six-character suffix", arn)
		}
		if len(versionID) < 32 || len(versionID) > 64 {
			t.Errorf("VersionId %q is not 32 to 64 characters", versionID)
		}
		if again["ARN"] != arn || again["VersionId"] != versionID || again["CreatedDate"] != current["CreatedDate"] {
			t.Errorf("a second call returned %v, the first %v", again, current)
		}
		_, byARN := call("secretsmanager.GetSecretValue", `{"SecretId":"`+arn+`"}`)
		if byARN["SecretString"] != "{}" {
			t.Errorf("looking the secret up by its own ARN returned %v", byARN)
		}
	})
}
