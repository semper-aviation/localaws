package s3

import (
	"bufio"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestStoreKeys(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.CreateBucket("b")
	// Keys a plain file tree would collide on or escape with, including two
	// that differ only in case (one file on a default macOS disk).
	keys := []string{"a", "a/b", "a/", "a//b", "./x", "../y", "100%", "plus+sign", "spaces in name", "x.__obj__", "ünïcode/文件", "Tail/IMG.JPG", "tail/img.jpg"}
	for _, key := range keys {
		if _, err := store.Put("b", Meta{Key: key}, strings.NewReader(key)); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}
	got, err := store.Keys("b")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"../y", "./x", "100%", "Tail/IMG.JPG", "a", "a/", "a//b", "a/b", "plus+sign", "spaces in name", "tail/img.jpg", "x.__obj__", "ünïcode/文件"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Keys = %q\nwant   %q", got, want)
	}
	for _, key := range keys {
		_, f, err := store.Open("b", key)
		if err != nil {
			t.Fatalf("Open(%q): %v", key, err)
		}
		body, _ := io.ReadAll(f)
		f.Close()
		if string(body) != key {
			t.Fatalf("Open(%q) read %q", key, body)
		}
	}
	_ = filepath.WalkDir(filepath.Join(root, "b"), func(path string, d fs.DirEntry, err error) error {
		if strings.ToLower(d.Name()) != d.Name() && !strings.Contains(d.Name(), "%") {
			t.Errorf("%s has an unescaped uppercase letter", path)
		}
		return nil
	})
}

func TestStoreOpensObjectsSavedBeforeCaseEscaping(t *testing.T) {
	root := t.TempDir()
	store, _ := NewStore(root)
	_ = store.CreateBucket("b")
	if _, err := store.Put("b", Meta{Key: "N1AB/Photo.JPG"}, strings.NewReader("jpeg")); err != nil {
		t.Fatal(err)
	}
	// Put it back the way older versions named it: N1AB/Photo.JPG.__obj__.
	encodedDir, legacyDir := filepath.Join(root, "b", encodeSegment("N1AB")), filepath.Join(root, "b", "N1AB")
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
	_, f, err := reopened.Open("b", "N1AB/Photo.JPG")
	if err != nil {
		t.Fatalf("the old object is gone: %v", err)
	}
	body, _ := io.ReadAll(f)
	f.Close()
	if keys, _ := reopened.Keys("b"); string(body) != "jpeg" || !reflect.DeepEqual(keys, []string{"N1AB/Photo.JPG"}) {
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
}
