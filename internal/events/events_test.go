package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/schedule"
	"github.com/semper-aviation/localaws/internal/sqs"
)

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMatches(t *testing.T) {
	// The operator-tools classifier's rule, as the manifest carries it.
	nylas := `{"source":["aws.s3"],"detail-type":["Object Created"],"detail":{"bucket":{"name":["goodwin-nylas-sandbox"]},"object":{"key":[{"prefix":"nylas/"}]}}}`
	event := func(bucket, key string) string {
		return `{"source":"aws.s3","detail-type":"Object Created","detail":{"bucket":{"name":"` + bucket + `"},"object":{"key":"` + key + `","size":3}}}`
	}
	cases := []struct {
		name, pattern, event string
		want                 bool
	}{
		{"nylas message matches", nylas, event("goodwin-nylas-sandbox", "nylas/g/m.json"), true},
		{"another prefix does not", nylas, event("goodwin-nylas-sandbox", "webhooks/x.json"), false},
		{"another bucket does not", nylas, event("goodwin-other", "nylas/x.json"), false},
		{"missing field does not", `{"detail":{"reason":["PutObject"]}}`, event("b", "k"), false},
		{"exists true", `{"detail":{"object":{"size":[{"exists":true}]}}}`, event("b", "k"), true},
		{"exists false", `{"detail":{"reason":[{"exists":false}]}}`, event("b", "k"), true},
		{"anything-but", `{"source":[{"anything-but":["aws.events"]}]}`, event("b", "k"), true},
		{"anything-but excludes", `{"source":[{"anything-but":"aws.s3"}]}`, event("b", "k"), false},
		{"suffix", `{"detail":{"object":{"key":[{"suffix":".json"}]}}}`, event("b", "a/b.json"), true},
		{"numeric range", `{"detail":{"object":{"size":[{"numeric":[">",1,"<=",3]}]}}}`, event("b", "k"), true},
		{"numeric out of range", `{"detail":{"object":{"size":[{"numeric":[">",5]}]}}}`, event("b", "k"), false},
		{"wildcard", `{"detail":{"object":{"key":[{"wildcard":"nylas/*/m.json"}]}}}`, event("b", "nylas/g1/m.json"), true},
		{"array event value", `{"resources":["arn:2"]}`, `{"resources":["arn:1","arn:2"]}`, true},
		{"number literal is not a string", `{"n":["1"]}`, `{"n":1}`, false},
		{"suffix ignoring case", `{"detail":{"object":{"key":[{"suffix":{"equals-ignore-case":".JSON"}}]}}}`, event("b", "a/b.json"), true},
		{"prefix ignoring case", `{"detail":{"object":{"key":[{"prefix":{"equals-ignore-case":"NYLAS/"}}]}}}`, event("b", "nylas/m.json"), true},
		{"anything-but a list of prefixes", `{"source":[{"anything-but":{"prefix":["aws.e","aws.s"]}}]}`, event("b", "k"), false},
		{"anything-but another prefix", `{"source":[{"anything-but":{"prefix":"aws.e"}}]}`, event("b", "k"), true},
		{"anything-but a suffix", `{"detail":{"object":{"key":[{"anything-but":{"suffix":".json"}}]}}}`, event("b", "a.json"), false},
		{"anything-but a wildcard", `{"detail":{"object":{"key":[{"anything-but":{"wildcard":"*/lib/*"}}]}}}`, event("b", "a/lib/b"), false},
		{"anything-but a wildcard elsewhere", `{"detail":{"object":{"key":[{"anything-but":{"wildcard":"*/lib/*"}}]}}}`, event("b", "a/bin/b"), true},
		{"anything-but ignoring case", `{"source":[{"anything-but":{"equals-ignore-case":["AWS.S3"]}}]}`, event("b", "k"), false},
		{"$or with one branch matching", `{"detail":{"$or":[{"reason":["DeleteObject"]},{"object":{"size":[{"numeric":["<",5]}]}}]}}`, event("b", "k"), true},
		{"$or with no branch matching", `{"detail":{"$or":[{"reason":["DeleteObject"]},{"object":{"size":[{"numeric":[">",5]}]}}]}}`, event("b", "k"), false},
		{"cidr", `{"ip":[{"cidr":"10.0.0.0/24"}]}`, `{"ip":"10.0.0.7"}`, true},
		{"cidr outside the range", `{"ip":[{"cidr":"10.0.0.0/24"}]}`, `{"ip":"10.0.1.7"}`, false},
		{"escaped wildcard is a literal star", `{"k":[{"wildcard":"a\\*b"}]}`, `{"k":"a*b"}`, true},
		{"escaped wildcard does not match other text", `{"k":[{"wildcard":"a\\*b"}]}`, `{"k":"axxb"}`, false},
		{"exists does not see an intermediate node", `{"detail":{"object":[{"exists":true}]}}`, event("b", "k"), false},
		{"null matches null", `{"v":[null]}`, `{"v":null}`, true},
		{"null does not match an empty string", `{"v":[null]}`, `{"v":""}`, false},
		{"exists false under a missing object", `{"detail":{"request":{"user":[{"exists":false}]}}}`, event("b", "k"), true},
		{"exists true under a missing object", `{"detail":{"request":{"user":[{"exists":true}]}}}`, event("b", "k"), false},
		{"exists false under a missing top-level object", `{"other":{"x":[{"exists":false}]}}`, event("b", "k"), true},
		{"exists false on an intermediate node", `{"detail":{"object":[{"exists":false}]}}`, event("b", "k"), true},
		{"a value under a missing object", `{"detail":{"request":{"user":["u"]}}}`, event("b", "k"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Matches(decode(t, c.pattern), decode(t, c.event)); got != c.want {
				t.Fatalf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}

// An event built in Go, as S3 builds its notifications: the object size is an
// int64, where a pattern's numbers decode as float64.
func TestMatchesGoNumbers(t *testing.T) {
	event := func(size any) map[string]any {
		return map[string]any{"source": "aws.s3", "detail": map[string]any{"object": map[string]any{"key": "k", "size": size}}}
	}
	cases := []struct {
		name, pattern string
		size          any
		want          bool
	}{
		{"numeric range on an int64", `{"detail":{"object":{"size":[{"numeric":[">",1,"<=",3]}]}}}`, int64(3), true},
		{"numeric range excludes an int64", `{"detail":{"object":{"size":[{"numeric":[">",5]}]}}}`, int64(3), false},
		{"exact number on an int64", `{"detail":{"object":{"size":[3]}}}`, int64(3), true},
		{"exact number on another int64", `{"detail":{"object":{"size":[4]}}}`, int64(3), false},
		{"anything-but 0 excludes a 0-byte object", `{"detail":{"object":{"size":[{"anything-but":[0]}]}}}`, int64(0), false},
		{"anything-but 0 keeps a 3-byte object", `{"detail":{"object":{"size":[{"anything-but":[0]}]}}}`, int64(3), true},
		{"anything-but a single 0", `{"detail":{"object":{"size":[{"anything-but":0}]}}}`, int64(0), false},
		{"numeric on an int", `{"detail":{"object":{"size":[{"numeric":["=",3]}]}}}`, 3, true},
		{"numeric on a json.Number", `{"detail":{"object":{"size":[{"numeric":["<",10]}]}}}`, json.Number("3"), true},
		{"a string is not a number", `{"detail":{"object":{"size":[3]}}}`, "3", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Matches(decode(t, c.pattern), event(c.size)); got != c.want {
				t.Fatalf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}

func TestFifoQueueTarget(t *testing.T) {
	logx.SetQuiet(true)
	engine := sqs.NewEngine("000000000000", "us-east-2", func(n string) string { return n })
	engine.Create(sqs.QueueConfig{Name: "events.fifo"})
	bus := &Bus{Engine: engine}
	bus.Add(&Rule{Name: "uploads", Pattern: map[string]any{"source": []any{"aws.s3"}}, Enabled: true, Targets: []Target{{Queue: "events.fifo"}}})
	event := map[string]any{"id": "7bf73129-1428-4cd3-a780-95db273d1602", "source": "aws.s3", "detail-type": "Object Created"}
	bus.Put(event)
	bus.Put(event) // EventBridge retrying the same event
	got, err := engine.Receive(context.Background(), "events.fifo", 10, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].GroupID != "uploads" || got[0].DeduplicationID != "7bf73129-1428-4cd3-a780-95db273d1602" {
		t.Fatalf("got %+v", got)
	}
}

func TestNextSlot(t *testing.T) {
	everyMinute, err := schedule.Parse("cron(* * * * ? *)")
	if err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	early := slot.Add(-2 * time.Millisecond) // the timer woke before the wall clock reached the slot
	if got := nextSlot(everyMinute, early, slot); !got.Equal(slot.Add(time.Minute)) {
		t.Fatalf("after firing %s at %s: next %s, want %s", slot, early, got, slot.Add(time.Minute))
	}
	if got := nextSlot(everyMinute, early, time.Time{}); !got.Equal(slot) {
		t.Fatalf("before any fire: next %s, want %s", got, slot)
	}
}

func TestPutEvents(t *testing.T) {
	logx.SetQuiet(true)
	engine := sqs.NewEngine("000000000000", "us-east-2", func(n string) string { return n })
	engine.Create(sqs.QueueConfig{Name: "things"})
	bus := &Bus{Engine: engine}
	bus.Add(&Rule{Name: "things", Pattern: map[string]any{"source": []any{"app.test"}, "detail": map[string]any{"n": []any{1.0}}}, Enabled: true, Targets: []Target{{Queue: "things"}}})
	api := &API{Bus: bus, Region: "us-east-2", Account: "000000000000"}
	put := func(body string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("X-Amz-Target", "AWSEvents.PutEvents")
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	status, out := put(`{"Entries":[
		{"Source":"app.test","DetailType":"Thing","Detail":"{\"n\":1}","Time":1700000000},
		{"Source":"app.test","DetailType":"Thing","Detail":"{\"n\":2}"},
		{"Source":"app.test","DetailType":"Thing","Detail":"not json"},
		{"Source":"app.test","Detail":"{}"}]}`)
	if status != http.StatusOK || out["FailedEntryCount"] != 2.0 {
		t.Fatalf("%d %v", status, out)
	}
	entries := out["Entries"].([]any)
	if entries[2].(map[string]any)["ErrorCode"] != "MalformedDetail" || entries[3].(map[string]any)["ErrorCode"] != "InvalidArgument" || entries[0].(map[string]any)["EventId"] == "" {
		t.Fatalf("entries %v", entries)
	}
	msgs, err := engine.Peek("things", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("%v %v", err, msgs)
	}
	got := decode(t, msgs[0].Body)
	if got["detail-type"] != "Thing" || got["time"] != "2023-11-14T22:13:20Z" || got["account"] != "000000000000" || got["region"] != "us-east-2" {
		t.Fatalf("event %v", got)
	}
	if status, _ := put(`{"Entries":[]}`); status != http.StatusBadRequest {
		t.Errorf("no entries: %d", status)
	}
}
