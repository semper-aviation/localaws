package events

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/sqs"
)

// API serves EventBridge's PutEvents (JSON 1.1, X-Amz-Target AWSEvents.*)
// onto the bus, so rules with an event pattern receive the code's own events.
// Every bus name is the default bus.
type API struct {
	Bus     *Bus
	Region  string
	Account string
}

type putEntry struct {
	Source       string   `json:"Source"`
	DetailType   string   `json:"DetailType"`
	Detail       string   `json:"Detail"`
	Resources    []string `json:"Resources"`
	Time         *float64 `json:"Time"`
	EventBusName string   `json:"EventBusName"`
}

type putResult struct {
	EventID      string `json:"EventId,omitempty"`
	ErrorCode    string `json:"ErrorCode,omitempty"`
	ErrorMessage string `json:"ErrorMessage,omitempty"`
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AWSEvents.")
	if action != "PutEvents" {
		writeAWSError(w, http.StatusBadRequest, "UnknownOperationException", "localaws does not implement EventBridge "+action)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeAWSError(w, http.StatusBadRequest, "ValidationException", "unreadable body")
		return
	}
	var req struct {
		Entries []putEntry `json:"Entries"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeAWSError(w, http.StatusBadRequest, "ValidationException", err.Error())
		return
	}
	// https://docs.aws.amazon.com/eventbridge/latest/APIReference/API_PutEvents.html
	if len(req.Entries) < 1 || len(req.Entries) > 10 {
		writeAWSError(w, http.StatusBadRequest, "ValidationException", "1 validation error detected: Value at 'entries' failed to satisfy constraint: Member must have length less than or equal to 10 and greater than or equal to 1")
		return
	}
	results := make([]putResult, 0, len(req.Entries))
	failed := 0
	for _, e := range req.Entries {
		res := a.put(e)
		if res.ErrorCode != "" {
			failed++
		}
		results = append(results, res)
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.Header().Set("x-amzn-RequestId", sqs.NewID())
	_ = json.NewEncoder(w).Encode(map[string]any{"FailedEntryCount": failed, "Entries": results})
}

func (a *API) put(e putEntry) putResult {
	if e.Source == "" || e.DetailType == "" || e.Detail == "" {
		return putResult{ErrorCode: "InvalidArgument", ErrorMessage: "Parameters Source, DetailType and Detail must be specified."}
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(e.Detail), &detail); err != nil || detail == nil {
		return putResult{ErrorCode: "MalformedDetail", ErrorMessage: "Detail is malformed."}
	}
	at := time.Now().UTC()
	if e.Time != nil {
		at = time.Unix(int64(*e.Time), 0).UTC()
	}
	resources := e.Resources
	if resources == nil {
		resources = []string{}
	}
	id := sqs.NewID()
	a.Bus.Put(map[string]any{
		"version":     "0",
		"id":          id,
		"detail-type": e.DetailType,
		"source":      e.Source,
		"account":     a.Account,
		"time":        at.Format("2006-01-02T15:04:05Z"),
		"region":      a.Region,
		"resources":   resources,
		"detail":      detail,
	})
	return putResult{EventID: id}
}

func writeAWSError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": message})
}
