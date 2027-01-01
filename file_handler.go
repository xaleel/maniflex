package maniflex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
)

// fileHandlers holds standalone file upload/download/delete handlers.
// These operate outside the model pipeline (like the health endpoint).
type fileHandlers struct {
	config FilesConfig
}

var errMissingFileKey = errors.New("file key is required")

// decodeWildcardFileKey returns the storage key captured by /files/*.
//
// net/http normally decodes URL.Path before Chi sees it. When an encoded slash
// (or another non-canonical path escape) requires URL.RawPath, Chi deliberately
// routes on that escaped form instead. Decode only in that case so every key is
// decoded exactly once: unconditional unescaping would turn a literal "%2F"
// key segment into "/", while QueryUnescape would incorrectly turn "+" into a
// space.
func decodeWildcardFileKey(r *http.Request) (string, error) {
	key := chi.URLParam(r, "*")
	if key == "" {
		return "", errMissingFileKey
	}
	if r.URL == nil || r.URL.RawPath == "" {
		return key, nil
	}
	decoded, err := url.PathUnescape(key)
	if err != nil {
		return "", fmt.Errorf("decode file key: %w", err)
	}
	return decoded, nil
}

func DefaultKeyGen(_ *ServerContext, header *multipart.FileHeader) string {
	return fmt.Sprintf("uploads/%s/%s", uuid.New().String(),
		sanitizeFilename(header.Filename))
}

func newFileHandlers(config FilesConfig) *fileHandlers {
	if config.KeyGen == nil {
		config.KeyGen = DefaultKeyGen
	}
	return &fileHandlers{config}
}

// Upload handles POST /files — standalone file upload not tied to a model.
// Accepts multipart/form-data with a single "file" field.
// Returns 201 with {"data": {"key":"...","content_type":"...","size":123,"filename":"..."}}.
//
// It streams the "file" part straight to storage as it arrives off the socket,
// via the multipart reader, so a large upload never lands on the app server's
// disk. Because the size is not known until the part is fully read, meta.Size
// reaches the backend as 0 (the backend must accept an unsized reader), and a
// custom KeyGen sees a *multipart.FileHeader whose Size is 0 — the filename and
// headers it usually keys on are populated as before.
func (fh *fileHandlers) Upload(ctx *ServerContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fh.config.Storage == nil {
			ctx.logServerError(http.StatusNotImplemented, "NO_STORAGE", "file storage not configured")
			writeJSONError(w, http.StatusNotImplemented, "NO_STORAGE",
				"file storage not configured")
			return
		}

		// Bound the body before reading it. The one file part is the whole request,
		// so this cap is the file's ceiling; anything past it errors as it streams
		// rather than landing on disk (BUG-5).
		limit := fh.config.uploadLimit()
		r.Body = http.MaxBytesReader(w, r.Body, limit)

		mr, err := r.MultipartReader()
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "MULTIPART_ERROR",
				fmt.Sprintf("failed to read multipart form: %s", err.Error()))
			return
		}

		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				writeJSONError(w, http.StatusBadRequest, "NO_FILE",
					"missing 'file' field in multipart form")
				return
			}
			if err != nil {
				if isBodyTooLarge(err) {
					writeJSONError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE",
						fmt.Sprintf("request body exceeds %s limit", formatByteSize(limit)))
					return
				}
				writeJSONError(w, http.StatusBadRequest, "MULTIPART_ERROR",
					fmt.Sprintf("failed to parse multipart form: %s", err.Error()))
				return
			}
			if part.FormName() != "file" {
				part.Close()
				continue
			}
			fh.streamUpload(w, r, ctx, part, limit)
			part.Close()
			return
		}
	}
}

// streamUpload pipes a single found "file" part directly into storage and writes
// the 201 response. Split out of Upload so the part-finding loop stays readable.
func (fh *fileHandlers) streamUpload(w http.ResponseWriter, r *http.Request, ctx *ServerContext, part *multipart.Part, limit int64) {
	contentType, body, err := resolveContentTypeStreaming(part.Header.Get("Content-Type"), part)
	if err != nil {
		if isBodyTooLarge(err) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE",
				fmt.Sprintf("request body exceeds %s limit", formatByteSize(limit)))
			return
		}
		writeJSONError(w, http.StatusBadRequest, "FILE_READ_ERROR",
			fmt.Sprintf("failed to read uploaded file: %s", err.Error()))
		return
	}

	// Bind the minted key to the caller (P1-20). ctx.Auth is populated by any
	// BeforeMiddlewares that ran; an unauthenticated POST /files yields no scope
	// and an unscoped, freely-referenceable key — as before this release. The
	// header carries the filename/headers a custom KeyGen keys on; Size is 0
	// because a streamed part's length is not known until it is read.
	header := &multipart.FileHeader{Filename: part.FileName(), Header: part.Header}
	key := applyKeyScope(resolveKeyScope(fh.config.KeyScope, ctx), fh.config.KeyGen(ctx, header))

	counter := &measuredReader{r: body}
	meta := FileMeta{
		Key:         key,
		ContentType: contentType,
		Filename:    part.FileName(),
	}
	if err := fh.config.Storage.Store(r.Context(), key, counter, meta); err != nil {
		if isBodyTooLarge(err) || counter.n >= limit {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE",
				fmt.Sprintf("request body exceeds %s limit", formatByteSize(limit)))
			return
		}
		ctx.logServerError(http.StatusInternalServerError, "STORE_ERROR", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "STORE_ERROR",
			fmt.Sprintf("failed to store file: %s", err.Error()))
		return
	}
	meta.Size = counter.n

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{
		"data": meta,
	})
}

// Serve handles GET /files/* — streams a file from storage to the client.
// A Range request is answered with 206 Partial Content when the backend or the
// reader can satisfy one; see serveStoredFile for how that is resolved.
func (fh *fileHandlers) Serve(ctx *ServerContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fh.config.Storage == nil {
			ctx.logServerError(http.StatusNotImplemented, "NO_STORAGE", "file storage not configured")
			writeJSONError(w, http.StatusNotImplemented, "NO_STORAGE",
				"file storage not configured")
			return
		}

		key, err := decodeWildcardFileKey(r)
		if errors.Is(err, errMissingFileKey) {
			writeJSONError(w, http.StatusBadRequest, "MISSING_KEY",
				"file key is required")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "DECODE_ERROR",
				"Failed to unescape URI encoded key")
			return
		}

		if fh.config.ScopedReads && !keyInScope(fh.config.KeyScope, ctx, key) {
			writeFileNotFound(w, key)
			return
		}

		defaultCacheControl(w, "private")
		if ferr := serveStoredFile(r.Context(), w, r, fh.config.Storage, key); ferr != nil {
			ctx.logServerError(ferr.Status, ferr.Code, ferr.Message)
			writeJSONError(w, ferr.Status, ferr.Code, ferr.Message)
		}
	}
}

// inlineSafeContentTypes lists the media types that are safe to render inline in
// a browser (together with X-Content-Type-Options: nosniff). Anything not on the
// list — notably text/html, image/svg+xml (SVG can carry inline <script>), and
// XML — is served as an attachment so a stored file cannot run as script on the
// API origin (stored XSS).
var inlineSafeContentTypes = map[string]bool{
	"image/png":       true,
	"image/jpeg":      true,
	"image/gif":       true,
	"image/webp":      true,
	"image/bmp":       true,
	"image/x-icon":    true,
	"application/pdf": true,
	"text/plain":      true,
}

// inlineSafeContentType reports whether ct (a possibly parameterised media type
// such as "text/plain; charset=utf-8") is on the inline allowlist.
func inlineSafeContentType(ct string) bool {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return inlineSafeContentTypes[strings.ToLower(strings.TrimSpace(ct))]
}

// defaultCacheControl sets Cache-Control unless a middleware already has. Without one,
// a shared cache may store a 200 and serve it to callers who were never authorised
// (audit FILE-7).
func defaultCacheControl(w http.ResponseWriter, value string) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", value)
	}
}

// setFileHeaders writes the content and security headers a stored file is
// served with, without touching the status line or body. Split out of
// writeFileResponse so the 206 Partial Content path (3B.3b) emits exactly the
// same headers before adding its own Content-Range.
func setFileHeaders(w http.ResponseWriter, meta FileMeta) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if meta.ContentType != "" {
		w.Header().Set("Content-Type", meta.ContentType)
	}
	disposition := "attachment"
	if inlineSafeContentType(meta.ContentType) {
		disposition = "inline"
	}
	if meta.Filename != "" {
		// FileMeta may come from a custom or backfilled storage backend, so do
		// not assume Filename passed through the upload sanitizer. Let the
		// standard library quote parameter syntax and emit filename* for values
		// (such as UTF-8 or controls) that cannot safely use filename=.
		formatted := mime.FormatMediaType(disposition, map[string]string{
			"filename": meta.Filename,
		})
		if formatted != "" {
			disposition = formatted
		}
	}
	w.Header().Set("Content-Disposition", disposition)
}

// writeFileResponse sets content headers from FileMeta and streams the body.
// Shared by /files/* and the per-model attachment route (OpReadAttachment) so
// the two paths emit identical headers.
//
// Security (SEC-4): the browser is told never to MIME-sniff the stored bytes
// (X-Content-Type-Options: nosniff), and only known-safe content types are
// served inline — everything else is forced to download (Content-Disposition:
// attachment) so a stored HTML/SVG file cannot execute script on the API origin.
func writeFileResponse(w http.ResponseWriter, meta FileMeta, rc io.Reader) {
	setFileHeaders(w, meta)
	// A seekable reader can serve a range even from a backend that has not
	// adopted RangeRetriever, because ServeContent can seek it (3B.3b).
	if _, ok := rc.(io.Seeker); ok {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if meta.Size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", meta.Size))
	}
	io.Copy(w, rc)
}

// Delete handles DELETE /files/* — removes a file from storage.
// Returns 204 No Content on success.
func (fh *fileHandlers) Delete(ctx *ServerContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fh.config.Storage == nil {
			ctx.logServerError(http.StatusNotImplemented, "NO_STORAGE", "file storage not configured")
			writeJSONError(w, http.StatusNotImplemented, "NO_STORAGE",
				"file storage not configured")
			return
		}

		key, err := decodeWildcardFileKey(r)
		if errors.Is(err, errMissingFileKey) {
			writeJSONError(w, http.StatusBadRequest, "MISSING_KEY",
				"file key is required")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "DECODE_ERROR",
				"Failed to unescape URI encoded key")
			return
		}

		// Another principal's file is reported as missing, so that the answer does
		// not say which keys exist (audit FILE-4).
		if !keyInScope(fh.config.KeyScope, ctx, key) {
			writeFileNotFound(w, key)
			return
		}

		// Delete directly. The previous Exists+Delete sequence was a TOCTOU race:
		// two concurrent deletes of the same key both passed Exists, then one
		// hit a successful 204 and the other returned a 500 "DELETE_ERROR".
		// Translating ErrFileNotFound here keeps the missing-key 404 contract
		// without the extra round-trip.
		if err := fh.config.Storage.Delete(r.Context(), key); err != nil {
			if errors.Is(err, ErrFileNotFound) {
				writeFileNotFound(w, key)
				return
			}
			ctx.logServerError(http.StatusInternalServerError, "DELETE_ERROR", err.Error())
			writeJSONError(w, http.StatusInternalServerError, "DELETE_ERROR",
				fmt.Sprintf("failed to delete file: %s", err.Error()))
			return
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

func writeFileNotFound(w http.ResponseWriter, key string) {
	writeJSONError(w, http.StatusNotFound, "FILE_NOT_FOUND", fmt.Sprintf("file %q not found", key))
}

// wrapFileMiddleware runs the configured Config.FileMiddleware chain in front
// of a standalone /files handler. Each MiddlewareFunc sees a synthesised
// ServerContext (no Model, no Operation — those concepts don't apply outside
// the model pipeline) that exposes Request, Writer, Ctx, RequestID, and the
// service-wide logger, which is enough surface for auth middleware to read
// the Authorization header and populate ctx.Auth or short-circuit with
// ctx.Response.
//
// When the chain runs through without short-circuiting, the wrapped file
// handler is invoked. When any middleware sets ctx.Response, it is written
// to the wire and the file handler is not called. When a middleware returns
// an error, the response is a generic 500 — middleware that wants a specific
// status should call ctx.Abort instead of returning.
func wrapFileMiddleware(cfg *Config, hf func(ctx *ServerContext) http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The file handlers stream directly to the wire (Serve does io.Copy of
		// arbitrarily large files), so the response is committed the moment the
		// handler runs. obs records the outcome without buffering the body,
		// letting AfterMiddlewares observe the result and guarding against a
		// double-write when ctx.Response is set after the body is already sent.
		//
		// chi's wrapper rather than a local struct{http.ResponseWriter}: the
		// latter forwards only Write and WriteHeader and silently drops every
		// other interface the concrete writer implements. io.ReaderFrom is the
		// one that costs here — io.Copy hands the copy to the destination's
		// ReadFrom when it has one, which is net/http's own path to the
		// connection, so dropping it put every download through a generic
		// user-space loop (audit M6). Flusher, Hijacker and Pusher survive with
		// it. Its ReadFrom also marks the header written and counts the bytes,
		// so wrote() below stays correct across the fast path; a hand-rolled
		// ReadFrom that forwarded straight to the embedded writer would report
		// "nothing sent" after streaming a whole file and stack a 500 on top of
		// it (audit M2, by another route).
		obs := chiMiddleware.NewWrapResponseWriter(w, r.ProtoMajor)

		// Whether any part of the response has reached the client. Status is
		// set by WriteHeader (explicitly or via the first Write/ReadFrom);
		// BytesWritten covers a handler that wrote a body without a status.
		// AfterMiddlewares read the same state through the documented
		// ctx.Writer.(interface{ Status() int }), which chi's wrapper satisfies.
		wrote := func() bool { return obs.Status() != 0 || obs.BytesWritten() > 0 }
		reqID := chiMiddleware.GetReqID(r.Context())
		ctx := &ServerContext{
			Request:     r,
			Writer:      obs,
			Ctx:         r.Context(),
			RequestID:   reqID,
			logger:      cfg.logger(),
			serviceName: cfg.ServiceName,
			trace:       cfg.traceConfig(),
		}
		attachRequestObservation(r, ctx)
		if reqID != "" {
			w.Header().Set("X-Request-Id", reqID)
		}
		if len(cfg.FilesConfig.BeforeMiddlewares)+len(cfg.FilesConfig.AfterMiddlewares) == 0 {
			hf(ctx).ServeHTTP(obs, r)
			return
		}

		ib := 0
		ia := 0
		var run func() error
		run = func() error {
			if ctx.Response != nil {
				return nil // a prior before-middleware short-circuited
			}
			if ib >= len(cfg.FilesConfig.BeforeMiddlewares) {
				// run handler once, after all BeforeMiddlewares have passed
				if ia == 0 {
					hf(ctx).ServeHTTP(obs, r) // streams straight to the client
				}
				// all AfterMiddlewares ran
				if ia >= len(cfg.FilesConfig.AfterMiddlewares) {
					return nil
				}
				// run AfterMiddlewares
				mw := cfg.FilesConfig.AfterMiddlewares[ia]
				ia++
				return mw(ctx, run)
			}
			mw := cfg.FilesConfig.BeforeMiddlewares[ib]
			ib++
			return mw(ctx, run)
		}

		if err := run(); err != nil {
			ctx.logServerError(http.StatusInternalServerError, "INTERNAL", err.Error())
			// Don't stack a 500 on top of an already-streamed body.
			if !wrote() {
				writeJSONError(obs, http.StatusInternalServerError, "INTERNAL",
					"internal server error")
			}
			return
		}

		// The handler streams its response directly. Only fall back to writing
		// ctx.Response when the handler never ran — i.e. a before-middleware
		// short-circuited. An after-middleware that sets ctx.Response once the
		// body is already on the wire cannot rewrite it; warn instead of
		// emitting a corrupt double-write.
		if ctx.Response != nil {
			if wrote() {
				cfg.logger().Warn("file middleware: ctx.Response set after the response was already sent; ignoring",
					"status", obs.Status())
			} else {
				ctx.Response.Write(obs)
			}
		}
	})
}

// writeJSONError writes a maniflex-style error envelope.
func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	if isServerErrorStatus(status) {
		message = publicServerErrorMessage(status)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}

// maxFilenameLen caps the post-sanitization filename to keep storage keys
// bounded — the filename is appended to the key, so an unbounded user-supplied
// name produces an unbounded S3 key.
const maxFilenameLen = 120

// sanitizeFilename collapses a user-supplied filename to a safe storage-key
// component. It restricts the charset to `[A-Za-z0-9._-]`, strips leading
// dots to prevent hidden-file confusion, truncates to maxFilenameLen, and
// falls back to "unnamed" for empty / pathological inputs.
//
// Beyond directory traversal (covered by stripping `/` and `\`), the previous
// implementation let control characters through — `\r` / `\n` corrupt the
// `Content-Disposition` header on download, and `..` could survive inside a
// longer name. The charset filter eliminates both classes.
func sanitizeFilename(name string) string {
	// Drop everything that isn't safe ASCII; map anything else to `_`.
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	// Strip leading dots so `.htaccess` style names don't become hidden files
	// in the storage layout.
	cleaned = strings.TrimLeft(cleaned, ".")
	if len(cleaned) > maxFilenameLen {
		cleaned = cleaned[:maxFilenameLen]
	}
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "unnamed"
	}
	return cleaned
}
