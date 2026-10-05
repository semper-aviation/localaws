package s3

import (
	"bufio"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreKeys(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.CreateBucket("bkt")
	// Keys a plain file tree would collide on or escape with, including two
	// that differ only in case (one file on a default macOS disk).
	keys := []string{"a", "a/b", "a/", "a//b", "./x", "../y", "100%", "plus+sign", "spaces in name", "x.__obj__", "ünïcode/文件", "Tail/IMG.JPG", "tail/img.jpg"}
	for _, key := range keys {
		if _, err := store.Put("bkt", Meta{Key: key}, strings.NewReader(key)); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	got, err := store.Keys("bkt")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"../y", "./x", "100%", "Tail/IMG.JPG", "a", "a/", "a//b", "a/b", "plus+sign", "spaces in name", "tail/img.jpg", "x.__obj__", "ünïcode/文件"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Keys = %q\nwant   %q", got, want)
	}
	for _, key := range keys {
		_, f, err := store.Open("bkt", key)
		if err != nil {
			t.Fatalf("Open(%q): %v", key, err)
		}
		body, _ := io.ReadAll(f)
		f.Close()
		if string(body) != key {
			t.Fatalf("Open(%q) read %q", key, body)
		}
	}
	_ = filepath.WalkDir(filepath.Join(root, "bkt"), func(path string, d fs.DirEntry, err error) error {
		if strings.ToLower(d.Name()) != d.Name() && !strings.Contains(d.Name(), "%") {
			t.Errorf("%s has an unescaped uppercase letter", path)
		}
		return nil
	})
}

func TestStoreOpensObjectsSavedBeforeCaseEscaping(t *testing.T) {
	root := t.TempDir()
	store, _ := NewStore(root)
	_ = store.CreateBucket("bkt")
	if _, err := store.Put("bkt", Meta{Key: "N1AB/Photo.JPG"}, strings.NewReader("jpeg")); err != nil {
		t.Fatal(err)
	}
	// Put it back the way older versions named it: N1AB/Photo.JPG.__obj__.
	encodedDir, legacyDir := filepath.Join(root, "bkt", encodeSegment("N1AB")), filepath.Join(root, "bkt", "N1AB")
	for _, sfx := range []string{objectSuffix, metaSuffix} {
		if err := os.Rename(filepath.Join(encodedDir, encodeSegment("Photo.JPG")+sfx), filepath.Join(encodedDir, "Photo.JPG"+sfx)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(encodedDir, legacyDir); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	_, f, err := reopened.Open("bkt", "N1AB/Photo.JPG")
	if err != nil {
		t.Fatalf("the old object is gone: %v", err)
	}
	body, _ := io.ReadAll(f)
	f.Close()
	if keys, _ := reopened.Keys("bkt"); string(body) != "jpeg" || !reflect.DeepEqual(keys, []string{"N1AB/Photo.JPG"}) {
		t.Fatalf("read %q, keys %q", body, keys)
	}
}

func TestChunkedReader(t *testing.T) {
	cases := map[string]string{
		// STREAMING-UNSIGNED-PAYLOAD-TRAILER, what SDK v3 sends for a stream.
		"unsigned with trailer": "5\r\nhello\r\n6\r\n world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n",
		// STREAMING-AWS4-HMAC-SHA256-PAYLOAD, with chunk signatures.
		"signed": "5;chunk-signature=abc\r\nhello\r\n6;chunk-signature=def\r\n world\r\n0;chunk-signature=0\r\n\r\n",
	}
	for name, encoded := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := io.ReadAll(&chunkedReader{r: bufio.NewReader(strings.NewReader(encoded))})
			if err != nil || string(got) != "hello world" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
	// A negative size used to slice p[:negative] and panic the server.
	for name, encoded := range map[string]string{
		"negative size":   "-5\r\nhello\r\n0\r\n\r\n",
		"size over 5 GiB": "140000001\r\nhello\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := io.ReadAll(&chunkedReader{r: bufio.NewReader(strings.NewReader(encoded))}); err == nil {
				t.Fatal("read a corrupt aws-chunked body without an error")
			}
		})
	}
}

func TestEventKey(t *testing.T) {
	if got := eventKey("nylas/grant 1/a+b:c.json"); got != "nylas/grant+1/a%2Bb%3Ac.json" {
		t.Fatalf("eventKey = %q", got)
	}
}

func TestParseRange(t *testing.T) {
	cases := []struct {
		header     string
		start, end int64
		ok         bool
	}{
		{"bytes=0-4", 0, 4, true},
		{"bytes=5-", 5, 9, true},
		{"bytes=-3", 7, 9, true},
		{"bytes=8-100", 8, 9, true},
		{"bytes=10-12", 0, 0, false},
		{"bytes=0-1,4-5", 0, 0, false},
	}
	for _, c := range cases {
		start, end, ok := parseRange(c.header, 10)
		if ok != c.ok || (ok && (start != c.start || end != c.end)) {
			t.Errorf("parseRange(%q) = %d-%d %v", c.header, start, end, ok)
		}
	}

	t.Run("any range of an empty object is 416", func(t *testing.T) {
		api := newTestAPI(t)
		api.do("PUT", "/bkt/empty", "", nil)
		for _, rng := range []string{"bytes=0-", "bytes=0-0", "bytes=-1"} {
			rec := api.do("GET", "/bkt/empty", "", map[string]string{"Range": rng})
			if rec.Code != http.StatusRequestedRangeNotSatisfiable || errorCode(rec) != "InvalidRange" || rec.Header().Get("Content-Range") != "bytes */0" {
				t.Errorf("%s: %d %q Content-Range %q", rng, rec.Code, errorCode(rec), rec.Header().Get("Content-Range"))
			}
		}
	})
}

// testAPI is an API over a fresh store with bucket "bkt", which sends
// EventBridge notifications to events.
type testAPI struct {
	*API
	events []map[string]any
}

func newTestAPI(t *testing.T) *testAPI {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.CreateBucket("bkt")
	api := &testAPI{}
	api.API = &API{Store: store, Region: "us-east-2", Account: "000000000000", EventBridge: map[string]bool{"bkt": true},
		Notify: func(e map[string]any) { api.events = append(api.events, e) }}
	return api
}

func (a *testAPI) do(method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

// errorCode is the <Code> of an S3 error response ("" for none).
func errorCode(rec *httptest.ResponseRecorder) string {
	var e struct {
		Code string `xml:"Code"`
	}
	_ = xml.Unmarshal(rec.Body.Bytes(), &e)
	return e.Code
}

func md5Base64(s string) string {
	sum := md5.Sum([]byte(s))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestPutObjectValidation(t *testing.T) {
	tags := func(n int) string {
		var parts []string
		for i := 0; i < n; i++ {
			parts = append(parts, fmt.Sprintf("k%d=v", i))
		}
		return strings.Join(parts, "&")
	}
	cases := []struct {
		name     string
		key      string
		headers  map[string]string
		status   int
		code     string
		existing bool
	}{
		{"a matching Content-MD5 is stored", "k", map[string]string{"Content-MD5": md5Base64("body")}, 200, "", false},
		{"a Content-MD5 of other bytes is BadDigest", "k", map[string]string{"Content-MD5": md5Base64("other")}, 400, "BadDigest", false},
		{"a Content-MD5 that is not an MD5 is InvalidDigest", "k", map[string]string{"Content-MD5": "bm90LW1kNQ=="}, 400, "InvalidDigest", false},
		{"a key over 1,024 bytes is KeyTooLongError", strings.Repeat("k/", 512) + "k", nil, 400, "KeyTooLongError", false},
		{"2 KB of user metadata is stored", "k", map[string]string{"x-amz-meta-big": strings.Repeat("v", 2045)}, 200, "", false},
		{"user metadata over 2 KB is MetadataTooLarge", "k", map[string]string{"x-amz-meta-big": strings.Repeat("v", 2046)}, 400, "MetadataTooLarge", false},
		{"ten tags are stored", "k", map[string]string{"x-amz-tagging": tags(10)}, 200, "", false},
		{"eleven tags are InvalidTag", "k", map[string]string{"x-amz-tagging": tags(11)}, 400, "InvalidTag", false},
		{"a tag key used twice is InvalidTag", "k", map[string]string{"x-amz-tagging": "a=1&a=2"}, 400, "InvalidTag", false},
		{"a tag key over 128 characters is InvalidTag", "k", map[string]string{"x-amz-tagging": strings.Repeat("a", 129) + "=1"}, 400, "InvalidTag", false},
		{"a tag value over 256 characters is InvalidTag", "k", map[string]string{"x-amz-tagging": "a=" + strings.Repeat("v", 257)}, 400, "InvalidTag", false},
		{"If-None-Match * writes a new key", "k", map[string]string{"If-None-Match": "*"}, 200, "", false},
		{"If-None-Match * refuses an existing key", "k", map[string]string{"If-None-Match": "*"}, 412, "PreconditionFailed", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := newTestAPI(t)
			if c.existing {
				api.do("PUT", "/bkt/"+c.key, "old", nil)
			}
			rec := api.do("PUT", "/bkt/"+c.key, "body", c.headers)
			if rec.Code != c.status || errorCode(rec) != c.code {
				t.Fatalf("got %d %q, want %d %q: %s", rec.Code, errorCode(rec), c.status, c.code, rec.Body)
			}
			// A refused write leaves what was there before.
			get := api.do("GET", "/bkt/"+c.key, "", nil)
			switch {
			case c.status == 200 && get.Body.String() != "body":
				t.Errorf("stored %q, want body", get.Body)
			case c.status != 200 && c.existing && get.Body.String() != "old":
				t.Errorf("stored %q after a refused write, want old", get.Body)
			case c.status != 200 && !c.existing && get.Code != 404:
				t.Errorf("stored %q after a refused write, want nothing", get.Body)
			}
		})
	}
}

func TestTagCount(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/tagged", "x", map[string]string{"x-amz-tagging": "team=ops&env=sandbox"})
	if got := api.do("HEAD", "/bkt/tagged", "", nil).Header().Get("x-amz-tagging-count"); got != "2" {
		t.Fatalf("x-amz-tagging-count = %q, want 2", got)
	}
	api.do("PUT", "/bkt/untagged", "x", nil)
	if got := api.do("HEAD", "/bkt/untagged", "", nil).Header().Get("x-amz-tagging-count"); got != "" {
		t.Fatalf("x-amz-tagging-count = %q for an untagged object", got)
	}
}

func TestGetObjectPreconditions(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/k", "body", nil)
	etag := `"` + func() string { sum := md5.Sum([]byte("body")); return hex.EncodeToString(sum[:]) }() + `"`
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	cases := []struct {
		name    string
		headers map[string]string
		status  int
	}{
		{"If-Match with the ETag", map[string]string{"If-Match": etag}, 200},
		{"If-Match with the ETag in a list", map[string]string{"If-Match": `"other", ` + etag}, 200},
		{"If-Match with another ETag", map[string]string{"If-Match": `"other"`}, 412},
		{"If-Match true wins over If-Unmodified-Since false", map[string]string{"If-Match": etag, "If-Unmodified-Since": past}, 200},
		{"If-Unmodified-Since before the write", map[string]string{"If-Unmodified-Since": past}, 412},
		{"If-Unmodified-Since after the write", map[string]string{"If-Unmodified-Since": future}, 200},
		{"If-None-Match with the ETag", map[string]string{"If-None-Match": etag}, 304},
		{"If-None-Match with another ETag", map[string]string{"If-None-Match": `"other"`}, 200},
		{"If-None-Match false wins over If-Modified-Since true", map[string]string{"If-None-Match": etag, "If-Modified-Since": past}, 304},
		{"If-Modified-Since after the write", map[string]string{"If-Modified-Since": future}, 304},
		{"If-Modified-Since before the write", map[string]string{"If-Modified-Since": past}, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := api.do("GET", "/bkt/k?response-content-type=text%2Fplain", "", c.headers)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, c.status, rec.Body)
			}
			// Response-header overrides belong to a successful response only.
			if got := rec.Header().Get("Content-Type"); (c.status == 200) != (got == "text/plain") {
				t.Errorf("Content-Type %q with status %d", got, rec.Code)
			}
		})
	}
}

func TestPresignedURLExpiry(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/k", "body", nil)
	signedAt := time.Now().Add(-2 * time.Hour).UTC().Format("20060102T150405Z")
	cases := []struct {
		name, method, expires string
		status                int
	}{
		{"a GET within its expiry", "GET", "86400", 200},
		{"a GET past its expiry", "GET", "3600", 403},
		{"a HEAD past its expiry", "HEAD", "3600", 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := api.do(c.method, "/bkt/k?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Date="+signedAt+"&X-Amz-Expires="+c.expires+"&X-Amz-Signature=abc", "", nil)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d", rec.Code, c.status)
			}
			if c.status == 403 && c.method == "GET" && errorCode(rec) != "AccessDenied" {
				t.Errorf("code %q, want AccessDenied", errorCode(rec))
			}
		})
	}
}

func TestSubresourcesAreNotImplemented(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/k", "body", nil)
	for _, c := range []struct{ method, target string }{
		{"PUT", "/bkt/k?tagging"},
		{"DELETE", "/bkt/k?tagging"},
		{"GET", "/bkt/k?acl"},
		{"DELETE", "/bkt?policy"},
		{"PUT", "/bkt?versioning"},
		{"GET", "/bkt?versions"},
	} {
		if rec := api.do(c.method, c.target, "<Tagging/>", nil); rec.Code != 501 || errorCode(rec) != "NotImplemented" {
			t.Errorf("%s %s = %d %q, want 501 NotImplemented", c.method, c.target, rec.Code, errorCode(rec))
		}
	}
	if got := api.do("GET", "/bkt/k", "", nil).Body.String(); got != "body" {
		t.Errorf("the object reads %q, want it untouched", got)
	}
}

func TestMultipartUpload(t *testing.T) {
	big := strings.Repeat("a", 5<<20)
	start := func(api *testAPI) string {
		var out struct {
			UploadID string `xml:"UploadId"`
		}
		_ = xml.Unmarshal(api.do("POST", "/bkt/big?uploads", "", nil).Body.Bytes(), &out)
		return out.UploadID
	}
	part := func(api *testAPI, id string, n int, body string) string {
		return api.do("PUT", fmt.Sprintf("/bkt/big?uploadId=%s&partNumber=%d", id, n), body, nil).Header().Get("ETag")
	}
	complete := func(parts ...string) string {
		var b strings.Builder
		b.WriteString("<CompleteMultipartUpload>")
		for i := 0; i+1 < len(parts); i += 2 {
			fmt.Fprintf(&b, "<Part><PartNumber>%s</PartNumber><ETag>%s</ETag></Part>", parts[i], parts[i+1])
		}
		b.WriteString("</CompleteMultipartUpload>")
		return b.String()
	}

	t.Run("completes with every part but the last at least 5 MiB", func(t *testing.T) {
		api := newTestAPI(t)
		id := start(api)
		e1, e2 := part(api, id, 1, big), part(api, id, 2, "tail")
		rec := api.do("POST", "/bkt/big?uploadId="+id, complete("1", e1, "2", e2), nil)
		var out struct {
			ETag string `xml:"ETag"`
		}
		_ = xml.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != 200 || !strings.HasSuffix(out.ETag, `-2"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if got := api.do("HEAD", "/bkt/big", "", nil).Header().Get("Content-Length"); got != fmt.Sprint(5<<20+4) {
			t.Fatalf("Content-Length %s", got)
		}
	})

	cases := []struct {
		name   string
		body   func(e1, e2 string) string
		header map[string]string
		status int
		code   string
	}{
		{"a part other than the last under 5 MiB is EntityTooSmall", func(e1, e2 string) string { return complete("2", e2, "3", e2) }, nil, 400, "EntityTooSmall"},
		{"an ETag that is not the part's is InvalidPart", func(e1, e2 string) string { return complete("1", e1, "2", `"0123"`) }, nil, 400, "InvalidPart"},
		{"a part never uploaded is InvalidPart", func(e1, e2 string) string { return complete("1", e1, "4", e2) }, nil, 400, "InvalidPart"},
		{"parts out of order are InvalidPartOrder", func(e1, e2 string) string { return complete("2", e2, "1", e1) }, nil, 400, "InvalidPartOrder"},
		{"a part listed twice is InvalidPartOrder", func(e1, e2 string) string { return complete("1", e1, "1", e1) }, nil, 400, "InvalidPartOrder"},
		{"no parts is MalformedXML", func(e1, e2 string) string { return complete() }, nil, 400, "MalformedXML"},
		{"a size other than x-amz-mp-object-size is InvalidRequest", func(e1, e2 string) string { return complete("1", e1, "2", e2) }, map[string]string{"x-amz-mp-object-size": "7"}, 400, "InvalidRequest"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := newTestAPI(t)
			id := start(api)
			e1, e2 := part(api, id, 1, big), part(api, id, 2, "tail")
			part(api, id, 3, "tail")
			rec := api.do("POST", "/bkt/big?uploadId="+id, c.body(e1, e2), c.header)
			if rec.Code != c.status || errorCode(rec) != c.code {
				t.Fatalf("got %d %q, want %d %q", rec.Code, errorCode(rec), c.status, c.code)
			}
		})
	}

	t.Run("an unknown upload is NoSuchUpload", func(t *testing.T) {
		api := newTestAPI(t)
		rec := api.do("POST", "/bkt/big?uploadId=nope", complete("1", `"x"`), nil)
		if rec.Code != 404 || errorCode(rec) != "NoSuchUpload" {
			t.Fatalf("got %d %q", rec.Code, errorCode(rec))
		}
	})

	t.Run("a part whose Content-MD5 does not match is BadDigest", func(t *testing.T) {
		api := newTestAPI(t)
		id := start(api)
		rec := api.do("PUT", "/bkt/big?uploadId="+id+"&partNumber=1", "tail", map[string]string{"Content-MD5": md5Base64("other")})
		if rec.Code != 400 || errorCode(rec) != "BadDigest" {
			t.Fatalf("got %d %q", rec.Code, errorCode(rec))
		}
	})
}

func TestListObjects(t *testing.T) {
	api := newTestAPI(t)
	for _, key := range []string{"a/1", "a/2", "b/1", "c", "x%20y"} {
		api.do("PUT", "/bkt/"+key, "x", nil)
	}
	type listing struct {
		Contents []struct {
			Key   string `xml:"Key"`
			Owner *struct {
				ID string `xml:"ID"`
			} `xml:"Owner"`
		} `xml:"Contents"`
		CommonPrefixes []struct {
			Prefix string `xml:"Prefix"`
		} `xml:"CommonPrefixes"`
		IsTruncated           bool   `xml:"IsTruncated"`
		NextContinuationToken string `xml:"NextContinuationToken"`
		StartAfter            string `xml:"StartAfter"`
		KeyCount              int    `xml:"KeyCount"`
	}
	list := func(query string) listing {
		var out listing
		_ = xml.Unmarshal(api.do("GET", "/bkt?"+query, "", nil).Body.Bytes(), &out)
		return out
	}
	names := func(l listing) []string {
		var out []string
		for _, p := range l.CommonPrefixes {
			out = append(out, p.Prefix+" (prefix)")
		}
		for _, c := range l.Contents {
			out = append(out, c.Key)
		}
		return out
	}

	t.Run("a common prefix not after start-after is left out", func(t *testing.T) {
		if got := names(list("list-type=2&delimiter=/&start-after=a/1")); !reflect.DeepEqual(got, []string{"b/ (prefix)", "c", "x y"}) {
			t.Fatalf("listed %q", got)
		}
	})

	t.Run("pages of one walk the common prefixes and keys once each", func(t *testing.T) {
		var got []string
		query := "list-type=2&delimiter=/&max-keys=1"
		for i := 0; i < 10; i++ {
			page := list(query)
			got = append(got, names(page)...)
			if !page.IsTruncated {
				break
			}
			query = "list-type=2&delimiter=/&max-keys=1&continuation-token=" + url.QueryEscape(page.NextContinuationToken)
		}
		if !reflect.DeepEqual(got, []string{"a/ (prefix)", "b/ (prefix)", "c", "x y"}) {
			t.Fatalf("listed %q", got)
		}
	})

	t.Run("max-keys=0 lists nothing and is not truncated, so a pager stops", func(t *testing.T) {
		for _, query := range []string{"list-type=2&max-keys=0", "max-keys=0"} {
			l := list(query)
			if len(names(l)) != 0 || l.IsTruncated || l.NextContinuationToken != "" {
				t.Errorf("%q: listed %q, IsTruncated %v, token %q", query, names(l), l.IsTruncated, l.NextContinuationToken)
			}
		}
	})

	t.Run("encoding-type=url encodes StartAfter too", func(t *testing.T) {
		if got := list("list-type=2&encoding-type=url&start-after=x%20a").StartAfter; got != "x+a" {
			t.Fatalf("StartAfter = %q, want x+a", got)
		}
	})

	t.Run("ListObjects gives each object its owner; ListObjectsV2 only with fetch-owner", func(t *testing.T) {
		for query, want := range map[string]bool{"": true, "list-type=2": false, "list-type=2&fetch-owner=true": true} {
			l := list(query)
			if has := len(l.Contents) > 0 && l.Contents[0].Owner != nil && l.Contents[0].Owner.ID == "000000000000"; has != want {
				t.Errorf("%q: owner present = %v, want %v", query, has, want)
			}
		}
	})
}

func TestDeleteObjects(t *testing.T) {
	objects := func(n int) string {
		var b strings.Builder
		b.WriteString("<Delete>")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "<Object><Key>k%d</Key></Object>", i)
		}
		b.WriteString("</Delete>")
		return b.String()
	}
	for _, c := range []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"1,000 keys are deleted", objects(1000), 200, ""},
		{"more than 1,000 keys are MalformedXML", objects(1001), 400, "MalformedXML"},
		{"no keys are MalformedXML", objects(0), 400, "MalformedXML"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := newTestAPI(t).do("POST", "/bkt?delete", c.body, nil)
			if rec.Code != c.status || errorCode(rec) != c.code {
				t.Fatalf("got %d %q, want %d %q", rec.Code, errorCode(rec), c.status, c.code)
			}
		})
	}
}

func TestEventBridgeNotifications(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/a+b.json", "body", nil)
	api.do("POST", "/bkt?delete", "<Delete><Object><Key>a+b.json</Key></Object></Delete>", nil)
	if len(api.events) != 2 {
		t.Fatalf("%d events, want 2", len(api.events))
	}
	created, deleted := api.events[0]["detail"].(map[string]any), api.events[1]["detail"].(map[string]any)
	if created["event-version"] != "1.2" || created["reason"] != "PutObject" || created["deletion-type"] != nil {
		t.Errorf("Object Created detail %v", created)
	}
	object := created["object"].(map[string]any)
	if object["key"] != "a%2Bb.json" || object["size"] != int64(4) || object["etag"] != "841a2d689ad86bd1611447453c22c6fc" {
		t.Errorf("Object Created object %v", object)
	}
	// S3 reports DeleteObject for any API delete, and an unversioned
	// delete as permanent, without size or etag.
	if deleted["reason"] != "DeleteObject" || deleted["deletion-type"] != "Permanently Deleted" || deleted["event-version"] != "1.2" {
		t.Errorf("Object Deleted detail %v", deleted)
	}
	if object := deleted["object"].(map[string]any); object["size"] != nil || object["etag"] != nil {
		t.Errorf("Object Deleted object %v", object)
	}
}

func TestBucketNames(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
	}{
		{"goodwin-file-transfer-prod-776188173690", true},
		{"my.bucket.example", true},
		{"abc", true},
		{"ab", false},
		{strings.Repeat("a", 64), false},
		{"Upper", false},
		{"under_score", false},
		{"-leading", false},
		{"trailing-", false},
		{"two..dots", false},
		{"192.168.5.4", false},
		{"xn--punycode", false},
		{"bucket-s3alias", false},
		{"..", false},
		{"../apps", false},
		{"a/b", false},
		{`a\b`, false},
		{".uploads", false},
	}
	for _, c := range cases {
		if got := ValidBucketName(c.name); got != c.valid {
			t.Errorf("ValidBucketName(%q) = %v, want %v", c.name, got, c.valid)
		}
	}
}

// A bucket name is URL-decoded from the path, so %2F and %2E%2E once joined
// "../" into the data directory: DELETE /..%2Fapps removed a sibling tree.
func TestBucketNamesCannotLeaveTheDataDirectory(t *testing.T) {
	data := t.TempDir()
	store, err := NewStore(filepath.Join(data, "s3"))
	if err != nil {
		t.Fatal(err)
	}
	_ = store.CreateBucket("bkt")
	sentinel := filepath.Join(data, "apps", "keep.txt")
	_ = os.MkdirAll(filepath.Dir(sentinel), 0o755)
	_ = os.WriteFile(sentinel, []byte("keep"), 0o644)
	api := &API{Store: store, Region: "us-east-2", Account: "000000000000"}

	cases := []struct {
		method, target string
		headers        map[string]string
		code           string
	}{
		{"DELETE", "/..%2Fapps", nil, "InvalidBucketName"},
		{"DELETE", "/..", nil, "InvalidBucketName"},
		{"DELETE", "/%2E%2E", nil, "InvalidBucketName"},
		{"PUT", "/%2E%2E%2Fpwned/k", nil, "InvalidBucketName"},
		{"PUT", "/..%2Fapps", nil, "InvalidBucketName"},
		{"POST", "/..%2Fmade/k?uploads", nil, "InvalidBucketName"},
		{"GET", "/..%2Fapps/keep.txt.__obj__", nil, "InvalidBucketName"},
		{"PUT", "/bkt/copy", map[string]string{"x-amz-copy-source": "..%2Fapps/keep.txt"}, "InvalidBucketName"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.target, strings.NewReader("pwned"))
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		if rec.Code != 400 || errorCode(rec) != c.code {
			t.Errorf("%s %s = %d %q, want 400 %s", c.method, c.target, rec.Code, errorCode(rec), c.code)
		}
	}
	if raw, err := os.ReadFile(sentinel); err != nil || string(raw) != "keep" {
		t.Fatalf("a file outside the data directory was touched: %q %v", raw, err)
	}
	entries, _ := os.ReadDir(data)
	for _, e := range entries {
		if e.Name() != "s3" && e.Name() != "apps" {
			t.Errorf("%s was created outside the S3 root", e.Name())
		}
	}

	// The store refuses such names itself, whoever calls it.
	if err := store.CreateBucket("../made"); err == nil {
		t.Error("CreateBucket(../made) succeeded")
	}
	if err := store.DeleteBucket(".."); err == nil {
		t.Error("DeleteBucket(..) succeeded")
	}
	if _, err := store.Put("../apps", Meta{Key: "k"}, strings.NewReader("x")); err == nil {
		t.Error("Put into ../apps succeeded")
	}
	if err := store.CreateUpload("id", "../apps", Meta{Key: "k"}); err == nil {
		t.Error("CreateUpload into ../apps succeeded")
	}

	// Keys are escaped segment by segment, so none leaves its bucket either.
	for _, key := range []string{"../../../apps/keep.txt", "/etc/passwd", `..\..\x`, "a/../../../b", "..", "."} {
		if _, err := store.Put("bkt", Meta{Key: key}, strings.NewReader("x")); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	bucketDir := filepath.Join(data, "s3", "bkt")
	_ = filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path != sentinel && !strings.HasPrefix(path, bucketDir+string(filepath.Separator)) {
			t.Errorf("an object was written to %s", path)
		}
		return nil
	})
}

// Two If-None-Match: * creators used to both pass the existence check
// before either wrote, so both got 200 and one overwrote the other.
func TestIfNoneMatchCreatesOnce(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	_ = store.CreateBucket("bkt")
	api := &API{Store: store, Region: "us-east-2", Account: "000000000000"}
	const writers = 8
	ready, start := make(chan struct{}, writers), make(chan struct{})
	codes := make(chan int, writers)
	for i := 0; i < writers; i++ {
		go func(i int) {
			body := &gatedReader{r: strings.NewReader(fmt.Sprint("writer ", i)), ready: ready, start: start}
			req := httptest.NewRequest("PUT", "/bkt/once", body)
			req.Header.Set("If-None-Match", "*")
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, req)
			codes <- rec.Code
		}(i)
	}
	// Every writer is reading its body before any of them may write.
	for i := 0; i < writers; i++ {
		<-ready
	}
	close(start)
	created := 0
	for i := 0; i < writers; i++ {
		switch code := <-codes; code {
		case 200:
			created++
		case 412:
		default:
			t.Errorf("status %d", code)
		}
	}
	if created != 1 {
		t.Fatalf("%d writers created the key, want 1", created)
	}
}

// gatedReader signals ready on its first Read, then waits for start.
type gatedReader struct {
	r            io.Reader
	ready, start chan struct{}
	once         bool
}

func (g *gatedReader) Read(p []byte) (int, error) {
	if !g.once {
		g.once = true
		g.ready <- struct{}{}
		<-g.start
	}
	return g.r.Read(p)
}

// Open read the metadata, then opened the file without the lock, so a Put
// in between paired one object's size with another's bytes.
func TestOpenMetadataMatchesTheOpenedFile(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	_ = store.CreateBucket("bkt")
	bodies := []string{"short", strings.Repeat("long ", 2000)}
	_, _ = store.Put("bkt", Meta{Key: "k"}, strings.NewReader(bodies[0]))
	// The window is microseconds wide, so several writers keep it busy.
	var writers sync.WaitGroup
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < 1000; i++ {
				_, _ = store.Put("bkt", Meta{Key: "k"}, strings.NewReader(bodies[i%2]))
			}
		}()
	}
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()
	for {
		select {
		case <-done:
			return
		default:
		}
		meta, f, err := store.Open("bkt", "k")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(f)
		f.Close()
		if int64(len(body)) != meta.Size {
			t.Fatalf("metadata says %d bytes, the file has %d", meta.Size, len(body))
		}
	}
}

// A legacy (unescaped) name beside its escaped twin is two objects; the
// migration must not rename one over the other.
func TestCaseMigrationKeepsAnExistingTarget(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "bkt")
	_ = os.MkdirAll(dir, 0o755)
	legacy, escaped := filepath.Join(dir, "Photo.JPG"+objectSuffix), filepath.Join(dir, encodeSegment("Photo.JPG")+objectSuffix)
	_ = os.WriteFile(legacy, []byte("legacy"), 0o644)
	_ = os.WriteFile(escaped, []byte("current"), 0o644)
	if _, err := NewStore(root); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{legacy: "legacy", escaped: "current"} {
		if raw, err := os.ReadFile(path); err != nil || string(raw) != want {
			t.Errorf("%s = %q %v, want %q", filepath.Base(path), raw, err, want)
		}
	}
}

func TestObjectsCannotRunScriptOnTheSharedOrigin(t *testing.T) {
	api := newTestAPI(t)
	api.do("PUT", "/bkt/page.html", "<script>fetch('/_localaws/api/reset')</script>", map[string]string{"Content-Type": "text/html"})
	rec := api.do("GET", "/bkt/page.html?response-content-type=text/html", "", nil)
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("headers %v", rec.Header())
	}
}

func TestMissingKeysFallBackToThePublicBucket(t *testing.T) {
	var mu sync.Mutex
	var fetched []string
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched = append(fetched, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if r.URL.Path == "/gone.png" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("ETag", `"abc"`)
		_, _ = io.WriteString(w, "PNG")
	}))
	t.Cleanup(public.Close)
	a := newTestAPI(t)
	var noted []string
	a.Fallback = map[string]string{"bkt": public.URL + "/", "sandbox-images": public.URL}
	a.OnFallback = func(_ *http.Request, bucket, key, url string, fetchedIt bool) {
		noted = append(noted, fmt.Sprint(bucket, " ", key, " ", fetchedIt))
	}
	if rec := a.do(http.MethodPut, "/bkt/here.png", "LOCAL", nil); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	serverSide := func(method, target string) *httptest.ResponseRecorder {
		req := MarkServerSide(httptest.NewRequest(method, target, nil))
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		return rec
	}

	// A browser is sent to the public URL; nothing is fetched.
	rec := a.do(http.MethodGet, "/bkt/logos/a%20b.png", "", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != public.URL+"/logos/a%20b.png" {
		t.Errorf("browser GET: %d Location %q", rec.Code, rec.Header().Get("Location"))
	}
	// A bucket localaws never created falls back too.
	if rec := a.do(http.MethodHead, "/sandbox-images/x.png", "", nil); rec.Code != http.StatusFound {
		t.Errorf("HEAD in an uncreated bucket: %d", rec.Code)
	}
	// Server code gets the object itself: it would not follow a redirect.
	rec = serverSide(http.MethodGet, "/bkt/logos/a.png")
	if rec.Code != http.StatusOK || rec.Body.String() != "PNG" || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("ETag") != `"abc"` {
		t.Errorf("server-side GET: %d %q %v", rec.Code, rec.Body, rec.Header())
	}
	signed := a.do(http.MethodGet, "/bkt/signed.png", "", map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=localaws/x"})
	if signed.Code != http.StatusOK {
		t.Errorf("an SDK's signed GET: %d", signed.Code)
	}
	// What the public bucket lacks too is a missing key.
	if rec := serverSide(http.MethodGet, "/bkt/gone.png"); rec.Code != http.StatusNotFound || errorCode(rec) != "NoSuchKey" {
		t.Errorf("missing everywhere: %d %s", rec.Code, errorCode(rec))
	}
	// A local object, and every write, stay local.
	if rec := a.do(http.MethodGet, "/bkt/here.png", "", nil); rec.Code != http.StatusOK || rec.Body.String() != "LOCAL" {
		t.Errorf("local object: %d %q", rec.Code, rec.Body)
	}
	if rec := a.do(http.MethodDelete, "/bkt/elsewhere.png", "", nil); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE: %d", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"GET /logos/a.png ", "GET /signed.png ", "GET /gone.png "}
	if !reflect.DeepEqual(fetched, want) {
		t.Errorf("fetched %q, want %q (no credentials passed on)", fetched, want)
	}
	if len(noted) != 4 {
		t.Errorf("noted %q", noted)
	}
}

func TestLocalWebAppsReadObjectsWithCORS(t *testing.T) {
	a := newTestAPI(t)
	a.do(http.MethodPut, "/bkt/k.png", "IMG", map[string]string{"Content-Type": "image/png"})
	pre := a.do(http.MethodOptions, "/bkt/k.png", "", map[string]string{
		"Origin": "http://localhost:3000", "Access-Control-Request-Method": "PUT", "Access-Control-Request-Headers": "content-type",
	})
	if pre.Code != http.StatusOK || pre.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" ||
		!strings.Contains(pre.Header().Get("Access-Control-Allow-Methods"), "PUT") || pre.Header().Get("Access-Control-Allow-Headers") != "content-type" {
		t.Errorf("preflight: %d %v", pre.Code, pre.Header())
	}
	get := a.do(http.MethodGet, "/bkt/k.png", "", map[string]string{"Origin": "http://localhost:3000"})
	if get.Code != http.StatusOK || get.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" || !strings.Contains(get.Header().Get("Access-Control-Expose-Headers"), "ETag") {
		t.Errorf("GET: %d %v", get.Code, get.Header())
	}
	if plain := a.do(http.MethodGet, "/bkt/k.png", "", nil); plain.Header().Get("Access-Control-Allow-Origin") != "" || plain.Header().Get("Content-Type") != "image/png" {
		t.Errorf("an <img> GET: %v", plain.Header())
	}
}
