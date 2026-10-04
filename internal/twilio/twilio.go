// Package twilio is the part of Twilio's API the code uses: sending an SMS
// (captured to the outbox) and Lookup v2. The code's client rewrites
// https://<sub>.twilio.com to /_twilio/<sub>, so both hosts land here.
package twilio

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/outbox"
)

// API serves /_twilio/...
type API struct {
	Outbox *outbox.Store
	// AfterSend runs after a message is captured (status callbacks).
	AfterSend func(item outbox.Item)
}

var (
	messagesPath = regexp.MustCompile(`^/_twilio/api/2010-04-01/Accounts/([^/]+)/Messages\.json$`)
	messagePath  = regexp.MustCompile(`^/_twilio/api/2010-04-01/Accounts/([^/]+)/Messages/([^/]+)\.json$`)
	lookupPath   = regexp.MustCompile(`^/_twilio/lookups/v2/PhoneNumbers/([^/]+)$`)
)

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && messagesPath.MatchString(r.URL.Path):
		a.createMessage(w, r, messagesPath.FindStringSubmatch(r.URL.Path)[1])
	case r.Method == http.MethodGet && messagePath.MatchString(r.URL.Path):
		m := messagePath.FindStringSubmatch(r.URL.Path)
		item, ok := a.Outbox.Find(outbox.SMS, m[2])
		if !ok {
			notFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, messageResource(item))
	case r.Method == http.MethodGet && lookupPath.MatchString(r.URL.Path):
		number, _ := url.PathUnescape(lookupPath.FindStringSubmatch(r.URL.Path)[1])
		writeJSON(w, http.StatusOK, lookup(number, r.URL.Query().Get("CountryCode")))
	default:
		notFound(w, r)
	}
}

func (a *API) createMessage(w http.ResponseWriter, r *http.Request, account string) {
	if err := r.ParseForm(); err != nil {
		twilioError(w, http.StatusBadRequest, 20001, "Invalid form body")
		return
	}
	form := r.PostForm
	to := form.Get("To")
	from := form.Get("From")
	service := form.Get("MessagingServiceSid")
	if strings.HasPrefix(from, "MG") && service == "" {
		service, from = from, ""
	}
	if to == "" {
		twilioError(w, http.StatusBadRequest, 21604, "The destination 'To' phone number is required to send an SMS")
		return
	}
	if from == "" && service == "" {
		twilioError(w, http.StatusBadRequest, 21603, "A 'From' or 'MessagingServiceSid' parameter is required to send a message")
		return
	}
	e164, invalid := normalize(to, "US")
	if invalid != "" {
		twilioError(w, http.StatusBadRequest, 21211, fmt.Sprintf("Invalid 'To' Phone Number: %s", to))
		return
	}
	to = e164
	if failure, ok := magicTo[to]; ok {
		twilioError(w, http.StatusBadRequest, failure.code, failure.message)
		return
	}
	if form.Get("Body") == "" && form.Get("ContentSid") == "" && len(form["MediaUrl"]) == 0 {
		twilioError(w, http.StatusBadRequest, 21602, "Message body is required.")
		return
	}
	if utf8.RuneCountInString(form.Get("Body")) > maxBodyLength {
		twilioError(w, http.StatusBadRequest, 21617, "The concatenated message body exceeds the 1600 character limit.")
		return
	}
	if vars := form.Get("ContentVariables"); vars != "" && !json.Valid([]byte(vars)) {
		twilioError(w, http.StatusBadRequest, 21656, "The ContentVariables Parameter is invalid.")
		return
	}
	params := map[string]any{}
	for k := range form {
		if len(form[k]) == 1 {
			params[k] = form.Get(k)
		} else {
			params[k] = form[k]
		}
	}
	if vars := form.Get("ContentVariables"); vars != "" {
		var decoded any
		if json.Unmarshal([]byte(vars), &decoded) == nil {
			params["ContentVariables"] = decoded
		}
	}
	payload, _ := json.Marshal(params)
	sid := "SM" + outbox.NewID(16)
	subject := form.Get("Body")
	if subject == "" {
		subject = "template " + form.Get("ContentSid")
	}
	sender := from
	if sender == "" {
		sender = service
	}
	// A Messaging Service send with no From starts "accepted" (no sender
	// chosen yet); a send from a number, even through a Messaging Service,
	// starts "queued".
	status := "queued"
	if from == "" {
		status = "accepted"
	}
	item := a.Outbox.Add(outbox.Item{
		Kind:    outbox.SMS,
		From:    sender,
		To:      []string{to},
		Subject: subject,
		Meta: map[string]string{
			"sid":                 sid,
			"accountSid":          account,
			"messagingServiceSid": service,
			"status":              status,
			"statusCallback":      form.Get("StatusCallback"),
		},
		Payload: payload,
	})
	logx.Printf("twilio", "caught SMS to %s: %s (not sent)", to, subject)
	writeJSON(w, http.StatusCreated, messageResource(item))
	if a.AfterSend != nil {
		go a.AfterSend(item)
	}
}

// DeliveryCallbacks are the statuses Twilio reports, in order, for a message
// that is delivered. There is no callback for the initial status, so a
// Messaging Service send that started accepted reports queued once its
// sender is chosen:
// https://www.twilio.com/docs/messaging/guides/outbound-message-status-in-status-callbacks
func DeliveryCallbacks(item outbox.Item) []string {
	if item.Meta["status"] == "accepted" {
		return []string{"queued", "sent", "delivered"}
	}
	return []string{"sent", "delivered"}
}

const maxBodyLength = 1600

// magicTo are the To numbers Twilio's test credentials answer with an error
// (https://www.twilio.com/docs/iam/test-credentials), so each failure path
// can be exercised.
var magicTo = map[string]struct {
	code    int
	message string
}{
	"+15005550001": {21211, "Invalid 'To' Phone Number: +15005550001"},
	"+15005550002": {21612, "Message cannot be sent with the current combination of 'To' and/or 'From' parameters"},
	"+15005550003": {21408, "Message blocked: permissions disabled for the destination region"},
	"+15005550004": {21610, "Attempt to send to unsubscribed recipient"},
	"+15005550009": {21614, "'To' number is not a valid mobile number"},
}

func messageResource(item outbox.Item) map[string]any {
	var params map[string]any
	_ = json.Unmarshal(item.Payload, &params)
	body, _ := params["Body"].(string)
	created := item.At.UTC().Format(time.RFC1123Z)
	sid, account := item.Meta["sid"], item.Meta["accountSid"]
	var service any
	if s := item.Meta["messagingServiceSid"]; s != "" {
		service = s
	}
	var from any = item.From
	switch {
	case item.Meta["status"] == "accepted":
		from = nil
	case strings.HasPrefix(item.From, "MG"):
		from = "+15005550006"
	}
	return map[string]any{
		"sid":                   sid,
		"account_sid":           account,
		"messaging_service_sid": service,
		"to":                    item.To[0],
		"from":                  from,
		"body":                  body,
		"status":                item.Meta["status"],
		"num_segments":          "1",
		"num_media":             "0",
		"direction":             "outbound-api",
		"api_version":           "2010-04-01",
		"price":                 nil,
		"price_unit":            "USD",
		"error_code":            nil,
		"error_message":         nil,
		"date_created":          created,
		"date_updated":          created,
		"date_sent":             nil,
		"uri":                   fmt.Sprintf("/2010-04-01/Accounts/%s/Messages/%s.json", account, sid),
		"subresource_uris":      map[string]string{"media": fmt.Sprintf("/2010-04-01/Accounts/%s/Messages/%s/Media.json", account, sid)},
	}
}

// normalize turns a number into E.164 the way Twilio does for the common
// cases, or names the Lookup v2 validation error. North American numbers
// need ten digits whose area code and exchange start 2-9.
func normalize(raw, country string) (string, string) {
	if regexp.MustCompile(`[A-Za-z]`).MatchString(raw) {
		return "", "NOT_A_NUMBER"
	}
	digits := regexp.MustCompile(`\D`).ReplaceAllString(raw, "")
	switch {
	case strings.HasPrefix(strings.TrimSpace(raw), "+"):
	case country == "US" || country == "CA":
		switch {
		case len(digits) < 10:
			return "", "TOO_SHORT"
		case len(digits) == 10:
			digits = "1" + digits
		case len(digits) > 11 || digits[0] != '1':
			return "", "TOO_LONG"
		}
	default:
		if len(digits) < 6 {
			return "", "TOO_SHORT"
		}
		if len(digits) > 14 {
			return "", "TOO_LONG"
		}
		return "+" + digits, ""
	}
	if strings.HasPrefix(digits, "1") {
		national := digits[1:]
		switch {
		case len(national) < 10:
			return "", "TOO_SHORT"
		case len(national) > 10:
			return "", "TOO_LONG"
		case national[0] < '2' || national[3] < '2':
			return "", "INVALID_BUT_POSSIBLE"
		}
		return "+" + digits, ""
	}
	if len(digits) < 8 {
		return "", "TOO_SHORT"
	}
	if len(digits) > 15 {
		return "", "TOO_LONG"
	}
	return "+" + digits, ""
}

// lookup answers Lookup v2's GET /PhoneNumbers/{number}. Every field is
// present; the data packages localaws does not emulate are null, and an
// invalid number has no country or national format.
func lookup(raw, country string) map[string]any {
	country = strings.ToUpper(country)
	if country == "" {
		country = "US"
	}
	e164, invalid := normalize(raw, country)
	out := map[string]any{
		"phone_number":               e164,
		"country_code":               country,
		"valid":                      invalid == "",
		"validation_errors":          nil,
		"calling_country_code":       nil,
		"national_format":            e164,
		"caller_name":                nil,
		"sim_swap":                   nil,
		"call_forwarding":            nil,
		"line_status":                nil,
		"line_type_intelligence":     nil,
		"identity_match":             nil,
		"reassigned_number":          nil,
		"sms_pumping_risk":           nil,
		"phone_number_quality_score": nil,
		"pre_fill":                   nil,
	}
	switch {
	case invalid != "":
		e164 = raw
		out["phone_number"] = raw
		out["validation_errors"] = []string{invalid}
		out["country_code"] = nil
		out["national_format"] = nil
	case strings.HasPrefix(e164, "+1"):
		n := e164[2:]
		out["national_format"] = fmt.Sprintf("(%s) %s-%s", n[:3], n[3:6], n[6:])
		out["calling_country_code"] = "1"
		if country != "CA" {
			out["country_code"] = "US"
		}
	}
	out["url"] = "https://lookups.twilio.com/v2/PhoneNumbers/" + url.PathEscape(e164)
	return out
}

func notFound(w http.ResponseWriter, r *http.Request) {
	twilioError(w, http.StatusNotFound, 20404, "The requested resource "+r.URL.Path+" was not found (localaws emulates sending messages and Lookup v2)")
}

func twilioError(w http.ResponseWriter, status, code int, message string) {
	writeJSON(w, status, map[string]any{
		"code":      code,
		"message":   message,
		"more_info": fmt.Sprintf("https://www.twilio.com/docs/errors/%d", code),
		"status":    status,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
