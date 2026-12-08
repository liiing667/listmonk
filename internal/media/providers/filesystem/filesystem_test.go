package filesystem

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/knadh/listmonk/internal/media"
)

func TestExclusivePutKeepsConcurrentSameNameContents(t *testing.T) {
	dir := t.TempDir()
	store, err := New(Opts{UploadPath: dir, UploadURI: "/uploads", RootURL: "http://example.test"})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	contents := [][]byte{[]byte("first-original-bytes"), []byte("second-original-bytes")}
	for _, content := range contents {
		wg.Add(1)
		go func(content []byte) {
			defer wg.Done()
			_, err := store.Put("same$name.png", "image/png", bytes.NewReader(content))
			errs <- err
		}(content)
	}
	wg.Wait()
	close(errs)

	var successes, conflicts int
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, media.ErrObjectExists):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent Put error: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("Put outcomes: successes=%d conflicts=%d, want 1 and 1", successes, conflicts)
	}

	got, err := os.ReadFile(filepath.Join(dir, "same$name.png"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, contents[0]) && !bytes.Equal(got, contents[1]) {
		t.Fatalf("stored bytes do not match either successful upload: %q", got)
	}

	if err := store.Delete("missing$file.png"); err != nil {
		t.Fatalf("deleting a missing object should be idempotent: %v", err)
	}
}
