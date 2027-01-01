package maniflex

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"strings"
	"time"
)

// FileACLMode controls how file field values are presented in API responses.
type FileACLMode string

const (
	// FileACLPrivate is the default: the storage key is returned as-is.
	// Downloads go through the per-model attachment route (3B.3a) which
	// enforces the same auth as the parent record read.
	FileACLPrivate FileACLMode = "private"

	// FileACLSigned causes the Response step to replace the storage key with
	// a pre-signed URL valid for Config.FileSignedURLTTL (default 1 hour).
	// Requires FileStorage.URL() support on the configured backend.
	FileACLSigned FileACLMode = "signed"

	// FileACLPublic causes the Response step to replace the storage key with
	// a permanent public URL. LocalStorage returns a /files/<key> path;
	// S3Storage returns the object's public URL (requires public-read ACL on
	// the bucket or object).
	FileACLPublic FileACLMode = "public"

	// DefaultFileSignedURLTTL is the default TTL for signed URLs when
	// Config.FileSignedURLTTL is zero.
	DefaultFileSignedURLTTL = time.Hour

	// DefaultMaxUploadBytes caps the total size of a multipart/form-data request
	// when FilesConfig.MaxUploadBytes is zero. Without a ceiling the body is
	// unbounded: everything past the in-memory buffer spools to temp files, so a
	// single long stream can fill the disk (BUG-5).
	DefaultMaxUploadBytes int64 = 32 << 20 // 32 MB

	// DefaultMaxUploadMemory is how much of a multipart request is buffered in
	// memory before the remainder spools to temp files, when
	// FilesConfig.MaxUploadMemory is zero. It matches net/http's own default.
	DefaultMaxUploadMemory int64 = 32 << 20 // 32 MB
)

// uploadLimitOr / uploadMemoryOr resolve a configured multipart limit, falling
// back to the framework default when it is left at zero.
func uploadLimitOr(configured int64) int64 {
	if configured > 0 {
		return configured
	}
	return DefaultMaxUploadBytes
}

func uploadMemoryOr(configured int64) int64 {
	if configured > 0 {
		return configured
	}
	return DefaultMaxUploadMemory
}

func (c FilesConfig) uploadLimit() int64 { return uploadLimitOr(c.MaxUploadBytes) }

// FileMeta describes an uploaded file's metadata.
type FileMeta struct {
	Key         string `json:"key"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Filename    string `json:"filename"`
}

// FilesConfig groups all file-upload/storage settings under Config.FilesConfig.
// It supersedes the flat Config.FileStorage / FileSignedURLTTL / FileMiddleware
// fields removed in this release.
//
// Minimal setup — enable model file fields and the standalone /files endpoints:
//
//	maniflex.New(maniflex.Config{
//	    FilesConfig: maniflex.FilesConfig{
//	        Storage:        storage.NewLocalStorage("./uploads"),
//	        MountEndpoints: true, // required: see the field doc below
//	    },
//	})
type FilesConfig struct {
	// Storage is the storage backend for file uploads. When nil, models with
	// mfx:"file" fields reject multipart uploads with 501, and the standalone
	// /files endpoints (if mounted) return 501. Set before calling Start(), or
	// use SetStorage() for two-step init.
	//
	// Use storage.NewLocalStorage(path) for disk-based storage, or implement
	// the FileStorage interface for S3, R2, GCS, etc.
	Storage FileStorage

	// MountEndpoints controls whether the standalone /files routes (POST /files,
	// GET /files/*, DELETE /files/*) are mounted. It defaults to false and is
	// NOT implied by setting Storage — you must opt in explicitly.
	//
	// Footgun: setting only Storage enables per-model attachment routes and
	// multipart handling on mfx:"file" fields, but leaves the standalone /files
	// endpoints unmounted (requests 404). If you relied on the pre-FilesConfig
	// behaviour where a non-nil FileStorage auto-mounted /files, set this true.
	//
	// Mounting with Storage still nil is allowed: the routes exist but every
	// request returns 501 NO_STORAGE until a backend is configured.
	MountEndpoints bool

	// AllowPublic explicitly declares that the standalone /files endpoints may
	// be reached without BeforeMiddlewares. It is consulted only by
	// Server.ValidateProduction; it does not mount routes or change runtime
	// authorization.
	AllowPublic bool

	// SignedURLTTL is the default time-to-live for pre-signed URLs generated
	// for mfx:"file_acl:signed" fields. Default: DefaultFileSignedURLTTL (1 hour).
	SignedURLTTL time.Duration

	// PresignUploadTTL is how long a URL from POST /{model}/{field}/upload-url stays
	// usable. Whoever holds one can write its key again until then, so keep it as
	// short as your clients' uploads allow. Unset, it is SignedURLTTL, but never more
	// than an hour.
	PresignUploadTTL time.Duration

	// MaxUploadBytes caps the total size of a multipart/form-data request — every
	// part summed, not per file. A request over the ceiling is rejected with
	// 413 BODY_TOO_LARGE as it streams, before anything is written to disk.
	// Default: DefaultMaxUploadBytes (32 MB). It applies to model create/update
	// uploads and to POST /files alike.
	//
	// The per-field mfx:"max_size" tag still applies on top of this: it bounds an
	// individual attachment, this bounds the request that carries it. Raise this
	// for large media, and note that a Deserialize-step body.MaxBodySize
	// (ctx.SetMaxBodySize) overrides it for the models it is registered on.
	MaxUploadBytes int64

	// MaxUploadMemory is how much of a multipart request is buffered in memory
	// before the remainder spools to temp files. Default: DefaultMaxUploadMemory
	// (32 MB). Lower it to trade memory for temp-file I/O; the total is still
	// bounded by MaxUploadBytes either way.
	MaxUploadMemory int64

	// KeyGen derives the storage key for a standalone POST /files upload from the
	// request context and the multipart header. When nil, DefaultKeyGen is used,
	// producing "uploads/<uuid>/<sanitised-filename>". Override it to route
	// uploads into a custom layout (e.g. per-tenant prefixes read from ctx.Auth).
	//
	// The returned string is used verbatim as the storage key; implementations
	// are responsible for sanitising any user-supplied component (see
	// sanitizeFilename / DefaultKeyGen for the framework's default).
	KeyGen func(ctx *ServerContext, header *multipart.FileHeader) string

	// KeyScope binds a minted storage key to the principal that minted it, so a
	// later create/update that references the key by name can be refused when the
	// referencing principal is not the one it was minted for. Without this, any
	// caller who learns a key (they leak through signed URLs and file_acl:private
	// responses) can point their own record at another record's — or another
	// tenant's — object, and an auto_delete field can then delete a blob it does
	// not own.
	//
	// KeyScope returns an opaque token identifying the owner of keys minted in
	// this request. Every minting path (POST /files, a presigned upload, and a
	// multipart upload through a model) prefixes the key with a hash of the token;
	// handleFileKeyReference and the FileKeys list verifier recompute the token
	// from the referencing request and refuse a key whose prefix does not match.
	//
	// When nil, the framework uses ctx.Auth.TenantID when set (so a tenant's
	// members share one scope), else ctx.Auth.UserID. An empty token — the return
	// for an anonymous request, and what you return to opt a request out — leaves
	// the key unscoped and referenceable by anyone, so the guarantee holds only
	// for keys minted while a principal was present. A key minted before this
	// release carries no scope prefix and is likewise left to the existence check,
	// so upgrading does not break references to already-stored keys.
	//
	// The token must resolve consistently across the mint request and the later
	// reference request; if your /files auth and your model auth populate ctx.Auth
	// differently, override KeyScope to read whatever both share.
	KeyScope func(ctx *ServerContext) string

	// ScopedReads makes GET /files/* answer 404 for a key minted for another
	// principal, as DELETE /files/* always does. See KeyScope.
	//
	// It is off by default because a backend that cannot sign, such as
	// LocalStorage, serves mfx:"file_acl:public" and "file_acl:signed" files
	// through this route, to readers who did not upload them. Turn it on if yours
	// serves only private files. A key with no scope is readable either way.
	ScopedReads bool

	// BeforeMiddlewares run before the standalone /files endpoints (POST /files,
	// GET /files/*, DELETE /files/*) with the supplied pipeline middleware
	// chain. Middlewares run in slice order; any that sets ctx.Response
	// short-circuits the request before the file handler runs.
	//
	// Empty (the default) leaves /files unauthenticated — backward-compatible
	// with pre-fix behaviour but unsafe for production: anyone who guesses a
	// key can delete arbitrary files. Recommended production setup:
	//
	//	maniflex.Config{
	//	    FilesConfig: maniflex.FilesConfig{
	//	        Storage:        storage.NewLocalStorage("./uploads"),
	//	        MountEndpoints: true,
	//	        BeforeMiddlewares: []maniflex.MiddlewareFunc{
	//	            auth.JWTAuth("...", auth.JWTOptions{}),
	//	            auth.RequireRole("admin"),
	//	        },
	//	    },
	//	}
	//
	// Per-model attachment routes (mfx:"file" fields on a registered model)
	// already run through the full Auth / DB pipeline and are unaffected.
	BeforeMiddlewares []MiddlewareFunc

	// AfterMiddlewares run after the standalone /files handler has served the
	// request. They are for observation and side effects only — audit logging,
	// metrics, cleanup — NOT for altering the response.
	//
	// The handler streams its response (status, headers, body) directly to the
	// client, so by the time an AfterMiddleware runs the response is already
	// committed to the wire and cannot be rewritten. Read the outcome via
	// ctx.Writer.(interface{ Status() int }).Status(); a middleware that sets
	// ctx.Response here is ignored (and logged) rather than corrupting the
	// already-sent body. To alter or replace the response, or to block the
	// request, use BeforeMiddlewares instead.
	//
	// Like BeforeMiddlewares, each runs in slice order and receives a next()
	// callback it must invoke to run the remaining chain.
	AfterMiddlewares []MiddlewareFunc
}

// FileStorage is the interface all file storage backends must implement.
// It is analogous to DBAdapter for database operations.
//
// Implementations:
//   - storage.LocalStorage — disk-based, ships with maniflex
//   - Bring your own: S3, R2, GCS, etc.
type FileStorage interface {
	// Store writes the contents of r to the given key with the supplied metadata.
	// The key is framework-generated; implementations must create any intermediate
	// directories or object prefixes as needed.
	//
	// meta.Size is the object's length in bytes when known, and 0 when it is not:
	// a streamed upload (mfx:"file,upload:stream" or POST /files) is piped through
	// before its length is known, so the backend must store an unsized reader —
	// read r to EOF rather than trusting meta.Size. On S3 this means a multipart
	// upload; the AWS SDK's transfer manager does it transparently.
	Store(ctx context.Context, key string, r io.Reader, meta FileMeta) error

	// Retrieve returns a ReadCloser for the file at key, along with its metadata.
	// Returns ErrFileNotFound when the key does not exist.
	Retrieve(ctx context.Context, key string) (io.ReadCloser, FileMeta, error)

	// Delete removes the file at key from storage. Implementations should
	// return ErrFileNotFound when the key does not exist so the standalone
	// DELETE /files/* handler can translate that into a 404. Returning nil
	// for a missing key is also acceptable for backends that cannot detect
	// it atomically (notably some S3-compatible APIs); callers must treat
	// both as "delete succeeded" except where a 404 is specifically wanted.
	Delete(ctx context.Context, key string) error

	// Exists reports whether the file at key exists in storage.
	Exists(ctx context.Context, key string) (bool, error)

	// Stat returns the metadata of the object at key without fetching its body.
	// Returns ErrFileNotFound when the key does not exist.
	//
	// Size and ContentType must reflect what is actually stored, because they are
	// what the framework checks an mfx:"file" field's max_size and accept rules
	// against when a record references a key uploaded out of band — a client that
	// uploaded 5 GB to a 60 MB field is caught here or nowhere.
	//
	// It exists because Exists answers only yes/no and Retrieve would download the
	// object to read its size, which for the large files this path is for is the
	// cost the path was created to avoid.
	Stat(ctx context.Context, key string) (FileMeta, error)

	// PresignUpload returns a short-lived authorisation for a client to write one
	// object directly to storage at key, bypassing the app process entirely.
	//
	// Implementations are not expected to make it single-use, because the storage
	// protocols cannot: a signature is verified, never spent. Bound it by expiry
	// and treat the object as rewritable by the holder until then.
	//
	// Return ErrPresignUnsupported when the backend cannot mint one. Do NOT return
	// an unauthenticated URL instead: a presigned upload that degrades to an open
	// one is a hole, not a fallback, and the caller answers 501 rather than
	// handing a client something that only looks signed.
	//
	// A backend that can pin opts.MaxSize into the signature must do so (S3's
	// POST-policy content-length-range does; a presigned PUT cannot). The
	// framework re-checks the stored object on completion regardless, so a backend
	// that cannot pin it is not unsafe — but the bytes have to be paid for and
	// stored before it can be caught, so pin it where you can.
	PresignUpload(ctx context.Context, key string, opts PresignUploadOptions) (*PresignedUpload, error)

	// URL returns a URL for the object at key, honouring whatever of opts the
	// backend can.
	//
	// opts.TTL is how long the URL stays valid; a backend that cannot produce
	// time-limited URLs must return an error rather than a URL that only looks
	// time-limited. A zero TTL is the FileACLPublic case and asks for a
	// permanent — or the longest available — URL.
	//
	// The response-header overrides are best-effort by design: pin the ones your
	// backend can put inside the signature and ignore the rest. Call
	// opts.ContentDisposition() rather than reading Download, Filename and
	// ResponseContentDisposition yourself, so every backend encodes a filename
	// the same way.
	//
	// LocalStorage returns a server-relative /files/<key> path and ignores every
	// option. S3Storage returns a presigned GET URL carrying the response-*
	// query parameters.
	URL(ctx context.Context, key string, opts PresignURLOptions) (string, error)
}

// RangeRetriever is an optional extension a FileStorage backend may implement
// to serve a byte window of an object without transferring the whole thing.
//
// When a backend implements it, GET /files/* and the per-model attachment route
// answer a Range request with 206 Partial Content, fetching only the requested
// bytes from storage — on a remote backend that is the difference between
// paying egress for a 2 GB video and paying it for the 1 MB the client seeked
// to. A backend that does not implement it still works: the framework falls
// back to net/http's ServeContent when the reader is seekable, and otherwise
// ignores the Range header and serves the whole object with 200.
//
// It is deliberately separate from FileStorage so that adding it is not a
// breaking change for third-party backends. LocalStorage and S3Storage both
// implement it.
type RangeRetriever interface {
	// RetrieveRange returns a reader over exactly the bytes
	// [offset, offset+length) of the object at key, along with its metadata.
	//
	// The framework resolves the window against the size reported by Stat
	// before calling, so offset and length are always absolute, in range, and
	// length is always positive — implementations do not need to clamp or to
	// interpret the relative forms of a Range header. The returned FileMeta may
	// describe the window rather than the object (its Size in particular); the
	// framework takes the object's content type and filename from Stat when the
	// window does not carry them.
	//
	// Returns ErrFileNotFound when the key does not exist.
	RetrieveRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, FileMeta, error)
}

// ErrFileNotFound is returned by FileStorage.Retrieve when the requested key
// does not exist.
var ErrFileNotFound = errors.New("file not found")

// ErrPresignUnsupported is returned by FileStorage.PresignUpload from a backend
// that cannot mint a presigned upload. The upload-url route answers 501 with it.
//
// Returning this is the correct, safe answer — the wrong one is an unsigned URL,
// which would be an unauthenticated write endpoint wearing a presigned URL's
// clothes. LocalStorage.URL already sets that precedent on the read side (it
// returns /files/<key> whatever the options), and a read served openly is a leak
// where a write served openly is an upload endpoint for the internet.
var ErrPresignUnsupported = errors.New("storage backend cannot presign uploads")

// PresignUploadOptions describes the upload a presigned request must permit. The
// framework fills it from the target mfx:"file" field's tags.
type PresignUploadOptions struct {
	// TTL is how long the presigned request stays valid.
	TTL time.Duration

	// MaxSize caps the object in bytes, from mfx:"max_size". Zero means no cap.
	// Pin it into the signature if the backend can (S3 POST-policy's
	// content-length-range); the framework re-checks on completion either way.
	MaxSize int64

	// ContentType is the media type the client declared at mint time. It has
	// already been checked against the field's mfx:"accept" list, so a backend
	// that can bind the signature to it should: that is what stops a client
	// declaring video/mp4 to get the URL and then uploading something else.
	ContentType string

	// Filename is the client's original filename, for a Content-Disposition the
	// backend may wish to store. Already sanitised into the key.
	Filename string
}

// PresignedUpload is a short-lived authorisation for a client to write one
// object directly to storage. It is what the upload-url route returns.
//
// It authorises one key, not one write. Nothing spends it, so until ExpiresAt
// passes its holder can write that key again — overwriting bytes a record
// already points at. FilesConfig.PresignUploadTTL is what shortens that window.
type PresignedUpload struct {
	// URL is where the client sends the upload.
	URL string `json:"url"`

	// Method is the HTTP method to use — "POST" for an S3 POST-policy form,
	// "PUT" for a presigned PUT.
	Method string `json:"method"`

	// Fields are form values the client must send alongside the file, in this
	// order, as multipart/form-data with the file last. POST-policy only.
	Fields map[string]string `json:"fields,omitempty"`

	// Headers are headers the client must set verbatim. Presigned PUT only.
	Headers map[string]string `json:"headers,omitempty"`

	// Key is the storage key the object will land at — the value to send back in
	// the record's file field to complete the upload. The framework mints it; a
	// client never chooses it, or it could aim an upload at another record's
	// object.
	Key string `json:"key"`

	// ExpiresAt is when the authorisation stops working.
	ExpiresAt time.Time `json:"expires_at"`

	// MaxSize echoes the cap the signature pins, so a client can fail a too-large
	// file before spending the upload rather than after.
	MaxSize int64 `json:"max_size,omitempty"`
}

// PresignURLOptions describes the URL FileStorage.URL should mint. It replaces
// the bare ttl parameter so a caller can pin the headers the object is served
// with, not merely how long the URL stays valid.
//
// Every field beyond TTL is a hint the backend honours where it can. A backend
// that cannot honour one ignores it rather than failing: LocalStorage has no
// signature to put them in and returns the same /files/<key> path whatever is
// set, exactly as it already ignores TTL.
type PresignURLOptions struct {
	// TTL is how long the URL stays valid.
	//
	// Zero keeps the meaning the ttl parameter had: the public / permanent mode,
	// in which a backend returns the longest-lived URL it can (S3 caps presigned
	// URLs at 7 days). A zero-valued PresignURLOptions therefore asks for a
	// long-lived URL — set TTL explicitly whenever you want a short one.
	TTL time.Duration

	// ResponseCacheControl overrides the Cache-Control header the backend serves
	// this object with, for this URL only (S3's response-cache-control).
	ResponseCacheControl string

	// ResponseContentDisposition overrides Content-Disposition. Prefer Download
	// and Filename below, which encode the header correctly for you; set this
	// when you need a form they cannot express. It always wins over them.
	ResponseContentDisposition string

	// ResponseContentEncoding overrides Content-Encoding.
	ResponseContentEncoding string

	// ResponseContentLanguage overrides Content-Language.
	ResponseContentLanguage string

	// ResponseContentType overrides Content-Type — useful to serve an object
	// stored as application/octet-stream as its real media type without
	// rewriting the stored metadata.
	ResponseContentType string

	// ResponseExpires overrides the Expires header. The zero time means unset.
	ResponseExpires time.Time

	// Download asks for Content-Disposition: attachment, so a browser saves the
	// object rather than rendering it. Ignored when ResponseContentDisposition
	// is set.
	Download bool

	// Filename is the name a browser should save the object as. Ignored when
	// ResponseContentDisposition is set. Encoded per RFC 5987 when it cannot be
	// written as a plain filename= parameter, so non-ASCII names survive.
	Filename string

	// VersionID selects one version of the object on a backend that keeps them
	// (an S3 versioned bucket). Empty means the current version; backends
	// without object versioning ignore it.
	VersionID string
}

// ContentDisposition returns the Content-Disposition this URL should serve
// with, or "" when the caller asked for none.
//
// An explicit ResponseContentDisposition always wins. Otherwise Download and
// Filename compose one through mime.FormatMediaType — the same encoder
// setFileHeaders uses for a proxied download — so a presigned URL and a
// download through GET /files/* name the same object identically, filename*
// form included.
//
// Backends must call this rather than reading the three fields themselves, or
// they will each encode filenames slightly differently.
func (o PresignURLOptions) ContentDisposition() string {
	if o.ResponseContentDisposition != "" {
		return o.ResponseContentDisposition
	}
	if !o.Download && o.Filename == "" {
		return ""
	}
	disposition := "inline"
	if o.Download {
		disposition = "attachment"
	}
	if o.Filename == "" {
		return disposition
	}
	// Defensive: FormatMediaType returns "" for input it cannot encode. Fall
	// back to the bare disposition rather than dropping the header entirely.
	if formatted := mime.FormatMediaType(disposition, map[string]string{
		"filename": o.Filename,
	}); formatted != "" {
		return formatted
	}
	return disposition
}

// UploadedFile holds a parsed file from a multipart request, ready for
// processing by the Service step.
type UploadedFile struct {
	Filename    string
	ContentType string
	Size        int64
	Reader      io.ReadCloser
}

// SignedURLCapable is an optional FileStorage capability. A backend whose URL
// cannot be time-limited implements it and reports false, so the framework can
// say so at startup instead of letting a mfx:"file_acl:signed" field quietly
// resolve to a permanent one.
//
// Not implementing it means "yes": every backend that genuinely signs — S3 and
// anything like it — needs to do nothing, and no existing implementation
// changes behaviour by staying silent.
type SignedURLCapable interface {
	// SupportsSignedURL reports whether URL honours PresignURLOptions.Expiry.
	SupportsSignedURL() bool
}

// storageSignsURLs reports whether fs can mint a time-limited URL, assuming yes
// for any backend that does not declare otherwise.
func storageSignsURLs(fs FileStorage) bool {
	if c, ok := fs.(SignedURLCapable); ok {
		return c.SupportsSignedURL()
	}
	return true
}

// collectFileACLIssues reports mfx:"file_acl:signed" fields configured against a
// backend that cannot sign.
//
// FileACLSigned is documented as requiring URL() support, and nothing checked
// it. LocalStorage returns /files/<key> whatever the options — a permanent path,
// served by a route whose auth is the operator's to arrange — so a field marked
// as needing time-limited access silently got unlimited access instead. The
// developer stated the security property they wanted and the response quietly
// carried a weaker one, with no error at any layer.
//
// Only the signed mode is a downgrade: public asks for a permanent URL and gets
// exactly that, and private never calls URL at all — its downloads go through
// the attachment route, which enforces the parent record's own auth.
//
// Strict-gated, because this is long-standing behaviour and failing the boot
// would refuse to start applications already relying on it. Boot warns
// regardless — see warnUnsignedFileACL.
func collectFileACLIssues(reg *Registry, fs FileStorage, strict bool, issues *issueList) {
	if !strict {
		return
	}
	for _, m := range unsignedFileACLModels(reg, fs) {
		issues.addStrict("storage",
			"%s has mfx:\"file_acl:signed\" field(s) %s but the configured FileStorage "+
				"cannot mint a time-limited URL, so each resolves to a permanent path "+
				"instead — unlimited access where limited was asked for. Use a backend "+
				"that signs, or mark the field file_acl:private so downloads go through "+
				"the attachment route and inherit the record's own auth",
			m.name, strings.Join(m.fields, ", "))
	}
}

// unsignedFileACLModel names one model whose signed file fields cannot be signed.
type unsignedFileACLModel struct {
	name   string
	fields []string
}

// unsignedFileACLModels returns the affected models in registry order. Empty
// when no storage is configured, or when the backend can sign.
func unsignedFileACLModels(reg *Registry, fs FileStorage) []unsignedFileACLModel {
	if fs == nil || reg == nil || storageSignsURLs(fs) {
		return nil
	}
	var out []unsignedFileACLModel
	for _, m := range reg.All() {
		var fields []string
		for _, f := range m.Fields {
			if f.Tags.File && f.Tags.FileACL == FileACLSigned {
				fields = append(fields, f.Tags.JSONName)
			}
		}
		if len(fields) > 0 {
			out = append(out, unsignedFileACLModel{name: m.Name, fields: fields})
		}
	}
	return out
}

// warnUnsignedFileACL logs once at boot for the same condition, because the
// applications most likely to hit it are the ones that never turned Strict on —
// LocalStorage is the development default.
func warnUnsignedFileACL(reg *Registry, cfg *Config, l *slog.Logger) {
	if cfg.Strict {
		return // already a startup error
	}
	for _, m := range unsignedFileACLModels(reg, cfg.FilesConfig.Storage) {
		l.Warn("file_acl:signed resolves to a permanent URL: the configured FileStorage "+
			"cannot mint a time-limited one, so these fields are served without the "+
			"expiry they ask for",
			slog.String("model", m.name),
			slog.String("fields", strings.Join(m.fields, ", ")),
			slog.String("hint", "use a signing backend, or mark the field file_acl:private"))
	}
}
