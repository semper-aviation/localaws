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

	// A token starting with "invalid" fails the way an expired one does, so
	// the stale-token handling can be exercised.
	responses := make([]map[string]any, 0, len(msg.Tokens))
	success, failure := 0, 0
	for _, token := range msg.Tokens {
		if strings.HasPrefix(token, "invalid") {
			failure++
			responses = append(responses, map[string]any{"success": false, "error": map[string]string{
				"code":    "messaging/registration-token-not-registered",
				"message": "Requested entity was not found.",
			}})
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
