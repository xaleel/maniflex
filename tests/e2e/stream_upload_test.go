package e2e

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	maniflex "github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

// 3B.2a — streaming uploads. A model field tagged mfx:"file,upload:stream" (and
// the standalone POST /files, always) pipes its bytes straight to storage as
// they arrive off the socket, instead of buffering the whole request to disk
// first.
//
// Teeth-check baked into every case via sizeSpyStorage: the streaming path hands
// FileStorage.Store a zero meta.Size (the length is not known until the stream is
// read), while the buffered path hands it the real size. So a captured Store size
// of 0 proves the streaming path ran, and a non-zero size proves the buffered one
// did — if streaming silently fell back to buffering, the 0 assertions fail.

// sizeSpyStorage records the meta.Size passed to each Store call, then delegates
// to a real in-memory backend.
type sizeSpyStorage struct {
	*testutil.MemoryStorage
	mu    sync.Mutex
	sizes []int64
}

func newSizeSpy() *sizeSpyStorage {
	return &sizeSpyStorage{MemoryStorage: testutil.NewMemoryStorage()}
}

func (s *sizeSpyStorage) Store(ctx context.Context, key string, r io.Reader, meta maniflex.FileMeta) error {
	s.mu.Lock()
	s.sizes = append(s.sizes, meta.Size)
	s.mu.Unlock()
	return s.MemoryStorage.Store(ctx, key, r, meta)
}

func (s *sizeSpyStorage) storeSizes() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.sizes...)
}

type streamVideoDoc struct {
	maniflex.BaseModel
	Title string `json:"title" db:"title" mfx:"required"`
	Video string `json:"video" db:"video" mfx:"file,upload:stream"`
}

type streamClipDoc struct {
	maniflex.BaseModel
	Clip string `json:"clip" db:"clip" mfx:"file,upload:stream,accept:application/pdf,max_size:1KB"`
}

// streamMixedDoc carries one streamed file field and one buffered one, so the
// streaming parser has to store the first and spill the second to a temp file in
// a single request.
type streamMixedDoc struct {
	maniflex.BaseModel
	Title string `json:"title" db:"title" mfx:"required"`
	Video string `json:"video" db:"video" mfx:"file,upload:stream"`
	Thumb string `json:"thumb" db:"thumb" mfx:"file"`
}

func waitForNoKeys(t *testing.T, store *sizeSpyStorage) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(store.Keys()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("expected the partial object to be cleaned up, storage still holds: %v", store.Keys())
}

func TestStreamUpload_Model(t *testing.T) {
	t.Parallel()

	t.Run("stores_streaming_and_serves_back", func(t *testing.T) {
		t.Parallel()
		store := newSizeSpy()
		srv := testutil.NewServer(t, testutil.Options{
			Models:      []any{streamVideoDoc{}},
			FileStorage: store,
		})

		body := []byte("streamed video bytes, not buffered to disk first")
		resp := srv.POSTMultipart("/stream_video_docs", map[string]string{"title": "Clip"},
			map[string]testutil.FileUpload{
				"video": {Filename: "clip.mp4", ContentType: "video/mp4", Body: body},
			})
		resp.AssertStatus(http.StatusCreated)

		key := testutil.Field(t, resp.Data(), "video")
		testutil.AssertNotEmpty(t, "video key", key)
		if !store.HasKey(key) {
			t.Fatalf("streamed object not in storage at %q", key)
		}

		// Teeth-check: the streaming path passed Store a zero size.
		if sizes := store.storeSizes(); len(sizes) != 1 || sizes[0] != 0 {
			t.Errorf("Store sizes = %v, want exactly [0] (streaming path passes size 0)", sizes)
		}

		// The stored bytes must be intact — the sniff-and-replay must not drop the head.
		served := srv.GETRaw("/files/" + key)
		served.AssertStatus(http.StatusOK)
		if string(served.Body) != string(body) {
			t.Errorf("served body = %q, want %q", served.Body, body)
		}
	})

	t.Run("accept_rejects_wrong_type_before_storing", func(t *testing.T) {
		t.Parallel()
		store := newSizeSpy()
		srv := testutil.NewServer(t, testutil.Options{
			Models:      []any{streamClipDoc{}},
			FileStorage: store,
		})

		// Clip accepts application/pdf; send text/plain.
		resp := srv.POSTMultipart("/stream_clip_docs", nil,
			map[string]testutil.FileUpload{
				"clip": {Filename: "note.txt", ContentType: "text/plain", Body: []byte("hello")},
			})
		resp.AssertStatus(http.StatusUnsupportedMediaType)

		// Accept is checked from the head before a byte is stored, so nothing was written.
		if got := store.Keys(); len(got) != 0 {
			t.Errorf("a rejected type still stored something: %v", got)
		}
		if sizes := store.storeSizes(); len(sizes) != 0 {
			t.Errorf("Store was called for a rejected type: sizes=%v", sizes)
		}
	})

	t.Run("max_size_rejects_midstream_and_cleans_up", func(t *testing.T) {
		t.Parallel()
		store := newSizeSpy()
		srv := testutil.NewServer(t, testutil.Options{
			Models:      []any{streamClipDoc{}},
			FileStorage: store,
		})

		// Clip is max_size:1KB. Declare application/pdf so accept passes, then send
		// 2KB so the measured reader trips mid-stream.
		big := make([]byte, 2048)
		copy(big, "%PDF-1.4\n")
		resp := srv.POSTMultipart("/stream_clip_docs", nil,
			map[string]testutil.FileUpload{
				"clip": {Filename: "big.pdf", ContentType: "application/pdf", Body: big},
			})
		resp.AssertStatus(http.StatusRequestEntityTooLarge)

		// Store was entered (proving mid-stream enforcement, not an up-front check),
		// so a partial object existed; the request's non-2xx cleanup must remove it.
		if sizes := store.storeSizes(); len(sizes) != 1 || sizes[0] != 0 {
			t.Errorf("Store sizes = %v, want [0] (max_size is a mid-stream trip)", sizes)
		}
		waitForNoKeys(t, store)
	})

	t.Run("mixed_streamed_and_buffered_in_one_request", func(t *testing.T) {
		t.Parallel()
		store := newSizeSpy()
		srv := testutil.NewServer(t, testutil.Options{
			Models:      []any{streamMixedDoc{}},
			FileStorage: store,
		})

		videoBody := []byte("the streamed video part")
		thumbBody := fakePNG
		resp := srv.POSTMultipart("/stream_mixed_docs", map[string]string{"title": "Mix"},
			map[string]testutil.FileUpload{
				"video": {Filename: "v.mp4", ContentType: "video/mp4", Body: videoBody},
				"thumb": {Filename: "t.png", ContentType: "image/png", Body: thumbBody},
			})
		resp.AssertStatus(http.StatusCreated)

		videoKey := testutil.Field(t, resp.Data(), "video")
		thumbKey := testutil.Field(t, resp.Data(), "thumb")
		testutil.AssertEqual(t, "title", testutil.Field(t, resp.Data(), "title"), "Mix")
		if !store.HasKey(videoKey) || !store.HasKey(thumbKey) {
			t.Fatalf("both objects should be stored: video=%v thumb=%v",
				store.HasKey(videoKey), store.HasKey(thumbKey))
		}

		// Teeth-check: one Store got size 0 (the streamed video), the other a real
		// size (the buffered thumb). If both streamed or both buffered, this fails.
		var zero, nonzero int
		for _, s := range store.storeSizes() {
			if s == 0 {
				zero++
			} else {
				nonzero++
			}
		}
		if zero != 1 || nonzero != 1 {
			t.Errorf("Store sizes = %v, want one 0 (streamed) and one non-zero (buffered)", store.storeSizes())
		}

		// Both must serve back intact.
		if got := srv.GETRaw("/files/" + videoKey); string(got.Body) != string(videoBody) {
			t.Errorf("streamed video served %q, want %q", got.Body, videoBody)
		}
		if got := srv.GETRaw("/files/" + thumbKey); string(got.Body) != string(thumbBody) {
			t.Errorf("buffered thumb served %q, want %q", got.Body, thumbBody)
		}
	})

	t.Run("update_replaces_and_autodeletes_old", func(t *testing.T) {
		t.Parallel()
		store := newSizeSpy()
		srv := testutil.NewServer(t, testutil.Options{
			Models:      []any{streamVideoDoc{}},
			FileStorage: store,
		})

		create := srv.POSTMultipart("/stream_video_docs", map[string]string{"title": "V1"},
			map[string]testutil.FileUpload{
				"video": {Filename: "v1.mp4", ContentType: "video/mp4", Body: []byte("version one")},
			})
		create.AssertStatus(http.StatusCreated)
		id := create.ID()
		oldKey := testutil.Field(t, create.Data(), "video")

		update := srv.PATCHMultipart("/stream_video_docs/"+id, nil,
			map[string]testutil.FileUpload{
				"video": {Filename: "v2.mp4", ContentType: "video/mp4", Body: []byte("version two, longer")},
			})
		update.AssertStatus(http.StatusOK)
		newKey := testutil.Field(t, update.Data(), "video")
		if newKey == oldKey {
			t.Fatal("update should mint a new key")
		}

		// auto_delete default deletes the replaced blob after the successful write.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && store.HasKey(oldKey) {
			time.Sleep(20 * time.Millisecond)
		}
		if store.HasKey(oldKey) {
			t.Error("old streamed blob should be deleted on update (auto_delete default)")
		}
		if !store.HasKey(newKey) {
			t.Error("new streamed blob should be present")
		}
	})
}

func TestStreamUpload_Standalone(t *testing.T) {
	t.Parallel()

	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{
		Models:      testutil.FileModels(),
		FileStorage: store,
	})

	body := []byte("a standalone streamed upload, straight to storage")
	resp := srv.POSTMultipart("/files", nil, map[string]testutil.FileUpload{
		"file": {Filename: "big.bin", ContentType: "application/octet-stream", Body: body},
	})
	resp.AssertStatus(http.StatusCreated)

	data := resp.Data()
	key := testutil.Field(t, data, "key")
	testutil.AssertNotEmpty(t, "key", key)
	// The response echoes the size measured while streaming.
	testutil.AssertEqual(t, "size", testutil.Field(t, data, "size"), float64(len(body)))

	// POST /files always streams now: Store saw size 0.
	if sizes := store.storeSizes(); len(sizes) != 1 || sizes[0] != 0 {
		t.Errorf("Store sizes = %v, want [0] (POST /files streams)", sizes)
	}

	served := srv.GETRaw("/files/" + key)
	served.AssertStatus(http.StatusOK)
	if string(served.Body) != string(body) {
		t.Errorf("served %q, want %q", served.Body, body)
	}
}

// TestStreamUpload_NonStreamingModelStillBuffers is the regression guard: a model
// with no upload:stream field must take the unchanged ParseMultipartForm path,
// which hands Store the real size. If the streaming parser leaked into every
// model, this size would be 0.
func TestStreamUpload_NonStreamingModelStillBuffers(t *testing.T) {
	t.Parallel()
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{
		Models:      testutil.FileModels(),
		FileStorage: store,
	})

	resp := srv.POSTMultipart("/documents", map[string]string{"title": "Buffered"},
		map[string]testutil.FileUpload{
			"file": {Filename: "d.pdf", ContentType: "application/pdf", Body: fakePDF},
		})
	resp.AssertStatus(http.StatusCreated)

	sizes := store.storeSizes()
	if len(sizes) != 1 || sizes[0] == 0 {
		t.Errorf("Store sizes = %v, want one non-zero size (buffered path knows the length up front)", sizes)
	}
}

// multipartParts builds a multipart body with parts in order, repeats included,
// which the map-shaped POSTMultipart cannot express.
func multipartParts(t *testing.T, parts ...[3]string) (contentType string, body []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		name, filename, value := p[0], p[1], p[2]
		var w io.Writer
		var err error
		if filename == "" {
			w, err = mw.CreateFormField(name)
		} else {
			w, err = mw.CreateFormFile(name, filename)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), buf.Bytes()
}

// Audit FILE-1: a file part that is not the streaming field is spilled to a temp
// file, which only closing its entry in ctx.Files removes. A repeated name
// replaced the entry, and a request refused midway never published any, so the
// temp files stayed: a disk filled one request at a time.
//
// Not parallel: it points TMPDIR, which is the process's, at a directory of its own.
func TestStreamUpload_LeavesNoTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{streamMixedDoc{}, streamClipDoc{}}, FileStorage: store})
	title := [3]string{"title", "", "x"}

	for _, tc := range []struct {
		name, path string
		status     int
		parts      [][3]string
	}{
		{"repeated unknown part", "/stream_mixed_docs", 201, [][3]string{title, {"junk", "a", "1"}, {"junk", "b", "2"}, {"junk", "c", "3"}}},
		{"repeated buffered field", "/stream_mixed_docs", 201, [][3]string{title, {"thumb", "a", "1"}, {"thumb", "b", "2"}}},
		{"refused by a later part", "/stream_clip_docs", 415, [][3]string{{"junk", "a", "1"}, {"clip", "x.txt", "not a pdf"}}},
		{"no repeats", "/stream_mixed_docs", 201, [][3]string{title, {"thumb", "a", "1"}, {"junk", "b", "2"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ct, body := multipartParts(t, tc.parts...)
			srv.POST(tc.path, body, map[string]string{"Content-Type": ct}).AssertStatus(tc.status)
			left, err := filepath.Glob(filepath.Join(tmp, "mfx-upload-*"))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range left {
				t.Errorf("left behind: %s", filepath.Base(f))
				os.Remove(f)
			}
		})
	}
}

// Repeating the streaming field stores an object per part, and the record names
// only the last, which has always been the one that counts.
func TestStreamUpload_RepeatedFieldKeepsOnlyTheLastObject(t *testing.T) {
	t.Parallel()
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{streamVideoDoc{}}, FileStorage: store})
	ct, body := multipartParts(t, [3]string{"title", "", "x"},
		[3]string{"video", "a.mp4", "first"}, [3]string{"video", "b.mp4", "second"}, [3]string{"video", "c.mp4", "third"})
	resp := srv.POST("/stream_video_docs", body, map[string]string{"Content-Type": ct})
	resp.AssertStatus(http.StatusCreated)
	key := testutil.Field(t, resp.Data(), "video")
	deadline := time.Now().Add(2 * time.Second)
	for len(store.Keys()) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if keys := store.Keys(); len(keys) != 1 || keys[0] != key {
		t.Errorf("stored objects %v, want only the record's %q", keys, key)
	}
	if got := srv.GETRaw("/files/" + key); string(got.Body) != "third" {
		t.Errorf("the record's file holds %q, want the last part", got.Body)
	}
}

// A streamed field is marked as stored, so the Service step does not check its key
// again. A form value of the same name, sent after the file, replaced the key and
// was then believed: any key at all, another principal's included.
func TestStreamUpload_ValueCannotReplaceTheStreamedKey(t *testing.T) {
	t.Parallel()
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{streamVideoDoc{}}, FileStorage: store})
	const foreign = "mfxs1/0123456789abcdef/uploads/theirs.mp4"
	if err := store.MemoryStorage.Store(context.Background(), foreign, bytes.NewReader([]byte("theirs")), maniflex.FileMeta{}); err != nil {
		t.Fatal(err)
	}
	title, file, value := [3]string{"title", "", "x"}, [3]string{"video", "a.mp4", "mine"}, [3]string{"video", "", foreign}
	for name, parts := range map[string][][3]string{"value last": {title, file, value}, "value first": {title, value, file}} {
		ct, body := multipartParts(t, parts...)
		resp := srv.POST("/stream_video_docs", body, map[string]string{"Content-Type": ct})
		resp.AssertStatus(http.StatusCreated)
		if key := testutil.Field(t, resp.Data(), "video"); key == foreign {
			t.Errorf("%s: the record points at another principal's file", name)
		} else if got := srv.GETRaw("/files/" + key); string(got.Body) != "mine" {
			t.Errorf("%s: the record's file holds %q, want the upload", name, got.Body)
		}
	}
	// On its own, the value is a key reference and is refused as one.
	ct, body := multipartParts(t, title, value)
	srv.POST("/stream_video_docs", body, map[string]string{"Content-Type": ct}).AssertStatus(http.StatusForbidden)
}

type streamReadonlyDoc struct {
	maniflex.BaseModel
	Title string `json:"title" db:"title"`
	Video string `json:"video" db:"video" mfx:"file,upload:stream,readonly"`
}

// A buffered upload to a field the client may not write is refused. A streamed one
// was stored, then dropped from the write, which left the object with no record.
func TestStreamUpload_UnwritableFieldStoresNothing(t *testing.T) {
	t.Parallel()
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{streamReadonlyDoc{}}, FileStorage: store})
	resp := srv.POSTMultipart("/stream_readonly_docs", map[string]string{"title": "x"},
		map[string]testutil.FileUpload{"video": {Filename: "a.mp4", ContentType: "video/mp4", Body: []byte("x")}})
	resp.AssertStatus(http.StatusUnprocessableEntity)
	if n := len(store.storeSizes()); n != 0 {
		t.Errorf("%d objects were stored for a field the client may not write", n)
	}
}

type streamFixedDoc struct {
	maniflex.BaseModel
	Fixed string `json:"fixed" db:"fixed" mfx:"file,upload:stream,immutable"`
	Swap  string `json:"swap"  db:"swap"  mfx:"file,upload:stream"`
}

func TestStreamUpload_Update(t *testing.T) {
	t.Parallel()
	store := newSizeSpy()
	srv := testutil.NewServer(t, testutil.Options{Models: []any{streamFixedDoc{}}, FileStorage: store})
	ct, body := multipartParts(t, [3]string{"fixed", "a", "fixed"}, [3]string{"swap", "b", "old"})
	created := srv.POST("/stream_fixed_docs", body, map[string]string{"Content-Type": ct})
	created.AssertStatus(http.StatusCreated) // an immutable field is set once
	path := "/stream_fixed_docs/" + created.ID()
	fixed := testutil.Field(t, created.Data(), "fixed")

	ct, body = multipartParts(t, [3]string{"fixed", "a", "changed"})
	srv.PATCH(path, body, map[string]string{"Content-Type": ct}).AssertStatus(http.StatusUnprocessableEntity)

	// Replacing the file with a repeated part leaves one object: neither
	// the old file nor the part that lost.
	ct, body = multipartParts(t, [3]string{"swap", "c", "lost"}, [3]string{"swap", "d", "new"})
	patched := srv.PATCH(path, body, map[string]string{"Content-Type": ct})
	patched.AssertStatus(http.StatusOK)
	swap := testutil.Field(t, patched.Data(), "swap")
	deadline := time.Now().Add(2 * time.Second)
	for len(store.Keys()) != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !store.HasKey(fixed) || !store.HasKey(swap) || len(store.Keys()) != 2 {
		t.Errorf("stored objects %v, want %q and %q", store.Keys(), fixed, swap)
	}
}
