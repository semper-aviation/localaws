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
	MaxNumberOfMessages         *int     `json:"MaxNumberOfMessages"`
	WaitTimeSeconds             *int     `json:"WaitTimeSeconds"`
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
		in, err := req.input()
		if err != nil {
			return nil, err
		}
		out, err := a.Engine.Send(name, in)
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
		name, err := a.batchQueue(req.QueueURL, len(req.Entries), func(i int) string { return req.Entries[i].ID })
		if err != nil {
			return nil, err
		}
		total := 0
		for _, entry := range req.Entries {
			total += messageSize(entry.MessageBody, entry.MessageAttributes)
		}
		if total > maxMessageBytes {
			return nil, &Error{"BatchRequestTooLong", "AWS.SimpleQueueService.BatchRequestTooLong",
				fmt.Sprintf("Batch requests cannot be longer than %d bytes. You have sent %d bytes.", maxMessageBytes, total)}
		}
		successful, failed := []any{}, []any{}
		for _, entry := range req.Entries {
			in, err := entry.input()
			var out SendOutput
			if err == nil {
				out, err = a.Engine.Send(name, in)
			}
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
		max := 1
		if n := req.MaxNumberOfMessages; n != nil {
			if *n < 1 || *n > 10 {
				return nil, errRange("MaxNumberOfMessages", *n, "Must be between 1 and 10, if provided.")
			}
			max = *n
		}
		// Without WaitTimeSeconds the queue's ReceiveMessageWaitTimeSeconds applies.
		cfg, _ := a.Engine.Config(name)
		wait := cfg.ReceiveMessageWait
		if n := req.WaitTimeSeconds; n != nil {
			if *n < 0 || *n > int(maxWait/time.Second) {
				return nil, errRange("WaitTimeSeconds", *n, "Must be >= 0 and <= 20, if provided.")
			}
			wait = time.Duration(*n) * time.Second
		}
		var visibility *time.Duration
		if n := req.VisibilityTimeout; n != nil {
			if *n < 0 || *n > int(maxVisibility/time.Second) {
				return nil, errRange("VisibilityTimeout", *n, "Must be >= 0 and <= 43200, if provided.")
			}
			v := time.Duration(*n) * time.Second
			visibility = &v
		}
		deliveries, err := a.Engine.Receive(r.Context(), name, max, wait, visibility)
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
		if req.ReceiptHandle == "" {
			return nil, errMissing("The request must contain the parameter ReceiptHandle.")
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
		name, err := a.batchQueue(req.QueueURL, len(req.Entries), func(i int) string { return req.Entries[i].ID })
		if err != nil {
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
			VisibilityTimeout *int   `json:"VisibilityTimeout"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		if req.ReceiptHandle == "" {
			return nil, errMissing("The request must contain the parameter ReceiptHandle.")
		}
		if req.VisibilityTimeout == nil {
			return nil, errMissing("The request must contain the parameter VisibilityTimeout.")
		}
		return map[string]any{}, a.changeVisibility(name, req.ReceiptHandle, *req.VisibilityTimeout)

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
		name, err := a.batchQueue(req.QueueURL, len(req.Entries), func(i int) string { return req.Entries[i].ID })
		if err != nil {
			return nil, err
		}
		successful, failed := []any{}, []any{}
		for _, entry := range req.Entries {
			if err := a.changeVisibility(name, entry.ReceiptHandle, entry.VisibilityTimeout); err != nil {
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
		cfg := QueueConfig{Name: req.QueueName, Fifo: req.Attributes["FifoQueue"] == "true", ContentBasedDeduplication: req.Attributes["ContentBasedDeduplication"] == "true",
			VisibilityTimeout: DefaultVisibilityTimeout}
		for attr, field := range map[string]*time.Duration{
			"VisibilityTimeout":             &cfg.VisibilityTimeout,
			"DelaySeconds":                  &cfg.Delay,
			"ReceiveMessageWaitTimeSeconds": &cfg.ReceiveMessageWait,
			"MessageRetentionPeriod":        &cfg.MessageRetention,
		} {
			if v, err := strconv.Atoi(req.Attributes[attr]); err == nil {
				*field = time.Duration(v) * time.Second
			}
		}
		if v, err := strconv.Atoi(req.Attributes["MaximumMessageSize"]); err == nil {
			cfg.MaximumMessageSize = v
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
		// Exact, so an explicit VisibilityTimeout of 0 stays 0.
		a.Engine.createExact(cfg)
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
			QueueURL       string   `json:"QueueUrl"`
			AttributeNames []string `json:"AttributeNames"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errInvalid(err.Error())
		}
		name, err := a.queueName(req.QueueURL)
		if err != nil {
			return nil, err
		}
		all, err := a.Engine.Attributes(name)
		if err != nil {
			return nil, err
		}
		// Only the attributes asked for: none at all without AttributeNames.
		attrs := map[string]string{}
		for _, attr := range req.AttributeNames {
			if !queueAttributeNames[attr] {
				return nil, &Error{"InvalidAttributeName", "InvalidAttributeName", "Unknown Attribute " + attr + "."}
			}
			if attr == "All" {
				attrs = all
				break
			}
			if v, ok := all[attr]; ok {
				attrs[attr] = v
			}
		}
		if len(attrs) == 0 {
			return map[string]any{}, nil
		}
		return map[string]any{"Attributes": attrs}, nil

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
		return map[string]any{}, a.Engine.PurgeQueue(name)
	}
	return nil, &Error{"UnsupportedOperation", "AWS.SimpleQueueService.UnsupportedOperation", "localaws does not implement SQS " + action}
}

// queueName takes the queue from the URL's last segment, so a real
// sqs.<region>.amazonaws.com or <region>.queue.amazonaws.com URL (any
// account) names the local queue. SDK v3 sends a request to its QueueUrl's
// host: such a URL arrives here only through the intercept preload; without
// it, `localaws doctor` flags one in the env files.
func (a *API) queueName(queueURL string) (string, error) {
	if queueURL == "" {
		return "", errMissing("The request must contain the parameter QueueUrl.")
	}
	return path.Base(strings.TrimRight(queueURL, "/")), nil
}

// batchQueue checks a batch request, then that its queue exists: SQS fails
// the whole call for a missing queue rather than each entry.
func (a *API) batchQueue(queueURL string, n int, id func(int) string) (string, error) {
	name, err := a.queueName(queueURL)
	if err != nil {
		return "", err
	}
	if err := checkBatch(n, id); err != nil {
		return "", err
	}
	if !a.Engine.Exists(name) {
		return "", errQueueMissing(name)
	}
	return name, nil
}

func (a *API) changeVisibility(name, receipt string, seconds int) error {
	if seconds < 0 || seconds > int(maxVisibility/time.Second) {
		return errRange("VisibilityTimeout", seconds, "Must be >= 0 and <= 43200, if provided.")
	}
	return a.Engine.ChangeVisibility(name, receipt, time.Duration(seconds)*time.Second)
}

// queueAttributeNames are the names GetQueueAttributes accepts.
var queueAttributeNames = map[string]bool{
	"All": true, "Policy": true, "VisibilityTimeout": true, "MaximumMessageSize": true, "MessageRetentionPeriod": true,
	"ApproximateNumberOfMessages": true, "ApproximateNumberOfMessagesNotVisible": true, "CreatedTimestamp": true,
	"LastModifiedTimestamp": true, "QueueArn": true, "ApproximateNumberOfMessagesDelayed": true, "DelaySeconds": true,
	"ReceiveMessageWaitTimeSeconds": true, "RedrivePolicy": true, "FifoQueue": true, "ContentBasedDeduplication": true,
	"KmsMasterKeyId": true, "KmsDataKeyReusePeriodSeconds": true, "DeduplicationScope": true, "FifoThroughputLimit": true,
	"RedriveAllowPolicy": true, "SqsManagedSseEnabled": true,
}

func (s sendRequest) input() (SendInput, error) {
	in := SendInput{
		Body:             s.MessageBody,
		Attributes:       s.MessageAttributes,
		SystemAttributes: s.MessageSystemAttributes,
		GroupID:          s.MessageGroupID,
		DeduplicationID:  s.MessageDeduplicationID,
	}
	if s.DelaySeconds != nil {
		// Checked before the conversion, which overflows for huge values.
		if n := *s.DelaySeconds; n < 0 || n > int(maxDelay/time.Second) {
			return in, errRange("DelaySeconds", n, "Must be >= 0 and <= 900, if provided.")
		}
		d := time.Duration(*s.DelaySeconds) * time.Second
		in.Delay = &d
	}
	return in, nil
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
		if !batchEntryID.MatchString(id(i)) {
			return &Error{"InvalidBatchEntryId", "AWS.SimpleQueueService.InvalidBatchEntryId", "A batch entry id can only contain alphanumeric characters, hyphens and underscores. It can be at most 80 letters long."}
		}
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
