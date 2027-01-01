package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xaleel/maniflex"
)

// hookReader calls hook once its content has been read, then ends with err.
type hookReader struct {
	r    io.Reader
	hook func()
	err  error
}

func (h *hookReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if err == io.EOF {
		h.hook()
		return n, h.err
	}
	return n, err
}

func readKey(t *testing.T, s *LocalStorage, key string) (string, string) {
	t.Helper()
	rc, meta, err := s.Retrieve(context.Background(), key)
	if err != nil {
		t.Fatalf("Retrieve: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), meta.ContentType
}

func filesUnder(t *testing.T, s *LocalStorage) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(s.basePath, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(s.basePath, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// Audit FILE-11: Store truncated the file and wrote into it, so a reader saw part of
// it, and a write that failed deleted the version it was replacing.
func TestStoreReplacesAFileAllAtOnce(t *testing.T) {
	s := tempStorage(t)
	ctx := context.Background()
	if err := s.Store(ctx, "d/k", strings.NewReader("old"), maniflex.FileMeta{ContentType: "text/old"}); err != nil {
		t.Fatal(err)
	}
	expect := func(when, body, contentType string) {
		t.Helper()
		if b, ct := readKey(t, s, "d/k"); b != body || ct != contentType {
			t.Errorf("%s: %q (%s), want %q (%s)", when, b, ct, body, contentType)
		}
		if files := filesUnder(t, s); when != "while writing" && len(files) != 2 {
			t.Errorf("%s: files %v, want the file and its metadata", when, files)
		}
	}
	during := func() {
		expect("while writing", "old", "text/old")
		// What is being written is no file of its own to a client.
		for _, f := range filesUnder(t, s) {
			if ok, _ := s.Exists(ctx, f); ok && f != "d/k" {
				t.Errorf("unfinished file %q is reachable as a key", f)
			}
		}
	}
	boom := errors.New("client went away")
	err := s.Store(ctx, "d/k", &hookReader{strings.NewReader("new"), during, boom}, maniflex.FileMeta{ContentType: "text/new"})
	if !errors.Is(err, boom) {
		t.Errorf("error %v, want %v", err, boom)
	}
	expect("after a failed write", "old", "text/old")

	err = s.Store(ctx, "d/k", &hookReader{strings.NewReader("new"), during, io.EOF}, maniflex.FileMeta{ContentType: "text/new"})
	if err != nil {
		t.Fatal(err)
	}
	expect("after the write", "new", "text/new")

	// A key that names a directory cannot be written, and leaves nothing behind.
	if err := s.Store(ctx, "d", strings.NewReader("x"), maniflex.FileMeta{}); err == nil {
		t.Error("stored over a directory")
	}
	expect("after writing over a directory", "new", "text/new")
}

// A file is never served with another version's metadata.
func TestStoreKeepsFileAndMetadataTogether(t *testing.T) {
	s := tempStorage(t)
	ctx := context.Background()
	store := func(v string) {
		if err := s.Store(ctx, "k", bytes.NewReader([]byte(v)), maniflex.FileMeta{ContentType: v}); err != nil {
			t.Error(err)
		}
	}
	store("a")
	var wg sync.WaitGroup
	for _, v := range []string{"a", "b", "c"} {
		wg.Go(func() {
			for range 300 {
				store(v)
			}
		})
	}
	for range 2000 {
		if b, ct := readKey(t, s, "k"); b != ct {
			t.Errorf("content %q served as %q", b, ct)
			break
		}
	}
	wg.Wait()
	if b, ct := readKey(t, s, "k"); b != ct {
		t.Errorf("content %q left with metadata %q", b, ct)
	}
}
