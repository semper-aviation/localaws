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
		twilioError(w, http.StatusBadRequest, 21604, "A 'To' phone number is required.")
		return
	}
	if from == "" && service == "" {
		twilioError(w, http.StatusBadRequest, 21603, "A 'From' phone number is required.")
		return
	}
	if form.Get("Body") == "" && form.Get("ContentSid") == "" && len(form["MediaUrl"]) == 0 {
		twilioError(w, http.StatusBadRequest, 21602, "Message body is required.")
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
	item := a.Outbox.Add(outbox.Item{
		Kind:    outbox.SMS,
		From:    sender,
		To:      []string{to},
		Subject: subject,
		Meta: map[string]string{
			"sid":                 sid,
			"accountSid":          account,
			"messagingServiceSid": service,
			"status":              "queued",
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
	from := item.From
	if strings.HasPrefix(from, "MG") {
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

// lookup normalises a number the way Lookup v2 does for the common cases:
// a US/CA number needs ten digits (eleven with a leading 1).
func lookup(raw, country string) map[string]any {
	digits := regexp.MustCompile(`\D`).ReplaceAllString(raw, "")
	country = strings.ToUpper(country)
	if country == "" {
		country = "US"
	}
	valid := true
	e164 := "+" + digits
	switch {
	case strings.HasPrefix(raw, "+"):
		valid = len(digits) >= 8 && len(digits) <= 15
	case country == "US" || country == "CA":
		switch {
		case len(digits) == 10:
			e164 = "+1" + digits
		case len(digits) == 11 && digits[0] == '1':
			e164 = "+" + digits
		default:
			valid = false
		}
	default:
		valid = len(digits) >= 6 && len(digits) <= 14
	}
	out := map[string]any{
		"phone_number":           e164,
		"country_code":           country,
		"valid":                  valid,
		"validation_errors":      []string{},
		"calling_country_code":   nil,
		"national_format":        raw,
		"caller_name":            nil,
		"line_type_intelligence": nil,
		"url":                    "https://lookups.twilio.com/v2/PhoneNumbers/" + url.PathEscape(e164),
	}
	if !valid {
		out["validation_errors"] = []string{"TOO_SHORT"}
	}
	if country == "US" || country == "CA" {
		out["calling_country_code"] = "1"
	}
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
