package source_test

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/magraef/kiln/internal/source"
)

func TestArtifactStore_PutGetAndLRUEviction(t *testing.T) {
	t.Parallel()

	store, err := source.NewArtifactStore(t.TempDir(), 20)
	if err != nil {
		t.Fatalf("NewArtifactStore: %v", err)
	}

	if err := store.Put("sha256:aaa", bytes.Repeat([]byte("a"), 10)); err != nil {
		t.Fatalf("Put aaa: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := store.Put("sha256:bbb", bytes.Repeat([]byte("b"), 10)); err != nil {
		t.Fatalf("Put bbb: %v", err)
	}
	// Touch aaa so bbb becomes LRU victim
	time.Sleep(2 * time.Millisecond)
	if _, err := store.Get("sha256:aaa"); err != nil {
		t.Fatalf("Get aaa: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := store.Put("sha256:ccc", bytes.Repeat([]byte("c"), 10)); err != nil {
		t.Fatalf("Put ccc: %v", err)
	}

	if !store.Has("sha256:aaa") || !store.Has("sha256:ccc") {
		t.Fatalf("expected aaa and ccc to remain cached")
	}
	if store.Has("sha256:bbb") {
		t.Fatalf("expected bbb to be evicted by LRU")
	}
	if _, err := store.Get("sha256:bbb"); !errors.Is(err, source.ErrArtifactNotFound) {
		t.Fatalf("expected ErrArtifactNotFound for evicted entry, got %v", err)
	}
}
