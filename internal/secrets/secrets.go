// Package secrets answers Secrets Manager's GetSecretValue with the values
// in localaws.json's secrets section. A function that loads its settings
// from a secret at start-up can be given "{}" there when the env files
// already hold those settings.
package secrets

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// API serves the Secrets Manager JSON protocol (awsJson1_1).
type API struct {
	Region  string
	Account string
	// Values maps a secret name to its SecretString.
	Values map[string]string
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "secretsmanager.")
	body, _ := io.ReadAll(r.Body)
	if action != "GetSecretValue" {
		writeError(w, http.StatusBadRequest, "InvalidRequestException", "localaws implements only GetSecretValue for Secrets Manager")
		return
	}
	var req struct {
		SecretID string `json:"SecretId"`
	}
	_ = json.Unmarshal(body, &req)
	name := req.SecretID
	if i := strings.Index(name, ":secret:"); i >= 0 {
		name = name[i+len(":secret:"):] // an ARN
	}
	value, ok := a.Values[name]
	if !ok {
		writeError(w, http.StatusBadRequest, "ResourceNotFoundException", "Secrets Manager can't find the specified secret.")
		return
	}
	logx.Printf("secretsmanager", "GetSecretValue %s", name)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ARN":           fmt.Sprintf("arn:aws:secretsmanager:%s:%s:secret:%s", a.Region, a.Account, name),
		"Name":          name,
		"SecretString":  value,
		"VersionId":     "localaws",
		"VersionStages": []string{"AWSCURRENT"},
		"CreatedDate":   float64(time.Now().Unix()),
	})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("x-amzn-ErrorType", code)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": message})
}
