// Package push captures Firebase Cloud Messaging sends. Firebase has no
// messaging emulator, so the code posts its MulticastMessage here when
// FCM_API_BASE_URL is set, and gets back what sendEachForMulticast returns.
package push

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// API serves /_push/send-multicast.
type API struct {
	Outbox *outbox.Store
}

type multicast struct {
	Tokens       []string `json:"tokens"`
	Notification *struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	} `json:"notification"`
	Data map[string]any `json:"data"`
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/send-multicast") {
		http.Error(w, `{"error":"localaws push only accepts POST /_push/send-multicast"}`, http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		http.Error(w, `{"error":"unreadable body"}`, http.StatusBadRequest)
		return
	}
	var msg multicast
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Tokens) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"messaging/invalid-argument: tokens must be a non-empty array"}`))
		return
	}
	title, body := "", ""
	if msg.Notification != nil {
		title, body = msg.Notification.Title, msg.Notification.Body
	}
	subject := strings.TrimSpace(title + " — " + body)
	if title == "" || body == "" {
		subject = strings.TrimSpace(title + body)
	}
	if subject == "" {
		subject = "(data message)"
	}

	responses := make([]map[string]any, 0, len(msg.Tokens))
	success, failure := 0, 0
	for _, token := range msg.Tokens {
		if fail, ok := tokenFailure(token); ok {
			failure++
			responses = append(responses, map[string]any{"success": false, "error": fail})
			continue
		}
		success++
		responses = append(responses, map[string]any{"success": true, "messageId": "projects/localaws/messages/" + outbox.NewID(8)})
	}
	a.Outbox.Add(outbox.Item{
		Kind:    outbox.Push,
		From:    "fcm",
		To:      msg.Tokens,
		Subject: subject,
		Meta:    map[string]string{"delivered": fmt.Sprint(success), "failed": fmt.Sprint(failure)},
		Payload: raw,
	})
	logx.Printf("push", "caught push to %d device(s): %s (not sent)", len(msg.Tokens), subject)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"responses": responses, "successCount": success, "failureCount": failure})
}

// tokenFailures are the per-token errors FCM returns, chosen by a token
// prefix so each error path in the code can be exercised.
var tokenFailures = []struct {
	prefix, code, message string
}{
	{"invalid-argument", "messaging/invalid-argument", "The registration token is not a valid FCM registration token"},
	{"mismatched", "messaging/mismatched-credential", "SenderId mismatch"},
	{"internal-error", "messaging/internal-error", "Internal error encountered."},
	{"unavailable", "messaging/server-unavailable", "The service is currently unavailable."},
	// An expired or uninstalled app's token.
	{"invalid", "messaging/registration-token-not-registered", "Requested entity was not found."},
}

func tokenFailure(token string) (map[string]string, bool) {
	for _, f := range tokenFailures {
		if strings.HasPrefix(token, f.prefix) {
			return map[string]string{"code": f.code, "message": f.message}, true
		}
	}
	return nil, false
}
