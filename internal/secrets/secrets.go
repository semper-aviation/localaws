// Package secrets answers Secrets Manager's GetSecretValue with the values
// in localaws.json's secrets section. A function that loads its settings
// from a secret at start-up can be given "{}" there when the env files
// already hold those settings.
package secrets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

// API serves the Secrets Manager JSON protocol (awsJson1_1).
type API struct {
	Region  string
	Account string
	// Values maps a secret name to its SecretString.
	Values map[string]string

	mu      sync.Mutex
	created map[string]float64
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "secretsmanager.")
	body, _ := io.ReadAll(r.Body)
	if action != "GetSecretValue" {
		writeError(w, http.StatusBadRequest, "InvalidRequestException", "localaws implements only GetSecretValue for Secrets Manager")
		return
	}
	var req struct {
		SecretID     string `json:"SecretId"`
		VersionID    string `json:"VersionId"`
		VersionStage string `json:"VersionStage"`
	}
	_ = json.Unmarshal(body, &req)
	name, value, ok := a.lookup(req.SecretID)
	if !ok {
		writeError(w, http.StatusBadRequest, "ResourceNotFoundException", "Secrets Manager can't find the specified secret.")
		return
	}
	// Each secret has one version, labelled AWSCURRENT.
	versionID := versionID(name, value)
	if req.VersionID != "" && req.VersionID != versionID {
		writeError(w, http.StatusBadRequest, "ResourceNotFoundException", "Secrets Manager can't find the specified secret value for VersionId: "+req.VersionID)
		return
	}
	if req.VersionStage != "" && req.VersionStage != "AWSCURRENT" {
		writeError(w, http.StatusBadRequest, "ResourceNotFoundException", "Secrets Manager can't find the specified secret value for staging label: "+req.VersionStage)
		return
	}
	logx.Printf("secretsmanager", "GetSecretValue %s", name)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ARN":           a.arn(name),
		"Name":          name,
		"SecretString":  value,
		"VersionId":     versionID,
		"VersionStages": []string{"AWSCURRENT"},
		"CreatedDate":   a.createdDate(versionID),
	})
}

// lookup finds a secret by name, by its ARN, or by a partial ARN (one
// without the six characters Secrets Manager adds to the name). Any six
// characters are accepted, so ARNs copied from AWS work too.
func (a *API) lookup(id string) (name, value string, ok bool) {
	name = id
	if after, found := strings.CutPrefix(id, "arn:"); found {
		if _, n, isSecret := strings.Cut(after, ":secret:"); isSecret {
			name = n
			if i := len(n) - 7; i > 0 && n[i] == '-' {
				if _, partial := a.Values[n]; !partial {
					name = n[:i]
				}
			}
		}
	}
	value, ok = a.Values[name]
	return name, value, ok
}

// arn is the secret's ARN: Secrets Manager appends a hyphen and six random
// characters to the name
// (https://docs.aws.amazon.com/secretsmanager/latest/userguide/troubleshoot.html#ARN_secretnamehyphen);
// localaws derives them from the name, so they stay the same.
func (a *API) arn(name string) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	sum := sha256.Sum256([]byte(name))
	suffix := make([]byte, 6)
	for i := range suffix {
		suffix[i] = chars[int(sum[i])%len(chars)]
	}
	return fmt.Sprintf("arn:aws:secretsmanager:%s:%s:secret:%s-%s", a.Region, a.Account, name, suffix)
}

// versionID is a UUID for the secret's value, so it changes when the value does.
func versionID(name, value string) string {
	sum := sha256.Sum256([]byte(name + "\x00" + value))
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

// createdDate is when a version was first served, in epoch seconds.
func (a *API) createdDate(versionID string) float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.created == nil {
		a.created = map[string]float64{}
	}
	if _, ok := a.created[versionID]; !ok {
		a.created[versionID] = float64(time.Now().UnixMilli()) / 1000
	}
	return a.created[versionID]
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("x-amzn-ErrorType", code)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": message})
}
