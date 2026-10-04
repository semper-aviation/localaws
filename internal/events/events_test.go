package events

import (
	"encoding/json"
	"testing"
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
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Matches(decode(t, c.pattern), decode(t, c.event)); got != c.want {
				t.Fatalf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}
