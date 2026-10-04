package slack

import (
	"testing"
	"time"

	"github.com/semper-aviation/localaws/internal/outbox"
)

func TestUploadsExpire(t *testing.T) {
	a := New(outbox.New(10), nil, false)
	stale, fresh := a.newUpload("stale.txt"), a.newUpload("fresh.txt")
	a.mu.Lock()
	a.uploads[stale].created = time.Now().Add(-uploadLifetime - time.Minute)
	a.mu.Unlock()

	if a.storeUpload(stale, []byte("late")) {
		t.Fatal("bytes were taken for an expired upload")
	}
	if !a.storeUpload(fresh, []byte("on time")) {
		t.Fatal("a fresh upload was dropped")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, kept := a.uploads[stale]; kept || len(a.uploads) != 1 {
		t.Fatalf("uploads %v", a.uploads)
	}
}
