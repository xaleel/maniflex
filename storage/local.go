// Package storage provides file storage backends for maniflex.
// LocalStorage is the built-in disk-based implementation.
package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/xaleel/maniflex"
)

// LocalStorage stores files on the local filesystem under a root directory.
// File metadata is persisted as a sibling .meta.json file alongside each
// stored file, so Retrieve can return content type and filename without a
// separate metadata database.
//
// Key layout on disk:
//
//	{BasePath}/{key}            — the file itself
//	{BasePath}/{key}.meta.json  — JSON-encoded maniflex.FileMeta
type LocalStorage struct {
	basePath string // absolute path to the root directory
	root     *os.Root

	// mu keeps a file and its metadata, which are replaced one after the other, from
	// being read or removed in between. It is not held while content is copied.
	mu sync.RWMutex

	urlPrefix atomic.Value // string, see SetURLPrefix
}

// NewLocalStorage creates a LocalStorage rooted at basePath.
// The directory is created if it does not exist.
func NewLocalStorage(basePath string) (*LocalStorage, error) {
	abs, err := filepath.Abs(basePath)
	if err != nil {
		return nil, fmt.Errorf("storage: resolve base path: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create base path: %w", err)
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("storage: open base path: %w", err)
	}
	return &LocalStorage{basePath: abs, root: root}, nil
}

// Close releases the directory handle held by LocalStorage. Call it when the
// storage backend is no longer in use.
func (s *LocalStorage) Close() error {
	return s.root.Close()
}

// Store writes the contents of r to the given key. The file appears, or replaces the
// one that was there, only once it is complete: a write that fails or is cancelled
// leaves the key as it was.
func (s *LocalStorage) Store(ctx context.Context, key string, r io.Reader, meta maniflex.FileMeta) error {
	if isMetaKey(key) {
		return fmt.Errorf("storage: key %q reserved for metadata sidecar", key)
	}
	name, err := relativeKey(key)
	if err != nil {
		return err
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("storage: marshal metadata for %q: %w", key, err)
	}
	dir := filepath.Dir(name)
	if err := s.root.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("storage: create directories for %q: %w", key, err)
	}

	// The metadata suffix keeps the unfinished files out of reach of any key.
	tmp := filepath.Join(dir, ".tmp-"+uuid.NewString())
	tmpData, tmpMeta := tmp+".data"+metaSuffix, tmp+metaSuffix
	defer s.root.Remove(tmpData) //nolint:errcheck // gone once renamed
	defer s.root.Remove(tmpMeta) //nolint:errcheck // gone once renamed

	f, err := s.root.Create(tmpData)
	if err != nil {
		return fmt.Errorf("storage: create file %q: %w", key, err)
	}
	if _, err := io.Copy(f, ctxReader{ctx: ctx, r: r}); err != nil {
		f.Close()
		return fmt.Errorf("storage: write file %q: %w", key, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("storage: close file %q: %w", key, err)
	}
	if err := s.root.WriteFile(tmpMeta, metaBytes, 0o644); err != nil {
		return fmt.Errorf("storage: write metadata for %q: %w", key, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// A rename would replace a symlink that leads outside the root. Refuse it, as
	// every other operation does.
	for _, p := range []string{name, name + metaSuffix} {
		fi, err := s.root.Stat(p)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("storage: store %q: %w", key, err)
		}
		if err == nil && fi.IsDir() {
			return fmt.Errorf("storage: key %q names a directory", key)
		}
	}
	// Metadata first: a crash in between then leaves no file without its type.
	if err := s.root.Rename(tmpMeta, name+metaSuffix); err != nil {
		return fmt.Errorf("storage: write metadata for %q: %w", key, err)
	}
	if err := s.root.Rename(tmpData, name); err != nil {
		return fmt.Errorf("storage: write file %q: %w", key, err)
	}
	return nil
}

// Retrieve returns a ReadCloser for the file at key, along with its metadata.
// Keys naming the metadata sidecar resolve to ErrFileNotFound rather than
// serving the sidecar as if it were stored content — see isMetaKey for what
// counts as naming it.
func (s *LocalStorage) Retrieve(_ context.Context, key string) (io.ReadCloser, maniflex.FileMeta, error) {
	return s.open(key)
}

// RetrieveRange implements maniflex.RangeRetriever: it serves a byte window of
// a stored file without reading past it, so a client seeking into a large
// video does not drag the whole file through the process.
//
// The framework has already resolved offset and length against the size Stat
// reported, so the window is known to be in range.
func (s *LocalStorage) RetrieveRange(_ context.Context, key string, offset, length int64) (io.ReadCloser, maniflex.FileMeta, error) {
	f, meta, err := s.open(key)
	if err != nil {
		return nil, maniflex.FileMeta{}, err
	}
	return sectionReadCloser{
		Reader: io.NewSectionReader(f, offset, length),
		closer: f,
	}, meta, nil
}

// open resolves a key to an open file plus its sidecar metadata. Shared by
// Retrieve and RetrieveRange, which differ only in what they read from it.
func (s *LocalStorage) open(key string) (*os.File, maniflex.FileMeta, error) {
	name, err := relativeKey(key)
	if err != nil {
		return nil, maniflex.FileMeta{}, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	f, err := s.root.Open(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, maniflex.FileMeta{}, maniflex.ErrFileNotFound
		}
		return nil, maniflex.FileMeta{}, fmt.Errorf("storage: open file %q: %w", key, err)
	}

	meta, err := s.readMeta(name)
	if err != nil {
		f.Close()
		return nil, maniflex.FileMeta{}, err
	}

	return f, meta, nil
}

// sectionReadCloser adapts a window over an open file into the ReadCloser the
// storage interface returns, so closing the window closes the file behind it.
type sectionReadCloser struct {
	io.Reader
	closer io.Closer
}

func (s sectionReadCloser) Close() error { return s.closer.Close() }

// Delete removes the file and its metadata from storage. Returns
// maniflex.ErrFileNotFound when the key does not exist so the standalone
// /files handler can translate that into a 404.
func (s *LocalStorage) Delete(_ context.Context, key string) error {
	name, err := relativeKey(key)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	primary := s.root.Remove(name)
	if primary != nil && !os.IsNotExist(primary) {
		return fmt.Errorf("storage: delete file %q: %w", key, primary)
	}
	// Always try the metadata sidecar — it may exist even when the primary
	// file is missing (interrupted write) and we shouldn't leak it.
	if err := s.root.Remove(name + metaSuffix); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("storage: delete metadata for %q: %w", key, err)
	}
	if primary != nil && os.IsNotExist(primary) {
		return maniflex.ErrFileNotFound
	}
	return nil
}

// Exists reports whether the file at key exists in storage.
func (s *LocalStorage) Exists(_ context.Context, key string) (bool, error) {
	name, err := relativeKey(key)
	if err != nil {
		return false, err
	}
	_, err = s.root.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("storage: stat %q: %w", key, err)
	}
	return true, nil
}

// URL implements maniflex.FileStorage. LocalStorage does not support pre-signed
// URLs — it returns a server-relative <PathPrefix>/files/<key> path for both signed and
// public modes, and ignores every field of opts. The caller is responsible for
// serving that path (the framework mounts GET /files/* when FileStorage is
// configured). For time-limited access, integrate an HMAC-signed token at the
// application layer or switch to an S3-compatible backend.
//
// The response-header overrides are ignored rather than reflected into the
// returned path on purpose. LocalStorage is served from the application's own
// origin and the parameters would be unsigned, so honouring a caller-chosen
// ResponseContentType over stored bytes would hand any caller a stored-XSS
// vector on the API origin — the thing setFileHeaders' nosniff and inline
// allowlist exist to prevent.
func (s *LocalStorage) URL(_ context.Context, key string, _ maniflex.PresignURLOptions) (string, error) {
	if key == "" {
		return "", fmt.Errorf("storage: key must not be empty")
	}
	// Clean as relativeKey does, or a browser would resolve ".." to another route.
	segments := strings.Split(path.Clean("/"+key), "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	prefix, _ := s.urlPrefix.Load().(string)
	return prefix + "/files" + strings.Join(segments, "/"), nil
}

// SetURLPrefix sets the path that URL puts before /files. maniflex calls it with
// Config.PathPrefix, where the route is mounted. A LocalStorage shared by servers
// with different prefixes links to the one created last.
func (s *LocalStorage) SetURLPrefix(prefix string) {
	s.urlPrefix.Store(strings.TrimRight(prefix, "/"))
}

// Stat implements maniflex.FileStorage. It reads the metadata sidecar without
// opening the file itself.
func (s *LocalStorage) Stat(_ context.Context, key string) (maniflex.FileMeta, error) {
	name, err := relativeKey(key)
	if err != nil {
		return maniflex.FileMeta{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	fi, err := s.root.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return maniflex.FileMeta{}, maniflex.ErrFileNotFound
		}
		return maniflex.FileMeta{}, fmt.Errorf("storage: stat %q: %w", key, err)
	}
	if fi.IsDir() {
		return maniflex.FileMeta{}, maniflex.ErrFileNotFound
	}

	meta, err := s.readMeta(name)
	if err != nil {
		return maniflex.FileMeta{}, err
	}
	meta.Key = key
	// The file on disk is the authority on its own length; the sidecar records
	// what the uploader claimed. They agree unless something wrote around us, and
	// where they disagree the caller is enforcing a size limit — so the byte count
	// that actually exists is the one that must be checked.
	meta.Size = fi.Size()
	return meta, nil
}

// PresignUpload implements maniflex.FileStorage. LocalStorage cannot presign:
// there is no signature to mint and no endpoint to mint one for.
//
// It returns ErrPresignUnsupported rather than a /files/<key> path, deliberately.
// URL() does return such a path for FileACLSigned — it has always pretended to
// presign on the read side — but repeating that here would publish an
// unauthenticated write endpoint to any client that asked for one, which is not
// a degraded presigned upload but the absence of authentication. The upload-url
// route turns this into a 501 that says so.
func (s *LocalStorage) PresignUpload(_ context.Context, _ string,
	_ maniflex.PresignUploadOptions,
) (*maniflex.PresignedUpload, error) {
	return nil, maniflex.ErrPresignUnsupported
}

// SupportsSignedURL implements maniflex.SignedURLCapable. It reports false: URL
// ignores PresignURLOptions.Expiry and hands back the same /files/<key> path
// whatever is asked of it.
//
// Declaring it is what lets the framework say so at startup. A field tagged
// mfx:"file_acl:signed" against this backend asked for time-limited access and
// received permanent access, and until now nothing anywhere reported the
// difference — not this method, not the response, not the boot (audit S7).
func (s *LocalStorage) SupportsSignedURL() bool { return false }

// Compile-time interface check.
var _ maniflex.FileStorage = (*LocalStorage)(nil)
var _ maniflex.SignedURLCapable = (*LocalStorage)(nil)
var _ io.Closer = (*LocalStorage)(nil)

// metaSuffix is the sibling-file extension for the JSON metadata sidecar
// written next to each stored file.
const metaSuffix = ".meta.json"

// isMetaKey reports whether key targets the internal metadata sidecar. Store
// rejects these outright and every other operation resolves them to
// ErrFileNotFound, so a client cannot read, overwrite or delete the framework's
// own bookkeeping through the file handler.
//
// The comparison folds case and trailing dots and spaces, because the check is
// only as good as the filesystem's own idea of when two names are the same
// name. Windows and macOS match case-insensitively, and Windows strips trailing
// dots and spaces from a path component, so "x.META.JSON", "x.meta.json." and
// "x.meta.json " all open x.meta.json there — verified against os.Root, which
// blocks alternate data streams but not these. An exact suffix match classified
// all three as ordinary keys and served the sidecar (audit S10).
//
// The folding is unconditional rather than build-tagged to the platforms that
// need it: which keys an application may use should not change when it moves
// from Linux to Windows.
//
// Not covered: Windows 8.3 short-name aliases, which are not derived from the
// long name by any transformation of the string, so no string test can catch
// them. Leave 8.3 generation disabled — the default on non-system volumes since
// Windows Server 2008 R2.
func isMetaKey(key string) bool {
	// Trailing punctuation first, so "x.meta.json. " folds the same as "x.meta.json.".
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(key, ". ")), metaSuffix)
}

// ctxReader bridges a context.Context into an io.Reader so io.Copy stops
// the moment ctx is cancelled. Without this the Copy can block on a slow
// network upload past the request deadline / server shutdown.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// relativeKey normalizes a storage key into the relative name accepted by
// os.Root. Leading and parent components retain the historical behavior of
// collapsing to the storage root, while os.Root provides the actual
// symlink-safe containment for every filesystem operation.
func relativeKey(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("storage: key must not be empty")
	}
	// The reserved-namespace check lives here rather than in each method,
	// because this is the one function every filesystem operation already calls
	// to resolve a key. Store, Retrieve, Delete, Exists and Stat each had to
	// remember the guard independently and three of them did not, so a client
	// could Stat, probe and delete the sidecar of any file it could name
	// (audit S10). Anything added here later inherits the check.
	//
	// ErrFileNotFound rather than a descriptive error: to a caller the sidecar
	// has to be indistinguishable from a key that was never stored, on reads and
	// deletes alike. Store checks before calling this and reports the reserved
	// key plainly, because on a write the operator is looking at their own KeyGen
	// rather than at somebody else's file.
	if isMetaKey(key) {
		return "", maniflex.ErrFileNotFound
	}

	cleaned := filepath.FromSlash(filepath.Clean("/" + key))
	// filepath.Clean("/" + key) produces an absolute-looking path like "/a/b",
	// so strip the leading separator to make it relative to os.Root.
	cleaned = strings.TrimPrefix(cleaned, string(filepath.Separator))
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("storage: key %q does not name a file", key)
	}
	return cleaned, nil
}

// readMeta reads the .meta.json sibling for the given rooted file name.
func (s *LocalStorage) readMeta(name string) (maniflex.FileMeta, error) {
	data, err := s.root.ReadFile(name + metaSuffix)
	if err != nil {
		if os.IsNotExist(err) {
			// No metadata file — return empty metadata (best-effort).
			return maniflex.FileMeta{}, nil
		}
		return maniflex.FileMeta{}, fmt.Errorf("storage: read metadata: %w", err)
	}
	var meta maniflex.FileMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return maniflex.FileMeta{}, fmt.Errorf("storage: parse metadata: %w", err)
	}
	return meta, nil
}
