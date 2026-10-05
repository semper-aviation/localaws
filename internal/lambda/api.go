package lambda

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// API serves Lambda's Invoke operation and function URLs.
type API struct {
	Manager *Manager
}

// ServeInvoke handles POST /2015-03-31/functions/{name}/invocations.
func (a *API) ServeInvoke(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/2015-03-31/functions/")
	rawName, action, _ := strings.Cut(rest, "/")
	name, _ := url.PathUnescape(rawName)
	if action != "invocations" || r.Method != http.MethodPost {
		writeLambdaError(w, http.StatusNotFound, "ResourceNotFoundException", "localaws implements only Invoke for Lambda")
		return
	}
	resolved, ok := a.Manager.Resolve(name)
	if !ok {
		writeLambdaError(w, http.StatusNotFound, "ResourceNotFoundException", "Function not found: "+a.Manager.ARN(name))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxSyncPayloadBytes+1))
	if err != nil || len(body) > MaxSyncPayloadBytes {
		writeManagerError(w, &RequestTooLargeError{MaxSyncPayloadBytes})
		return
	}
	if len(body) > 0 && !json.Valid(body) {
		writeLambdaError(w, http.StatusBadRequest, "InvalidRequestContentException", "Could not parse request body into json: the payload is not valid JSON")
		return
	}
	// The response's request ID is the invocation's awsRequestId, so the
	// caller's logs line up with the function's.
	switch r.Header.Get("X-Amz-Invocation-Type") {
	case "Event":
		id, err := a.Manager.invokeAsync(resolved, body, "Invoke API (Event)", nil)
		if err != nil {
			writeManagerError(w, err)
			return
		}
		w.Header().Set("x-amzn-RequestId", id)
		w.WriteHeader(http.StatusAccepted)
	case "DryRun":
		w.Header().Set("x-amzn-RequestId", requestID())
		w.WriteHeader(http.StatusNoContent)
	default:
		res, err := a.Manager.Invoke(r.Context(), resolved, body, "Invoke API")
		if err != nil {
			writeManagerError(w, err)
			return
		}
		w.Header().Set("x-amzn-RequestId", res.RequestID)
		w.Header().Set("X-Amz-Executed-Version", "$LATEST")
		w.Header().Set("Content-Type", "application/json")
		if res.Failed() {
			w.Header().Set("X-Amz-Function-Error", res.FunctionError)
		}
		if r.Header.Get("X-Amz-Log-Type") == "Tail" {
			w.Header().Set("X-Amz-Log-Result", base64.StdEncoding.EncodeToString(tail(res.Logs, 4096)))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res.Payload)
	}
}

// ServeFunctionURL handles /lambda-url/{function}/{path...} the way a
// Lambda function URL does (payload format 2.0, auth type NONE).
func (a *API) ServeFunctionURL(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/lambda-url/")
	rawName, rawPath, _ := strings.Cut(rest, "/")
	name, ok := a.Manager.Resolve(rawName)
	spec, found := a.Manager.Spec(name)
	if !ok || !found || !spec.FunctionURL {
		http.Error(w, `{"Message":"localaws: no function URL for `+rawName+`"}`, http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxSyncPayloadBytes+1))
	if err != nil || len(body) > MaxSyncPayloadBytes {
		http.Error(w, `{"Message":"Request Entity Too Large"}`, http.StatusRequestEntityTooLarge)
		return
	}
	event := urlEvent(r, "/"+rawPath, body)
	payload, _ := json.Marshal(event)
	res, err := a.Manager.Invoke(r.Context(), name, payload, "function URL "+r.Method+" /"+rawPath)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	// Function URLs name the invocation, as the Invoke API does.
	w.Header().Set("x-amzn-RequestId", res.RequestID)
	if res.Failed() {
		writeURLError(w)
		return
	}
	writeURLResponse(w, res.Payload)
}

func writeURLError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write([]byte(`{"Message":"Internal Server Error"}`))
}

func urlEvent(r *http.Request, rawPath string, body []byte) map[string]any {
	headers := map[string]string{}
	var cookies []string
	for key, values := range r.Header {
		lower := strings.ToLower(key)
		if lower == "cookie" {
			for _, v := range values {
				for _, c := range strings.Split(v, ";") {
					if c = strings.TrimSpace(c); c != "" {
						cookies = append(cookies, c)
					}
				}
			}
			continue
		}
		headers[lower] = strings.Join(values, ",")
	}
	headers["host"] = r.Host
	sourceIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	now := time.Now().UTC()
	urlID := "localaws"
	event := map[string]any{
		"version":        "2.0",
		"routeKey":       "$default",
		"rawPath":        rawPath,
		"rawQueryString": r.URL.RawQuery,
		"headers":        headers,
		"requestContext": map[string]any{
			"accountId":      "anonymous",
			"apiId":          urlID,
			"authentication": nil,
			"authorizer":     nil, // set only for the AWS_IAM auth type
			"domainName":     r.Host,
			"domainPrefix":   urlID,
			"http": map[string]any{
				"method":    r.Method,
				"path":      rawPath,
				"protocol":  r.Proto,
				"sourceIp":  sourceIP,
				"userAgent": r.UserAgent(),
			},
			"requestId": requestID(),
			"routeKey":  "$default",
			"stage":     "$default",
			"time":      now.Format("02/Jan/2006:15:04:05 -0700"),
			"timeEpoch": now.UnixMilli(),
		},
		"isBase64Encoded": false,
	}
	if len(cookies) > 0 {
		event["cookies"] = cookies
	}
	if query := r.URL.Query(); len(query) > 0 {
		params := map[string]string{}
		for key, values := range query {
			params[key] = strings.Join(values, ",")
		}
		event["queryStringParameters"] = params
	}
	if len(body) > 0 {
		if isTextContent(r.Header.Get("Content-Type")) {
			event["body"] = string(body)
		} else {
			event["body"] = base64.StdEncoding.EncodeToString(body)
			event["isBase64Encoded"] = true
		}
	}
	return event
}

// isTextContent mirrors function URLs: JSON, XML, JavaScript and text/* pass
// through as text; everything else (form posts included) is base64-encoded.
func isTextContent(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch {
	case strings.HasPrefix(mediaType, "text/"),
		mediaType == "application/json",
		strings.HasSuffix(mediaType, "+json"),
		mediaType == "application/xml",
		strings.HasSuffix(mediaType, "+xml"),
		mediaType == "application/javascript":
		return true
	}
	return false
}

func writeURLResponse(w http.ResponseWriter, payload []byte) {
	var structured struct {
		StatusCode      *int              `json:"statusCode"`
		Headers         map[string]string `json:"headers"`
		Cookies         []string          `json:"cookies"`
		Body            *string           `json:"body"`
		IsBase64Encoded bool              `json:"isBase64Encoded"`
	}
	if err := json.Unmarshal(payload, &structured); err != nil || structured.StatusCode == nil {
		// Anything that is not a {statusCode,...} object is returned as JSON.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
		return
	}
	// Function URLs accept 100 to 599; what they answer for anything else
	// isn't documented, so it is treated as a malformed response.
	if code := *structured.StatusCode; code < 100 || code > 599 {
		writeURLError(w)
		return
	}
	keys := make([]string, 0, len(structured.Headers))
	for key := range structured.Headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		w.Header().Set(key, structured.Headers[key])
	}
	for _, cookie := range structured.Cookies {
		w.Header().Add("Set-Cookie", cookie)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(*structured.StatusCode)
	if structured.Body == nil {
		return
	}
	if structured.IsBase64Encoded {
		decoded, err := base64.StdEncoding.DecodeString(*structured.Body)
		if err == nil {
			_, _ = w.Write(decoded)
			return
		}
	}
	_, _ = w.Write([]byte(*structured.Body))
}

func writeManagerError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrUnknownFunction) {
		writeLambdaError(w, http.StatusNotFound, "ResourceNotFoundException", err.Error())
		return
	}
	var tooLarge *RequestTooLargeError
	if errors.As(err, &tooLarge) {
		writeLambdaError(w, http.StatusRequestEntityTooLarge, "RequestTooLargeException", err.Error())
		return
	}
	writeLambdaError(w, http.StatusConflict, "ResourceConflictException", err.Error())
}

func writeLambdaError(w http.ResponseWriter, status int, errorType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-amzn-ErrorType", errorType)
	if w.Header().Get("x-amzn-RequestId") == "" {
		w.Header().Set("x-amzn-RequestId", requestID())
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"Type": "User", "message": message, "__type": errorType})
}

func tail(lines []string, maxBytes int) []byte {
	joined := strings.Join(lines, "\n")
	if len(joined) > maxBytes {
		joined = joined[len(joined)-maxBytes:]
	}
	return []byte(joined)
}
