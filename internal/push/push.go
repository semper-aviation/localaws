// Package push captures Firebase Cloud Messaging sends. Firebase has no
// messaging emulator, so localaws answers FCM's HTTP v1 API
// (/_push/v1/projects/{project}/messages:send, which firebase-admin reaches
// through the intercept preload), and /_push/send-multicast, where code can
// post its MulticastMessage itself and get back what sendEachForMulticast
// returns.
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

// API serves /_push/v1/projects/{project}/messages:send and
// /_push/send-multicast.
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
	if project, ok := v1Project(r.URL.Path); ok && r.Method == http.MethodPost {
		a.sendV1(w, r, project)
		return
	}
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/send-multicast") {
		http.Error(w, `{"error":"localaws push only accepts POST /_push/v1/projects/{project}/messages:send and POST /_push/send-multicast"}`, http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		http.Error(w, `{"error":"unreadable body"}`, http.StatusBadRequest)
		return
	}
	// The Admin SDK checks these before sending, so the whole call fails.
	var msg multicast
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Tokens) == 0 {
		refuse(w, "messaging/invalid-argument: tokens must be a non-empty array")
		return
	}
	if len(msg.Tokens) > maxTokens {
		refuse(w, fmt.Sprintf("messaging/invalid-argument: tokens list must not contain more than %d items", maxTokens))
		return
	}
	for _, v := range msg.Data {
		if _, ok := v.(string); !ok {
			refuse(w, "messaging/invalid-payload: data must only contain string values")
			return
		}
	}
	// FCM itself refuses a reserved data key, once per token.
	reserved := reservedDataKey(msg.Data)
	title, body := "", ""
	if msg.Notification != nil {
		title, body = msg.Notification.Title, msg.Notification.Body
	}
	subject := subjectOf(title, body)

	responses := make([]map[string]any, 0, len(msg.Tokens))
	success, failure := 0, 0
	for _, token := range msg.Tokens {
		if reserved != "" {
			failure++
			responses = append(responses, map[string]any{"success": false, "error": map[string]string{"code": "messaging/invalid-argument", "message": "Invalid data payload key: " + reserved}})
			continue
		}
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

// maxTokens is how many tokens one multicast may carry:
// https://firebase.google.com/docs/cloud-messaging/send/admin-sdk
const maxTokens = 500

// reservedDataKey returns a data key FCM reserves, if any: "from",
// "message_type", or one starting "google." or "gcm.notification.". (One
// Firebase page reserves every "gcm." key, the API reference only these.)
// https://firebase.google.com/docs/cloud-messaging/customize-messages/set-message-type
func reservedDataKey(data map[string]any) string {
	for k := range data {
		if k == "from" || k == "message_type" || strings.HasPrefix(k, "google.") || strings.HasPrefix(k, "gcm.notification.") {
			return k
		}
	}
	return ""
}

// subjectOf is how the outbox names a push.
func subjectOf(title, body string) string {
	subject := strings.TrimSpace(title + " — " + body)
	if title == "" || body == "" {
		subject = strings.TrimSpace(title + body)
	}
	if subject == "" {
		subject = "(data message)"
	}
	return subject
}

func refuse(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// tokenFailures are the per-token errors FCM returns, chosen by a token
// prefix so each error path in the code can be exercised: the Admin SDK's
// code, and the FCM v1 error with the HTTP and canonical status that carry it
// (https://firebase.google.com/docs/reference/fcm/rest/v1/ErrorCode).
var tokenFailures = []failureRule{
	{"invalid-argument", "messaging/invalid-argument", "The registration token is not a valid FCM registration token", "INVALID_ARGUMENT", "INVALID_ARGUMENT", http.StatusBadRequest},
	{"mismatched", "messaging/mismatched-credential", "SenderId mismatch", "SENDER_ID_MISMATCH", "PERMISSION_DENIED", http.StatusForbidden},
	{"internal-error", "messaging/internal-error", "Internal error encountered.", "INTERNAL", "INTERNAL", http.StatusInternalServerError},
	{"unavailable", "messaging/server-unavailable", "The service is currently unavailable.", "UNAVAILABLE", "UNAVAILABLE", http.StatusServiceUnavailable},
	{"quota-exceeded", "messaging/message-rate-exceeded", "Sending limit exceeded for the message target.", "QUOTA_EXCEEDED", "RESOURCE_EXHAUSTED", http.StatusTooManyRequests},
	// An expired or uninstalled app's token.
	{"invalid", "messaging/registration-token-not-registered", "Requested entity was not found.", "UNREGISTERED", "NOT_FOUND", http.StatusNotFound},
}

type failureRule struct {
	prefix, code, message string
	fcmError, status      string
	httpStatus            int
}

func tokenFailure(token string) (map[string]string, bool) {
	if i := failureIndex(token); i >= 0 {
		return map[string]string{"code": tokenFailures[i].code, "message": tokenFailures[i].message}, true
	}
	return nil, false
}

func failureIndex(token string) int {
	for i, f := range tokenFailures {
		if strings.HasPrefix(token, f.prefix) {
			return i
		}
	}
	return -1
}
