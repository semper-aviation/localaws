package sqs

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// API serves the SQS JSON protocol (awsJson1_0, X-Amz-Target: AmazonSQS.*),
// which is what @aws-sdk/client-sqs v3 speaks.
type API struct {
	Engine *Engine
}

type sendRequest struct {
	QueueURL                string               `json:"QueueUrl"`
	MessageBody             string               `json:"MessageBody"`
	DelaySeconds            *int                 `json:"DelaySeconds"`
	MessageAttributes       map[string]Attribute `json:"MessageAttributes"`
	MessageSystemAttributes map[string]Attribute `json:"MessageSystemAttributes"`
	MessageGroupID          string               `json:"MessageGroupId"`
	MessageDeduplicationID  string               `json:"MessageDeduplicationId"`
}

type batchSendEntry struct {
	ID string `json:"Id"`
	sendRequest
}

type receiveRequest struct {
	QueueURL                    string   `json:"QueueUrl"`
	MaxNumberOfMessages         int      `json:"MaxNumberOfMessages"`
	WaitTimeSeconds             int      `json:"WaitTimeSeconds"`
	VisibilityTimeout           *int     `json:"VisibilityTimeout"`
	AttributeNames              []string `json:"AttributeNames"`
	MessageSystemAttributeNames []string `json:"MessageSystemAttributeNames"`
	MessageAttributeNames       []string `json:"MessageAttributeNames"`
}

type receivedMessage struct {
	MessageID              string               `json:"MessageId"`
	ReceiptHandle          string               `json:"ReceiptHandle"`
	MD5OfBody              string               `json:"MD5OfBody"`
	Body                   string               `json:"Body"`
	Attributes             map[string]string    `json:"Attributes,omitempty"`
	MD5OfMessageAttributes string               `json:"MD5OfMessageAttributes,omitempty"`
	MessageAttributes      map[string]Attribute `json:"MessageAttributes,omitempty"`
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, errInvalid("unreadable body"))
		return
	}
	if len(body) == 0 {
		body = []byte("{}")
	}
	result, err := a.dispatch(r, action, body)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	w.Header().Set("x-amzn-RequestId", NewID())
	_ = json.NewEncoder(w).Encode(result)
}

func (a *API) dispatch(r *http.Request, action string, body []byte) (any, error) {
	switch action {
	case "SendMessage":
		var req sendRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		out, err := a.Engine.Send(name, req.input())
		if err != nil {
			return nil, err
		}
		return sendResponse(out, ""), nil

	case "SendMessageBatch":
		var req struct {
			QueueURL string           `json:"QueueUrl"`
			Entries  []batchSendEntry `json:"Entries"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		if err := checkBatch(len(req.Entries), func(i int) string { return req.Entries[i].ID }); err != nil {
			return nil, err
		}
		successful, failed := []any{}, []any{}
		for _, entry := range req.Entries {
			out, err := a.Engine.Send(name, entry.input())
			if err != nil {
				failed = append(failed, batchFailure(entry.ID, err))
				continue
			}
			successful = append(successful, sendResponse(out, entry.ID))
		}
		return map[string]any{"Successful": successful, "Failed": failed}, nil

	case "ReceiveMessage":
		var req receiveRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		var visibility *time.Duration
		if req.VisibilityTimeout != nil {
			v := time.Duration(*req.VisibilityTimeout) * time.Second
			visibility = &v
		}
		deliveries, err := a.Engine.Receive(r.Context(), name, req.MaxNumberOfMessages, time.Duration(req.WaitTimeSeconds)*time.Second, visibility)
		if err != nil {
			return nil, err
		}
		systemNames := append(append([]string{}, req.AttributeNames...), req.MessageSystemAttributeNames...)
		messages := make([]receivedMessage, 0, len(deliveries))
		for _, d := range deliveries {
			attrs := selectAttributes(d.Message.Attributes, req.MessageAttributeNames)
			msg := receivedMessage{
				MessageID:         d.ID,
				ReceiptHandle:     d.ReceiptHandle,
				MD5OfBody:         d.MD5OfBody,
				Body:              d.Body,
				Attributes:        SystemAttributes(d.Message, systemNames, a.Engine.account),
				MessageAttributes: attrs,
			}
			if len(attrs) > 0 {
				msg.MD5OfMessageAttributes = MD5OfAttributes(attrs)
			}
			messages = append(messages, msg)
		}
		if len(messages) == 0 {
			return map[string]any{}, nil
		}
		return map[string]any{"Messages": messages}, nil

	case "DeleteMessage":
		var req struct {
			QueueURL      string `json:"QueueUrl"`
			ReceiptHandle string `json:"ReceiptHandle"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, a.Engine.DeleteMessage(name, req.ReceiptHandle)

	case "DeleteMessageBatch":
		var req struct {
			QueueURL string `json:"QueueUrl"`
			Entries  []struct {
				ID            string `json:"Id"`
				ReceiptHandle string `json:"ReceiptHandle"`
			} `json:"Entries"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		if err := checkBatch(len(req.Entries), func(i int) string { return req.Entries[i].ID }); err != nil {
			return nil, err
		}
		successful, failed := []any{}, []any{}
		for _, entry := range req.Entries {
			if err := a.Engine.DeleteMessage(name, entry.ReceiptHandle); err != nil {
				failed = append(failed, batchFailure(entry.ID, err))
				continue
			}
			successful = append(successful, map[string]string{"Id": entry.ID})
		}
		return map[string]any{"Successful": successful, "Failed": failed}, nil

	case "ChangeMessageVisibility":
		var req struct {
			QueueURL          string `json:"QueueUrl"`
			ReceiptHandle     string `json:"ReceiptHandle"`
			VisibilityTimeout int    `json:"VisibilityTimeout"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, a.Engine.ChangeVisibility(name, req.ReceiptHandle, time.Duration(req.VisibilityTimeout)*time.Second)

	case "ChangeMessageVisibilityBatch":
		var req struct {
			QueueURL string `json:"QueueUrl"`
			Entries  []struct {
				ID                string `json:"Id"`
				ReceiptHandle     string `json:"ReceiptHandle"`
				VisibilityTimeout int    `json:"VisibilityTimeout"`
			} `json:"Entries"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		successful, failed := []any{}, []any{}
		for _, entry := range req.Entries {
			if err := a.Engine.ChangeVisibility(name, entry.ReceiptHandle, time.Duration(entry.VisibilityTimeout)*time.Second); err != nil {
				failed = append(failed, batchFailure(entry.ID, err))
				continue
			}
			successful = append(successful, map[string]string{"Id": entry.ID})
		}
		return map[string]any{"Successful": successful, "Failed": failed}, nil

	case "GetQueueUrl":
		var req struct {
			QueueName string `json:"QueueName"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		if !a.Engine.Exists(req.QueueName) {
			return nil, errQueueMissing(req.QueueName)
		}
		return map[string]string{"QueueUrl": a.Engine.URL(req.QueueName)}, nil

	case "CreateQueue":
		var req struct {
			QueueName  string            `json:"QueueName"`
			Attributes map[string]string `json:"Attributes"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		if req.QueueName == "" {
			return nil, errMissing("The request must contain the parameter QueueName.")
		}
		cfg := QueueConfig{Name: req.QueueName, Fifo: req.Attributes["FifoQueue"] == "true", ContentBasedDeduplication: req.Attributes["ContentBasedDeduplication"] == "true"}
		if v, err := strconv.Atoi(req.Attributes["VisibilityTimeout"]); err == nil {
			cfg.VisibilityTimeout = time.Duration(v) * time.Second
		}
		if v, err := strconv.Atoi(req.Attributes["DelaySeconds"]); err == nil {
			cfg.Delay = time.Duration(v) * time.Second
		}
		if policy := req.Attributes["RedrivePolicy"]; policy != "" {
			var redrive struct {
				DeadLetterTargetArn string `json:"deadLetterTargetArn"`
				MaxReceiveCount     any    `json:"maxReceiveCount"`
			}
			if err := json.Unmarshal([]byte(policy), &redrive); err == nil {
				cfg.DeadLetterQueue = lastSegment(redrive.DeadLetterTargetArn, ":")
				cfg.MaxReceiveCount, _ = strconv.Atoi(fmt.Sprint(redrive.MaxReceiveCount))
			}
		}
		a.Engine.Create(cfg)
		return map[string]string{"QueueUrl": a.Engine.URL(req.QueueName)}, nil

	case "DeleteQueue":
		var req struct {
			QueueURL string `json:"QueueUrl"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, a.Engine.DeleteQueue(name)

	case "ListQueues":
		var req struct {
			QueueNamePrefix string `json:"QueueNamePrefix"`
		}
		_ = json.Unmarshal(body, &req)
		urls := []string{}
		for _, name := range a.Engine.Names() {
			if strings.HasPrefix(name, req.QueueNamePrefix) {
				urls = append(urls, a.Engine.URL(name))
			}
		}
		return map[string]any{"QueueUrls": urls}, nil

	case "GetQueueAttributes":
		var req struct {
			QueueURL string `json:"QueueUrl"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		for _, s := range a.Engine.Stats() {
			if s.Name != name {
				continue
			}
			attrs := map[string]string{
				"QueueArn":                              a.Engine.ARN(name),
				"ApproximateNumberOfMessages":           strconv.Itoa(s.Visible),
				"ApproximateNumberOfMessagesNotVisible": strconv.Itoa(s.InFlight),
				"ApproximateNumberOfMessagesDelayed":    strconv.Itoa(s.Delayed),
				"VisibilityTimeout":                     strconv.Itoa(s.VisibilityTimeoutSeconds),
				"FifoQueue":                             strconv.FormatBool(s.Fifo),
			}
			if s.DLQ != "" {
				attrs["RedrivePolicy"] = fmt.Sprintf(`{"deadLetterTargetArn":"%s","maxReceiveCount":%d}`, a.Engine.ARN(s.DLQ), s.MaxReceiveCount)
			}
			return map[string]any{"Attributes": attrs}, nil
		}
		return nil, errQueueMissing(name)

	case "PurgeQueue":
		var req struct {
			QueueURL string `json:"QueueUrl"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, a.Engine.Purge(name)
	}
	return nil, &Error{"UnsupportedOperation", "AWS.SimpleQueueService.UnsupportedOperation", "localaws does not implement SQS " + action}
}

// queueName takes the queue from the URL's last segment. Only URLs on
// localaws arrive here: SDK v3 sends a request to its QueueUrl's host, so a
// real sqs.<region>.amazonaws.com URL goes to AWS (`localaws doctor` flags
// one in the env files).
func (a *API) queueName(queueURL string) (string, error) {
	if queueURL == "" {
		return "", errMissing("The request must contain the parameter QueueUrl.")
	}
	return path.Base(strings.TrimRight(queueURL, "/")), nil
}

func (s sendRequest) input() SendInput {
	in := SendInput{
		Body:             s.MessageBody,
		Attributes:       s.MessageAttributes,
		SystemAttributes: s.MessageSystemAttributes,
		GroupID:          s.MessageGroupID,
		DeduplicationID:  s.MessageDeduplicationID,
	}
	if s.DelaySeconds != nil {
		d := time.Duration(*s.DelaySeconds) * time.Second
		in.Delay = &d
	}
	return in
}

func sendResponse(out SendOutput, id string) map[string]string {
	resp := map[string]string{"MessageId": out.MessageID, "MD5OfMessageBody": out.MD5OfBody}
	if id != "" {
		resp["Id"] = id
	}
	if out.MD5OfAttributes != "" {
		resp["MD5OfMessageAttributes"] = out.MD5OfAttributes
	}
	if out.SequenceNumber != "" {
		resp["SequenceNumber"] = out.SequenceNumber
	}
	return resp
}

func batchFailure(id string, err error) map[string]any {
	code, msg := "InternalError", err.Error()
	if e, ok := AsError(err); ok {
		code, msg = e.Code, e.Message
	}
	return map[string]any{"Id": id, "SenderFault": true, "Code": code, "Message": msg}
}

func checkBatch(n int, id func(int) string) error {
	if n == 0 {
		return &Error{"EmptyBatchRequest", "AWS.SimpleQueueService.EmptyBatchRequest", "There should be at least one entry in the request."}
	}
	if n > 10 {
		return &Error{"TooManyEntriesInBatchRequest", "AWS.SimpleQueueService.TooManyEntriesInBatchRequest", "Maximum number of entries per request are 10."}
	}
	seen := map[string]bool{}
	for i := 0; i < n; i++ {
		if seen[id(i)] {
			return &Error{"BatchEntryIdsNotDistinct", "AWS.SimpleQueueService.BatchEntryIdsNotDistinct", "Id " + id(i) + " repeated."}
		}
		seen[id(i)] = true
	}
	return nil
}

// SystemAttributes returns the requested system attributes ("All" for every one).
func SystemAttributes(m Message, names []string, account string) map[string]string {
	all := map[string]string{
		"SenderId":                         account,
		"SentTimestamp":                    strconv.FormatInt(m.SentAt.UnixMilli(), 10),
		"ApproximateReceiveCount":          strconv.Itoa(m.ReceiveCount),
		"ApproximateFirstReceiveTimestamp": strconv.FormatInt(m.FirstReceivedAt.UnixMilli(), 10),
	}
	if m.GroupID != "" {
		all["MessageGroupId"] = m.GroupID
	}
	if m.SequenceNumber != "" { // FIFO only
		all["MessageDeduplicationId"] = m.DeduplicationID
		all["SequenceNumber"] = m.SequenceNumber
	}
	if m.DeadLetterSource != "" {
		all["DeadLetterQueueSourceArn"] = m.DeadLetterSource
	}
	if trace, ok := m.SystemAttributes["AWSTraceHeader"]; ok && trace.StringValue != nil {
		all["AWSTraceHeader"] = *trace.StringValue
	}
	out := map[string]string{}
	for _, name := range names {
		if name == "All" {
			return all
		}
		if v, ok := all[name]; ok {
			out[name] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func selectAttributes(attrs map[string]Attribute, names []string) map[string]Attribute {
	if len(attrs) == 0 || len(names) == 0 {
		return nil
	}
	out := map[string]Attribute{}
	for key, value := range attrs {
		for _, name := range names {
			if name == "All" || name == ".*" || name == key ||
				(strings.HasSuffix(name, ".*") && strings.HasPrefix(key, strings.TrimSuffix(name, "*"))) {
				out[key] = value
				break
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func writeError(w http.ResponseWriter, err error) {
	e, ok := AsError(err)
	if !ok {
		e = &Error{"InternalError", "InternalError", err.Error()}
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	w.Header().Set("x-amzn-query-error", e.QueryCode+";Sender")
	w.Header().Set("x-amzn-RequestId", NewID())
	status := http.StatusBadRequest
	if e.Code == "InternalError" {
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws.sqs#" + e.Code, "message": e.Message})
}

func lastSegment(s, sep string) string {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[i+len(sep):]
	}
	return s
}
