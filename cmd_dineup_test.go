package main

import (
	"strings"
	"testing"
)

func TestDineUpCommands(t *testing.T) {
	answer := `{"provider":"dineup","action":"order","summary":"dineup order.created → 200","results":[{"function":"dineup-webhook-callback-sandbox","status":200,"event":"order.created","invocation":"inv-1"}]}`
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"an order placed", []string{"order", "tco1"}, `POST /_localaws/api/events/send {"provider":"dineup","action":"order","fields":{"flight":"tco1"}}`},
		{"an order moving on", []string{"order", "7001", "order=9001", "status=delivered", "amount=70.00"},
			`POST /_localaws/api/events/send {"provider":"dineup","action":"order","fields":{"amount":"70.00","flight":"7001","order":"9001","status":"delivered"}}`},
		{"a delivery about a flight", []string{"webhook", "tco1"}, `POST /_localaws/api/events/send {"provider":"dineup","action":"deliver","fields":{"event":"order.updated","flight":"tco1"}}`},
		{"a late delivery of another event", []string{"webhook", "tco1", "flight.updated", "sequence=1", "invoicedAmount=10.00"},
			`POST /_localaws/api/events/send {"provider":"dineup","action":"deliver","fields":{"event":"flight.updated","flight":"tco1","invoicedAmount":"10.00","sequence":"1"}}`},
		{"a ping", []string{"ping"}, `POST /_localaws/api/events/send {"provider":"dineup","action":"ping","fields":{}}`},
		{"an airport's catering", []string{"airport", "KTEB", "off"}, `POST /_localaws/api/dineup/airports {"catered":false,"code":"KTEB"}`},
	} {
		t.Run("sends "+c.name, func(t *testing.T) {
			cl, sent := emailServer(t, answer)
			if err := cl.dineup(c.args); err != nil {
				t.Fatal(err)
			}
			if len(*sent) != 1 || strings.TrimSpace((*sent)[0]) != c.want {
				t.Fatalf("sent %v\nwant %s", *sent, c.want)
			}
		})
	}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"an order without its flight", []string{"order"}, "usage:"},
		{"a field without a value", []string{"order", "tco1", "delivered"}, `"delivered" is not field=value`},
		{"an airport neither on nor off", []string{"airport", "KTEB", "closed"}, "usage:"},
		{"an unknown command", []string{"cater"}, "usage:"},
	} {
		t.Run("refuses "+c.name, func(t *testing.T) {
			cl, sent := emailServer(t, answer)
			if err := cl.dineup(c.args); err == nil || !strings.Contains(err.Error(), c.want) || len(*sent) != 0 {
				t.Fatalf("error %v, sent %v", err, *sent)
			}
		})
	}
}
