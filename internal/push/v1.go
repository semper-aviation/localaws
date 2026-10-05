package push

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// FCM HTTP v1: https://firebase.google.com/docs/reference/fcm/rest/v1/projects.messages/send

// v1Project is the project in .../v1/projects/{project}/messages:send.
func v1Project(path string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimPrefix(path, "/_push"), "/v1/projects/")
	if !ok {
		return "", false
	}
	project, ok := strings.CutSuffix(rest, "/messages:send")
	return project, ok && project != "" && !strings.Contains(project, "/")
}

// The fields of a send request and of its Message; protobuf's JSON parser
// accepts each field's lowerCamelCase name too, and refuses any other.
var (
	requestFields = map[string]bool{"message": true, "validate_only": true, "validateOnly": true}
	messageFields = map[string]bool{
		"name": true, "data": true, "notification": true, "android": true, "webpush": true, "apns": true,
		"fcm_options": true, "fcmOptions": true, "token": true, "topic": true, "condition": true,
	}
	notificationFields = map[string]bool{"title": true, "body": true, "image": true}
)

func (a *API) sendV1(w http.ResponseWriter, r *http.Request, project string) {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || strings.TrimSpace(token) == "" {
		googleError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Request is missing required authentication credential. Expected OAuth 2 access token, login cookie or other valid authentication credential. See https://developers.google.com/identity/sign-in/web/devconsole-project.")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		googleError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unreadable body")
		return
	}
	msg, validateOnly, problem := parseV1(raw)
	if problem != nil {
		problem.write(w)
		return
	}

	to := msg.target
	name := "projects/" + project + "/messages/" + outbox.NewID(8)
	var failure *failureRule
	if msg.token != "" {
		if i := failureIndex(msg.token); i >= 0 {
			failure = &tokenFailures[i]
		}
	}
	if validateOnly {
		// A dry run is checked like a send but delivers nothing.
		if failure != nil {
			googleError(w, failure.httpStatus, failure.status, failure.message, fcmError(failure.fcmError))
			return
		}
		writeJSON(w, map[string]string{"name": "projects/" + project + "/messages/fake_message_id"})
		return
	}
	meta := map[string]string{"api": "v1", "project": project, "delivered": "1", "failed": "0"}
	if failure != nil {
		meta["delivered"], meta["failed"], meta["error"] = "0", "1", failure.fcmError
	} else {
		meta["messageId"] = name
	}
	subject := subjectOf(msg.title, msg.body)
	a.Outbox.Add(outbox.Item{Kind: outbox.Push, From: "fcm", To: []string{to}, Subject: subject, Meta: meta, Payload: raw})
	if failure != nil {
		logx.Printf("push", "caught push to %s: %s (FCM answered %s)", to, subject, failure.fcmError)
		googleError(w, failure.httpStatus, failure.status, failure.message, fcmError(failure.fcmError))
		return
	}
	logx.Printf("push", "caught push to %s: %s (not sent)", to, subject)
	writeJSON(w, map[string]string{"name": name})
}

type v1Message struct {
	token, target string
	title, body   string
}

// requestProblem is a 400 that FCM answers before it looks at the target.
type requestProblem struct {
	message string
	details []any
}

func (p *requestProblem) write(w http.ResponseWriter) {
	googleError(w, http.StatusBadRequest, "INVALID_ARGUMENT", p.message, p.details...)
}

// badJSON is how Google's front end refuses JSON that doesn't fit the
// request's protobuf: a BadRequest naming the field, and no FcmError.
func badJSON(field, message string) *requestProblem {
	return &requestProblem{message: message, details: []any{badRequest(field, message)}}
}

func parseV1(raw []byte) (v1Message, bool, *requestProblem) {
	var msg v1Message
	var req map[string]json.RawMessage
	if err := json.Unmarshal(raw, &req); err != nil || req == nil {
		return msg, false, badJSON("", "Invalid JSON payload received. Expected an object.")
	}
	for k := range req {
		if !requestFields[k] {
			return msg, false, badJSON(k, fmt.Sprintf("Invalid JSON payload received. Unknown name %q: Cannot find field.", k))
		}
	}
	validateOnly := false
	for _, k := range []string{"validate_only", "validateOnly"} {
		if v, ok := req[k]; ok && json.Unmarshal(v, &validateOnly) != nil {
			return msg, false, badJSON(k, fmt.Sprintf("Invalid value at '%s' (TYPE_BOOL), %s", k, v))
		}
	}
	var m map[string]json.RawMessage
	if v, ok := req["message"]; ok {
		if json.Unmarshal(v, &m) != nil {
			return msg, false, badJSON("message", fmt.Sprintf("Invalid value at 'message' (type.googleapis.com/google.firebase.fcm.v1.Message), %s", v))
		}
	}
	for k := range m {
		if !messageFields[k] {
			return msg, false, badJSON("message", fmt.Sprintf("Invalid JSON payload received. Unknown name %q at 'message': Cannot find field.", k))
		}
	}
	set := ""
	for _, k := range []string{"token", "topic", "condition"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return msg, false, badJSON("message."+k, fmt.Sprintf("Invalid value at 'message.%s' (TYPE_STRING), %s", k, v))
		}
		if set != "" {
			return msg, false, badJSON("message."+k, fmt.Sprintf("Invalid JSON payload received. Oneof field 'target' is already set. Cannot set '%s'", k))
		}
		set = k
		switch k {
		case "token":
			msg.token, msg.target = s, s
		case "topic":
			msg.target = "/topics/" + strings.TrimPrefix(s, "/topics/")
		case "condition":
			msg.target = s
		}
	}
	if msg.target == "" {
		return msg, false, &requestProblem{message: "Recipient of the message is not set.", details: []any{fcmError("INVALID_ARGUMENT")}}
	}
	if v, ok := m["notification"]; ok && !isNull(v) {
		fields, err := orderedObject(v)
		if err != nil {
			return msg, false, badJSON("message.notification", fmt.Sprintf("Invalid value at 'message.notification' (type.googleapis.com/google.firebase.fcm.v1.Notification), %s", v))
		}
		for _, f := range fields {
			if !notificationFields[f.key] {
				return msg, false, badJSON("message.notification", fmt.Sprintf("Invalid JSON payload received. Unknown name %q at 'message.notification': Cannot find field.", f.key))
			}
			var s string
			if json.Unmarshal(f.value, &s) != nil {
				return msg, false, badJSON("message.notification."+f.key, fmt.Sprintf("Invalid value at 'message.notification.%s' (TYPE_STRING), %s", f.key, f.value))
			}
			switch f.key {
			case "title":
				msg.title = s
			case "body":
				msg.body = s
			}
		}
	}
	if v, ok := m["data"]; ok && !isNull(v) {
		fields, err := orderedObject(v)
		if err != nil {
			return msg, false, badJSON("message.data", fmt.Sprintf("Invalid value at 'message.data' (type.googleapis.com/google.firebase.fcm.v1.Message.DataEntry), %s", v))
		}
		data := map[string]any{}
		for i, f := range fields {
			var s string
			if json.Unmarshal(f.value, &s) != nil {
				field := fmt.Sprintf("message.data[%d].value", i)
				return msg, false, badJSON(field, fmt.Sprintf("Invalid value at '%s' (TYPE_STRING), %s", field, f.value))
			}
			data[f.key] = s
		}
		if key := reservedDataKey(data); key != "" {
			return msg, false, &requestProblem{message: "Request contains an invalid argument.", details: []any{
				fcmError("INVALID_ARGUMENT"), badRequest("message.data", "Invalid data payload key: "+key),
			}}
		}
	}
	return msg, validateOnly, nil
}

func isNull(v json.RawMessage) bool { return string(bytes.TrimSpace(v)) == "null" }

type field struct {
	key   string
	value json.RawMessage
}

// orderedObject is a JSON object's fields in order, as the index in
// "message.data[0].value" counts them.
func orderedObject(raw json.RawMessage) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("not an object")
	}
	var out []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, field{key: t.(string), value: v})
	}
	return out, nil
}

func fcmError(code string) map[string]string {
	return map[string]string{"@type": "type.googleapis.com/google.firebase.fcm.v1.FcmError", "errorCode": code}
}

func badRequest(field, description string) map[string]any {
	return map[string]any{
		"@type":           "type.googleapis.com/google.rpc.BadRequest",
		"fieldViolations": []map[string]string{{"field": field, "description": description}},
	}
}

// googleError writes Google's API error envelope.
func googleError(w http.ResponseWriter, httpStatus int, status, message string, details ...any) {
	body := map[string]any{"code": httpStatus, "message": message, "status": status}
	if len(details) > 0 {
		body["details"] = details
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_ = json.NewEncoder(w).Encode(v)
}
