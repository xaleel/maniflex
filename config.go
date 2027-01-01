package maniflex

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// HTTPMiddleware wraps the server's HTTP router. Unlike pipeline middleware,
// it runs before route dispatch and therefore before Auth. Use this layer for
// protocol concerns such as CORS preflight, request shaping, and edge logging.
type HTTPMiddleware func(http.Handler) http.Handler

// DocumentationConfig controls the generated OpenAPI and AsyncAPI endpoints.
// Its zero value mounts neither endpoint, keeping internal schemas private by
// default. Set Public only when the documents are intentionally public, or
// provide Middleware to mount both endpoints behind a shared access policy.
type DocumentationConfig struct {
	// Public explicitly publishes generated documentation without requiring a
	// documentation-specific access policy. Global HTTPMiddlewares still apply.
	Public bool

	// Middleware wraps the generated OpenAPI and AsyncAPI endpoints in order.
	// It is also an explicit opt-in to mounting them. Use AdaptAuth to reuse
	// pipeline auth middleware such as auth.JWTAuth and auth.RequireRole.
	Middleware []HTTPMiddleware
}

// ProbesConfig governs the three probe endpoints — GET {prefix}/live,
// {prefix}/ready and {prefix}/health.
//
// The probes are mounted straight onto the router and never enter the model
// pipeline, so no Pipeline.Auth middleware runs for them and authx.AllowPublic
// has nothing to exempt them from. That is deliberate: an orchestrator's probe
// is the canonical unauthenticated request. This struct is the way to override
// it — the only lever scoped to the probes alone, since Config.HTTPMiddlewares
// wraps every route on the router.
//
// The zero value mounts all three publicly, which is what shipped before this
// existed.
//
//	cfg.Probes = maniflex.ProbesConfig{
//	    // Readiness names your dependencies and reports which are down.
//	    Ready:  maniflex.ProbeConfig{Middleware: []maniflex.HTTPMiddleware{probeToken}},
//	    // The legacy endpoint, retired in favour of /live and /ready.
//	    Health: maniflex.ProbeConfig{Disabled: true},
//	}
//
// Think before gating Live. A liveness probe that receives a 401 is a liveness
// probe that fails, and an orchestrator answers a failing liveness probe by
// killing the process — during the graceful drain, taking its in-flight
// requests with it. Gate Ready and leave Live open, or make the probe carry the
// credential: a middleware that reads a query parameter works from a kubelet
// httpGet path, where a rotating header does not.
type ProbesConfig struct {
	// Middleware wraps every mounted probe, in order. A probe's own Middleware
	// runs after this chain, not instead of it. Use AdaptAuth to reuse pipeline
	// auth middleware such as auth.JWTAuth.
	Middleware []HTTPMiddleware

	// Live, Ready and Health configure one probe each.
	Live   ProbeConfig
	Ready  ProbeConfig
	Health ProbeConfig

	// PublishReadinessChecks writes the per-dependency results into the
	// {prefix}/ready body:
	//
	//	false  503 {"status":"not_ready"}
	//	true   503 {"status":"not_ready","checks":{"db":"ok","billing":"error"}}
	//
	// It is off by default because the map names every ReadinessChecks entry
	// and says which of them are failing — telling anyone who can reach the
	// probe what the application is built on, and when it is degraded. The
	// status code is the whole of an orchestrator's contract, so withholding
	// the names costs it nothing, and a failing check is logged through
	// Config.Logger either way.
	//
	// Turn it on where the probe is reachable only from inside the cluster, or
	// alongside a Ready.Middleware that says who may read it.
	//
	// {prefix}/health is unaffected: its "db" key is a name the framework owns
	// rather than one the application chose, so it describes no topology.
	PublishReadinessChecks bool
}

// ProbeConfig is one probe's share of ProbesConfig.
type ProbeConfig struct {
	// Disabled leaves this probe off the router entirely, so a request for it
	// gets the router's 404 rather than a handler that refuses. Nothing is
	// mounted, so neither Middleware chain runs for it.
	Disabled bool

	// Middleware wraps this probe in order, after ProbesConfig.Middleware.
	Middleware []HTTPMiddleware
}

// QueryLimits bounds client-controlled URL query and aggregate complexity.
// Zero fields inherit the global/default value; negative fields explicitly
// disable that individual limit. ModelConfig.QueryLimits can tighten or
// override the global values for one model, except MaxURLBytes remains subject
// to the global hard ceiling applied before route dispatch.
type QueryLimits struct {
	// MaxURLBytes bounds the complete request URI. Default: 8 KiB.
	MaxURLBytes int
	// MaxFilterClauses bounds all client-supplied filter expressions. Default: 32.
	MaxFilterClauses int
	// MaxFilterGroups bounds distinct bracketed OR groups. Default: 8.
	MaxFilterGroups int
	// MaxFiltersPerGroup bounds clauses within one bracketed OR group. Default: 8.
	MaxFiltersPerGroup int
	// MaxSortFields bounds comma-separated sort terms. Default: 8.
	MaxSortFields int
	// MaxSelectFields bounds projected fields. Default: 64.
	MaxSelectFields int
	// MaxIncludes bounds requested relation include paths. Default: 8.
	MaxIncludes int

	// MaxAggregateSelectFields bounds aggregate expressions. Default: 16.
	MaxAggregateSelectFields int
	// MaxAggregateGroupFields bounds GROUP BY columns. Default: 8.
	MaxAggregateGroupFields int
	// MaxAggregateFilters bounds aggregate WHERE conditions. Default: 32.
	MaxAggregateFilters int
	// MaxAggregateHaving bounds aggregate HAVING conditions. Default: 16.
	MaxAggregateHaving int
	// MaxAggregateSortFields bounds aggregate ORDER BY terms. Default: 8.
	MaxAggregateSortFields int
	// DefaultAggregateRows is used when the HTTP aggregate request omits limit.
	// Default: 100.
	DefaultAggregateRows int
	// MaxAggregateRows clamps an HTTP aggregate request's positive limit.
	// Default: 200.
	MaxAggregateRows int
}

var defaultQueryLimits = QueryLimits{
	MaxURLBytes:              8 << 10,
	MaxFilterClauses:         32,
	MaxFilterGroups:          8,
	MaxFiltersPerGroup:       8,
	MaxSortFields:            8,
	MaxSelectFields:          64,
	MaxIncludes:              8,
	MaxAggregateSelectFields: 16,
	MaxAggregateGroupFields:  8,
	MaxAggregateFilters:      32,
	MaxAggregateHaving:       16,
	MaxAggregateSortFields:   8,
	DefaultAggregateRows:     100,
	MaxAggregateRows:         200,
}

func resolveQueryLimits(base, override QueryLimits) QueryLimits {
	out := base
	dst := []*int{
		&out.MaxURLBytes,
		&out.MaxFilterClauses,
		&out.MaxFilterGroups,
		&out.MaxFiltersPerGroup,
		&out.MaxSortFields,
		&out.MaxSelectFields,
		&out.MaxIncludes,
		&out.MaxAggregateSelectFields,
		&out.MaxAggregateGroupFields,
		&out.MaxAggregateFilters,
		&out.MaxAggregateHaving,
		&out.MaxAggregateSortFields,
		&out.DefaultAggregateRows,
		&out.MaxAggregateRows,
	}
	src := []int{
		override.MaxURLBytes,
		override.MaxFilterClauses,
		override.MaxFilterGroups,
		override.MaxFiltersPerGroup,
		override.MaxSortFields,
		override.MaxSelectFields,
		override.MaxIncludes,
		override.MaxAggregateSelectFields,
		override.MaxAggregateGroupFields,
		override.MaxAggregateFilters,
		override.MaxAggregateHaving,
		override.MaxAggregateSortFields,
		override.DefaultAggregateRows,
		override.MaxAggregateRows,
	}
	for i, value := range src {
		if value != 0 {
			*dst[i] = value
		}
	}
	if out.MaxAggregateRows > 0 && out.DefaultAggregateRows > out.MaxAggregateRows {
		out.DefaultAggregateRows = out.MaxAggregateRows
	}
	return out
}

// SoftDeleteStyle indicates how soft deletion is stored in the database.
type SoftDeleteStyle int

const (
	// SoftDeleteTimestamp stores a nullable timestamp; NULL means not deleted.
	SoftDeleteTimestamp SoftDeleteStyle = iota
	// SoftDeleteBool stores a boolean flag; false/0 means not deleted.
	SoftDeleteBool
)

// SoftDeleteConfig describes how a model handles soft deletion.
// When Enabled is false (default) hard-deletes are performed.
type SoftDeleteConfig struct {
	Enabled   bool
	Field     string          // DB column name, e.g. "deleted_at"
	FieldType SoftDeleteStyle // how to test "is deleted"
}

// ModelMiddleware holds per-step middleware registered alongside a model at
// registration time. Every middleware is implicitly scoped to the model it is
// registered with; adding a ForModel option is not required and would be
// redundant.
//
// Used by jobs/maniflex.Mount to install write-blockers and force-filters without
// requiring a separate server.Pipeline.X.Register call after registration.
type ModelMiddleware struct {
	Auth        []MiddlewareFunc
	Deserialize []MiddlewareFunc
	Validate    []MiddlewareFunc
	Service     []MiddlewareFunc
	DB          []MiddlewareFunc
	Response    []MiddlewareFunc
}

// ModelConfig holds user-supplied options for a single registered model.
// All fields are optional; sensible defaults are derived from the struct name.
type ModelConfig struct {
	// TableName overrides the auto-generated snake_case plural table name.
	TableName string
	// SoftDelete opts the model into soft deletion.
	SoftDelete SoftDeleteConfig
	// Middleware holds per-model pipeline middleware installed at registration
	// time. nil means no per-model middleware.
	Middleware *ModelMiddleware

	// QueryLimits overrides non-zero fields from Config.QueryLimits for this
	// model. Use it to tighten expensive models independently.
	QueryLimits QueryLimits

	// Versioned enables field-change history for this model. AutoMigrate
	// creates a sibling {model}_history table. Every write emits a history row
	// with a per-field diff. Equivalent to mfx:"versioned" on BaseModel.
	Versioned bool
	// VersionedDiffOnly skips the snapshot column. Only changed fields are
	// stored. Equivalent to mfx:"versioned:diff_only" on BaseModel.
	VersionedDiffOnly bool
	// VersionedRequired makes a failed history write fail the request.
	//
	// By default a history write that fails is logged and the primary write
	// still succeeds, so a data change can end up with no history row and
	// nothing tells the caller (audit MS-L7). That is the right default for a
	// model where history is a convenience, and the wrong one where it is an
	// audit record: the gap is silent and only shows up when someone asks what
	// changed. With this set, the failure is returned and — when the write is
	// running in a transaction — the primary write rolls back with it, so the
	// row and its history entry stand or fall together.
	//
	// Note that without a transaction there is nothing to roll back: the
	// primary write has already committed, and the error only tells the caller
	// that history is missing.
	VersionedRequired bool

	// DisableAutoJunction opts this model out of many-to-many auto-detection.
	//
	// A model with exactly two BelongsTo relations to distinct models is treated
	// as a join table and registers a many-to-many between its two endpoints.
	// That is right for a real join table and wrong for an entity that happens
	// to have two foreign keys — Order{customer_id, shipping_address_id} — which
	// this turns off (audit MS-L9). Explicit mfx:"through:" relations are
	// unaffected.
	DisableAutoJunction bool

	// Junction marks this model as a many-to-many join table. Set by embedding
	// maniflex.JunctionModel; settable here for a model whose struct you do not
	// control. See JunctionModel for what it implies.
	Junction bool
	// JunctionUnique adds a UNIQUE index over the junction's two key columns and
	// lets includes collapse duplicate links. Set by mfx:"unique" on the
	// JunctionModel embed. Off by default — a junction carrying its own columns
	// may legitimately repeat a pair.
	JunctionUnique bool

	// Indices declares extra DB indexes to create during AutoMigrate. Use this
	// to pre-declare indexes that the framework would otherwise auto-generate
	// (e.g. for mfx:"scheduled" timestamp columns) so duplicates are skipped.
	Indices []IndexSpec

	// Adapter overrides Config.DB for this model only. When non-nil, all CRUD
	// reads/writes, AutoMigrate, and transactions for this model route through
	// it instead of the global Config.DB.
	//
	// Leave nil to use Config.DB. Used to spread aggregates across separate
	// databases (e.g. orders DB vs. inventory DB) without running multiple
	// service binaries.
	//
	// maniflex.Batch and pkg/saga cannot span adapters in a single transaction —
	// Batch construction rejects mixed-adapter model sets; sagas are the
	// supported cross-adapter pattern.
	//
	// "Same adapter" means the same value under ==, so two models sharing a
	// database must be given the *same* adapter, not two equivalent ones opened
	// against the same DSN — those are separate connection pools and separate
	// transactions, and the framework has no way to tell they point at one
	// database. See the DBAdapter godoc for the comparability contract this puts
	// on an implementation.
	Adapter DBAdapter

	// ExportEnabled mounts GET /:model/export when true. The route accepts the
	// same filter and sort query parameters as the standard list endpoint and
	// streams the result as CSV (default) or XLSX (?format=xlsx). Hidden and
	// writeonly fields are excluded from the output.
	ExportEnabled bool

	// ExportRawCSV writes CSV export cells exactly as stored. By default one that a
	// spreadsheet would run as a formula (it starts with =, +, -, @, a tab or a line
	// break, and is not a plain number) gets a leading apostrophe, since whoever can
	// write the record could otherwise run a formula on the computer of whoever
	// opens the file. Set it for an export that only programs read.
	ExportRawCSV bool

	// MaxExportRows caps the number of rows the export endpoint will return.
	// 0 means use DefaultMaxExportRows (100,000). Exports that would exceed
	// the cap return 413 Request Entity Too Large.
	MaxExportRows int

	// CursorField opts the model into keyset (cursor) pagination and names the
	// column the ?cursor= walk orders by. Value is the JSON or DB name of the
	// field (resolved to a DB column at registration); empty leaves the model on
	// offset (?page=/?limit=) pagination only. Equivalent to declaring
	// mfx:"cursor_field:<name>" on a field. The cursor field should be indexed
	// and effectively monotonic (e.g. created_at, a sequence) for best results;
	// id is always appended as the tiebreaker so the keyset boundary is total.
	CursorField string

	// BaseModelTags widens the mfx options on the three columns BaseModel
	// contributes. Keys are DB column names ("id", "created_at",
	// "updated_at"); values use the same comma-separated syntax as an mfx
	// struct tag.
	//
	// BaseModel is framework-owned, so its struct tags are the one place a
	// model author cannot reach. Each column defaults to mfx:"readonly" and
	// nothing more — filterable and sortable widen a model's public query
	// surface, and that is a decision each model should make rather than
	// inherit. This is where it makes it:
	//
	//	server.MustRegister(Post{}, maniflex.ModelConfig{
	//	    BaseModelTags: map[string]string{
	//	        "id":         "filterable,sortable",
	//	        "created_at": "filterable,sortable,index",
	//	    },
	//	})
	//
	// Options are unioned onto the defaults, so this can widen a BaseModel
	// column and can never strip a protective default. Each column accepts
	// only the options meaningful for it; anything else is a registration
	// error:
	//
	//	id          filterable, sortable
	//	created_at  filterable, sortable, index, hidden
	//	updated_at  filterable, sortable, index, hidden
	BaseModelTags map[string]string

	// AggregateEnabled mounts GET /:model/aggregate when true. The route takes the
	// aggregation (select/group_by/where/having/order_by/limit) as URL-encoded
	// JSON in the ?aggregate= query parameter, validates every referenced field
	// against the model's filterable/sortable allow-list, and runs it through
	// ctx.Aggregate. It dispatches as the list operation, so auth and row-isolation
	// middleware registered for OpList apply unchanged and any ?filter= query
	// parameters (including tenancy force-filters) are AND-ed into the aggregate
	// WHERE.
	//
	// The spec is a query parameter and not a request body because this is a GET:
	// a GET body is dropped by many proxies and CDNs and cannot be sent by fetch()
	// at all. The body is not read; sending one gets a 400 naming ?aggregate=.
	//
	// Field and operator names use the same convention as ?filter=/?sort=:
	// the JSON field name (DB column name also accepted). Only count, sum, avg,
	// min, max, and count_distinct are exposed. The result is returned as a
	// JSON array of group rows under the usual {"data": ...} envelope.
	AggregateEnabled bool

	// RestoreEnabled mounts POST /:model/{id}/restore when true, clearing the
	// delete marker so the row is live again. It requires the model to soft-delete;
	// on a model that hard-deletes there is nothing to restore and the route is
	// not mounted.
	//
	// It is off by default: un-deleting is a privileged operation, and an endpoint
	// that appeared merely because a version was upgraded would not be covered by
	// the authorisation an app already wrote.
	//
	// It dispatches as the update operation, so middleware registered for
	// OpUpdate — auth, tenancy, force filters, audit — applies unchanged and an
	// app's existing "who may modify this row" rule governs restoring it too.
	// Use ctx.IsRestore() where the two must be told apart.
	//
	// The request carries no body. Restoring a row that is not deleted is a 404,
	// mirroring the re-delete guard. Only the delete marker is written:
	// updated_at is left alone, so a restore does not masquerade as an edit.
	//
	// Requires a database adapter implementing Restorer; one that does not
	// answers 501. The bundled SQLite and Postgres adapters do.
	//
	// Cascade is not undone. A restore brings back the row it names and nothing
	// else, because nothing records which children an onDelete:cascade removed —
	// restore each explicitly, or model the relationship so the children survive.
	RestoreEnabled bool

	// SearchLanguage names the text-search configuration used for full-text
	// search (?q=) on mfx:"searchable" fields. On Postgres it is the
	// to_tsvector / websearch_to_tsquery configuration name (default "english");
	// on SQLite it is ignored (the FTS5 porter tokenizer is language-agnostic).
	// The value is embedded into SQL as a config identifier — it must be a plain
	// identifier ([A-Za-z_]+) and is rejected at registration otherwise. Empty
	// means the framework default ("english").
	SearchLanguage string

	// GlobalSearchable opts the model into the built-in cross-model search
	// endpoint (GET /search, enabled via Server.EnableGlobalSearch). Only models
	// with this flag are searched by that endpoint and may be named in its
	// ?models= filter. It requires the model to declare at least one
	// mfx:"searchable" field — registration fails otherwise. It has no bearing on
	// per-model ?q= search (that needs only mfx:"searchable"), nor on ctx.Search
	// called with an explicit model list (the Action-scoped path, which the app
	// authorises itself).
	GlobalSearchable bool

	// DefaultLocale is the model-level fallback locale for LocaleString fields
	// in resolve/split mode when the client did not request a specific locale
	// and the field has no default_locale tag. Falls back to
	// LocaleOptions.Default when empty.
	DefaultLocale string

	// DefaultLocaleMode sets the default response representation for all
	// LocaleString fields on this model that do not carry an explicit mode tag.
	// When empty the app-level LocaleOptions.DefaultLocaleMode applies, then
	// the framework default (split).
	DefaultLocaleMode LocaleMode

	// OptimisticLock enables If-Match / ETag concurrency control for PATCH and
	// DELETE operations. When set, the DB step fetches the current record before
	// executing the write, computes its ETag (MD5 of the JSON response body),
	// and returns 412 Precondition Failed if the If-Match header does not match.
	//
	// The ETag format is identical to the one emitted by response.Cache, so
	// clients can obtain it via a preceding GET and use it on the mutating
	// request without special handling.
	//
	// If-Match: * is the RFC 9110 wildcard — it holds for any existing record,
	// so it means "overwrite whatever is there, but do not create it" rather
	// than pinning a particular version.
	//
	// Requests that omit the If-Match header bypass the check — the field
	// opts in to enforcement, not to mandatory locking.
	OptimisticLock bool

	// Singleton turns the model into a single-row config / feature-flag
	// resource. Instead of the usual collection + item routes, the model mounts
	// only GET and PATCH on its bare table path (no id, no POST/DELETE/list):
	//
	//	GET   /{table}   → read the one row
	//	PATCH /{table}   → update the one row
	//
	// The row is provisioned lazily on first access, so GET returns column
	// defaults before anything is written and PATCH always targets an existing
	// row. Singleton models must not declare mfx:"required" fields — the
	// auto-provisioned row has no values to satisfy them.
	//
	// Which row is "the one row" depends on whether the request is scoped.
	//
	// Unscoped, it is a single global row under the well-known SingletonID: the
	// "admin edits one config record, clients read it at launch" shape (GET
	// /config).
	//
	// Scoped — a db.Tenancy or db.ForceFilter registered on the DB step for this
	// model — it is one row per scope, resolved and provisioned per caller:
	//
	//	server.MustRegister(StoreSite{}, maniflex.ModelConfig{Singleton: true})
	//	server.Pipeline.DB.Register(
	//	    db.Tenancy("owner_id", ownerOf),
	//	    maniflex.ForModel("StoreSite"),
	//	)
	//	// GET /store_sites → this owner's storefront, created on first access
	//
	// That covers the per-tenant settings/profile/storefront record, which is
	// otherwise Headless plus a hand-written Action — and an Action skips the
	// Validate step, so that workaround silently loses every mfx tag rule
	// (required, enum, min/max, immutable) along with the generated schema.
	//
	// A scoped row keeps an ordinary generated primary key; SingletonID names the
	// global row only. Give the scope column a unique index (mfx:"unique") so two
	// concurrent first accesses cannot both provision a row — the loser then
	// collides and re-reads the winner's.
	Singleton bool

	// Headless registers the model fully — migration, registry, typed access,
	// relations — but mounts NO REST routes for it. Use it to back a path with a
	// custom server.Action instead of the auto-generated CRUD: a model and an
	// action cannot both own the same method+path (chi panics at boot), so set
	// Headless on the model to free its table path (e.g. GET /threads) for the
	// action. The model is still reachable via ctx.GetModel / typed CRUD and via
	// relations from other models. Takes precedence over Singleton.
	Headless bool
}

// SingletonID is the fixed primary key of the row backing an *unscoped*
// ModelConfig.Singleton model. The row is created with this id on first access
// and every GET/PATCH on the model addresses it.
//
// It does not apply to a singleton scoped by a forced filter (db.Tenancy,
// db.ForceFilter): there is one row per scope there, so one fixed id could not
// name them, and each keeps an ordinary generated primary key.
const SingletonID = "singleton"

// DefaultMaxExportRows is the row cap used when ModelConfig.MaxExportRows
// is unset.
const DefaultMaxExportRows = 100_000

// DefaultMaxConcurrentExports is the number of exports allowed to run at once
// when Config.MaxConcurrentExports is unset.
const DefaultMaxConcurrentExports = 4

// Config is the top-level configuration passed to New().
type Config struct {
	// Port the HTTP server listens on. Default: 8080. A value outside 1-65535 is
	// refused at startup rather than at net.Listen, which runs after migration
	// and after services have started.
	Port int

	// PathPrefix is prepended to every generated route. Default: "/api".
	//
	// It is normalised to one leading slash and no trailing one, so "api",
	// "/api/" and "//api" all mean "/api" and "/" mounts the API at the router
	// root. Read it back from the Config for the canonical form.
	PathPrefix string

	// Documentation controls the generated OpenAPI and AsyncAPI endpoints.
	// The zero value keeps them unmounted. See DocumentationConfig.
	Documentation DocumentationConfig

	// QueryLimits bounds client-controlled URL query and aggregate complexity.
	// Zero fields receive production-safe defaults; see QueryLimits.
	QueryLimits QueryLimits

	// HTTPMiddlewares wrap the generated router in registration order. They run
	// after panic recovery, request-ID assignment, and optional trusted-proxy IP
	// resolution, but before route dispatch and every pipeline step.
	//
	// CORS belongs here so browser preflight requests can be answered before
	// authentication. For example:
	//
	//   cfg.HTTPMiddlewares = []maniflex.HTTPMiddleware{
	//       response.CORSHeaders("https://app.example.com"),
	//   }
	HTTPMiddlewares []HTTPMiddleware

	// RequestObservers receive the final status, full router-to-response
	// duration, and route metadata for every HTTP request. Unlike pipeline
	// middleware, observers also see requests rejected by Auth or before
	// dispatch. Use response.Logging and response.Metrics for the built-in
	// adapters, or Server.ObserveRequests after New.
	RequestObservers []RequestObserver

	// HTTPAccessControlled declares that HTTPMiddlewares contains an access
	// policy which protects every route before dispatch. ValidateProduction
	// treats this as an explicit protected-access decision for generated model,
	// action, search, documentation, and standalone file routes.
	//
	// This is an assertion only: setting it does not install authentication.
	// ValidateProduction rejects it when HTTPMiddlewares is empty.
	HTTPAccessControlled bool

	// StaticDir is the filesystem directory served as static files, or "" to
	// serve none. Static serving is opt-in: an empty StaticDir mounts nothing.
	// (It used to fall back to "<cwd>/static", which silently published any
	// static/ directory that happened to be in the working tree.) A relative
	// path is resolved against the working directory; a named directory that
	// does not exist is skipped with a warning, not an error. Ignored when
	// StaticDisabled is true.
	//
	// Files are served verbatim under StaticPrefix: with StaticDir "public" and
	// the default prefix, public/app.js is reachable at /static/app.js, and a
	// single-page app under public/admin/ (with its own index.html) is served in
	// full at /static/admin/, nested assets included.
	//
	// Three limits apply to what is reachable, so pointing this at a directory
	// that is also a working tree does not publish its contents:
	//
	//   - Only GET and HEAD are answered.
	//   - A path component beginning with a dot is refused — .env, .git/config,
	//     .htpasswd and their kind. The exception is .well-known, the
	//     IANA-registered prefix (RFC 8615) ACME challenges, security.txt and
	//     apple-app-site-association are fetched from.
	//   - Every path is resolved inside the directory through os.Root, so a
	//     symlink under StaticDir cannot read outside it, and neither can "..".
	//
	// A directory request serves its index.html, or answers 404 — see
	// StaticDirectoryListing. None of this makes an unsafe directory safe: it is
	// still the operator's call which directory is published.
	StaticDir string

	// StaticPrefix is the URL path prefix under which StaticDir is served.
	// Default: "/static". Unlike model routes it is mounted at the router root,
	// NOT under PathPrefix. Normalised like PathPrefix; a prefix containing a
	// chi routing character ({, } or *) is refused at startup, since the mount
	// serves a literal path and takes no URL parameters.
	//
	// Setting it to PathPrefix is refused at startup: the file server would take
	// over that whole subtree and every API route under it would answer 404. A
	// prefix nested inside PathPrefix, or at the root, is fine.
	StaticPrefix string

	// StaticDisabled turns off static file serving even when StaticDir is set.
	// It exists so an app that configures StaticDir unconditionally can still
	// flip serving off from an env var or flag without clearing the field.
	StaticDisabled bool

	// StaticDirectoryListing serves a listing for a static directory that has no
	// index.html. Default: false, which answers 404.
	//
	// Off by default because a listing is an information leak wherever it is not
	// deliberate: it names every file in the directory, including ones nothing
	// links to. This used to be on — Go's http.FileServer lists by default — so a
	// directory added later, or one whose index.html was renamed, began
	// publishing its own contents with nothing said about it.
	//
	// Dot-prefixed entries are omitted from a listing and refused on request
	// either way; see StaticDir.
	StaticDirectoryListing bool

	// MaxConcurrentExports caps how many export requests may run at once across
	// the whole server. 0 means DefaultMaxConcurrentExports (4); a negative value
	// removes the limit.
	//
	// An export holds its entire result set in memory — up to the model's
	// MaxExportRows (default 100,000) records — for as long as it takes to write
	// the body to the client. MaxExportRows bounds the row count of one export
	// but not how wide a row is, nor how many exports run together, so a handful
	// of concurrent exports of a wide model is enough to exhaust the heap. This
	// bounds the product: peak export memory is at most this many result sets.
	//
	// A request arriving when every slot is taken is rejected immediately with
	// 503 EXPORT_BUSY and a Retry-After header rather than queued, so it fails
	// fast instead of adding to the pile. The limit is server-wide, not
	// per-model: the heap it protects is shared.
	//
	// The slot is taken before the pipeline runs, so it is held across the DB
	// read and the write — the whole window the rows are live — and released
	// when the request returns.
	MaxConcurrentExports int

	// MaxConcurrentRequests caps how many requests may be in flight at once
	// across the whole server. Requests beyond it are answered 503 SERVER_BUSY
	// with a Retry-After rather than queued. 0, the default, means no limit.
	//
	// Without it the database pool is the de facto concurrency limit, and it is
	// one that fails by queueing: a burst is not refused, it waits for a
	// connection while holding a goroutine, a parsed body and a context, until
	// QueryTimeout fires. Latency then climbs for every request instead of
	// being paid by the ones that are shed. Size it against the pool rather
	// than the traffic — a value far above MaxOpenConns only moves the queue.
	//
	// The probe endpoints are exempt. Shedding one tells an orchestrator the
	// process is dead or unfit for traffic when it is only busy, so the pod is
	// restarted or drained — and since replicas saturate together, all of them
	// are. Use Probes.Middleware to bound a probe deliberately.
	//
	// Off by default because the right value depends on the pool and the
	// hardware, and a wrong one refuses traffic the server could have served.
	// Server.ValidateProduction requires a positive value.
	MaxConcurrentRequests int

	// TrustProxyHeaders controls whether the client IP is derived from the
	// X-Forwarded-For / X-Real-IP request headers.
	// It is OFF by default: RemoteAddr stays the real TCP peer, so a client
	// cannot forge its own address.
	//
	// Every IP-keyed feature reads the resolved RemoteAddr — per-IP rate limiting
	// (db.RateLimit / db.RateLimitAction), idempotency scoping, and read-audit
	// records. With this flag off they key on the direct peer; with it on they
	// key on the forwarded client IP.
	//
	// Enable it ONLY when the server sits behind a trusted reverse proxy or load
	// balancer that (a) sets X-Forwarded-For to the real client and (b) strips any
	// inbound X-Forwarded-For and X-Real-IP values sent by the client. Turning it on
	// while directly internet-facing lets an attacker spoof its address, defeating
	// per-IP rate limits and poisoning audit logs (SEC-5).
	//
	// Prefer TrustedProxies, which enforces (b) for you instead of requiring the
	// proxy to be configured for it. This flag on its own trusts the leftmost
	// X-Forwarded-For entry from any peer, and that entry is the one a client
	// controls; it is kept for compatibility and warned about at startup.
	TrustProxyHeaders bool

	// TrustedProxies lists the reverse proxies whose forwarding headers may be
	// believed, as CIDRs or bare IP addresses:
	//
	//	TrustedProxies: []string{"10.0.0.0/8", "192.168.1.5"}
	//
	// A non-empty list turns proxy-header resolution on by itself —
	// TrustProxyHeaders is not also required, so an allowlist can never be
	// configured and silently ignored.
	//
	// It closes the hole TrustProxyHeaders leaves open on its own. Headers are
	// honoured only when the TCP peer is one of these proxies, so a client
	// connecting directly cannot forge its address at all. When it is, the
	// X-Forwarded-For chain is walked right-to-left past the hops named here and
	// the first address no trusted proxy vouched for is taken as the client.
	// Direction is the whole point: a proxy appends the address it saw, so the
	// rightmost entries come from infrastructure and the leftmost is whatever the
	// original client chose to send.
	//
	// A malformed entry anywhere in the chain fails the request closed — it keeps
	// its TCP peer as the client address — rather than being skipped over, which
	// would let a client push the walk back onto its own forgery.
	//
	// An entry that does not parse is a startup error: a typo in a security
	// allowlist would otherwise narrow what is trusted and fail open on exactly
	// the requests it was written to cover.
	TrustedProxies []string

	// ServiceName identifies this service in logs, audit records, and outgoing
	// requests. When set:
	//   - every framework log line gains a "service" attribute,
	//   - every audit record's ServiceName field is populated,
	//   - the X-Service-Name response header is set on every response.
	// When empty (the default) none of the above happens — zero behavioural
	// change for callers that don't configure it.
	ServiceName string

	// DB is the database adapter to use. Required before calling Start().
	DB DBAdapter

	// DisableAutoMigrate turns off the schema creation/migration that Start()
	// runs as a side effect of booting. Migration runs by default; set this to
	// true to skip it (e.g. when migrations are managed out of band). Replaces
	// the old AutoMigrate bool, whose zero value (false) could not honour the
	// documented "default on".
	//
	// It does not affect MigrateOnly, which is the explicit call: a deployment
	// sets this flag on every replica and still migrates from a single
	// init-container process. Server.ValidateProduction requires it.
	DisableAutoMigrate bool

	// ShutdownTimeout is the maximum duration Start() waits for in-flight
	// requests to complete after a shutdown signal is received before forcing
	// connections closed. Default: 30s.
	//
	// Set a shorter value for fast-cycling environments (e.g. tests, lambdas),
	// and a longer value when requests may take several seconds (e.g. bulk
	// imports, large file uploads).
	ShutdownTimeout time.Duration

	// ReadHeaderTimeout bounds how long a connection may take to send its request
	// headers. Default: 10s. This is the slowloris defence: without it a client
	// can hold a connection open indefinitely by dribbling one header byte at a
	// time, and enough such connections exhaust the server's file descriptors
	// without a single request ever reaching the pipeline.
	//
	// Set a negative value to disable (net/http's unbounded default). Only do that
	// behind a proxy that already bounds header reads.
	ReadHeaderTimeout time.Duration

	// IdleTimeout bounds how long a keep-alive connection may sit idle between
	// requests before the server closes it. Default: 120s. Set a negative value to
	// disable, in which case idle connections are bounded by ReadTimeout instead
	// (and if that is unset too, they are never closed).
	IdleTimeout time.Duration

	// ReadTimeout bounds the time taken to read an entire request, headers and
	// body. Zero (the default) means unbounded: a deadline here caps how long a
	// client may take to upload, so a large file over a slow link is cut off
	// mid-transfer. Set it when you know your request sizes; the header phase is
	// covered by ReadHeaderTimeout regardless.
	ReadTimeout time.Duration

	// BodyReadTimeout bounds how long the server waits for the *next* chunk of a
	// request body, refreshed on every read. Default: 30s; set a negative value
	// to disable.
	//
	// This is the body-phase counterpart to ReadHeaderTimeout, and it exists
	// because neither of the other bounds covers that phase: ReadHeaderTimeout
	// ends once the headers are in, and the body size cap bounds bytes rather
	// than time. Without it a client could announce a Content-Length well inside
	// the limit and then simply stop sending, holding a connection, a goroutine
	// and a file descriptor for as long as it liked.
	//
	// It is an idle bound rather than a whole-request one, which is what makes it
	// safe to switch on by default where ReadTimeout is not: a slow upload that
	// keeps making progress refreshes the deadline and is never cut off. The
	// semantics are nginx's client_body_timeout.
	//
	// The bound stands from the moment the request arrives rather than from the
	// first read, so it also covers a body no handler ever touches: net/http
	// drains an unread body so the connection can be reused, and that drain is
	// one more read from the same client. It is cleared once the body reaches
	// EOF, so a handler that consumes it and then streams is unaffected.
	//
	// It is ignored when ReadTimeout is set, since that is a stricter bound the
	// caller chose deliberately.
	//
	// What it does not stop is a client that dribbles a byte just inside the
	// timeout forever; bounding total upload time means ReadTimeout, with the
	// upload trade-off described there.
	BodyReadTimeout time.Duration

	// WriteTimeout bounds the time taken to write a response. Zero (the default)
	// means unbounded, deliberately: the deadline covers the whole response, so
	// any value at all would sever a long-lived stream — realtime.SSEHandler,
	// a large download — at that mark. Set it only on a server with no streaming
	// endpoints.
	WriteTimeout time.Duration

	// Logger is the slog.Logger used for all framework-level log output:
	// server lifecycle messages (startup, shutdown, migration), per-request
	// logs emitted via ServerContext.Logger(), and DB adapter messages such as
	// AutoMigrate column-drift warnings.
	//
	// When nil, slog.Default() is used, which writes plain-text lines to
	// stderr. Set an explicit logger to route output to a JSON handler, a
	// remote aggregator, or a test capture handler.
	Logger *slog.Logger

	// PanicLogger is the slog.Logger used by the panic recovery middleware.
	// Every unhandled panic is logged at ERROR level with structured fields:
	// method, path, request_id, panic value, and full stack trace.
	//
	// When nil, Logger is used (falling back to slog.Default() if Logger is
	// also nil). Set PanicLogger explicitly only when panics must be routed
	// to a different sink than the rest of the framework logs.
	PanicLogger *slog.Logger

	// OnBackgroundPanic is called after a panic on a framework-owned background
	// goroutine — a ctx.GoBackground task or a Server.Go loop — has been
	// recovered and logged. It receives the recovered value and the stack trace
	// captured at the top of the unwind.
	//
	// Recovering those panics keeps one bad task from killing the process, but
	// that trades a loud crash for silent degradation: a Server.Go loop that
	// panics is gone until the next restart while the process keeps serving
	// HTTP. This hook is how an application notices — alert, increment a
	// metric, or exit deliberately so an orchestrator restarts a half-dead
	// process:
	//
	//	cfg.OnBackgroundPanic = func(rec any, stack []byte) {
	//	    metrics.Inc("background_panic")
	//	    os.Exit(1) // let the orchestrator restart us
	//	}
	//
	// It runs on the panicking goroutine, so it must not block or panic itself;
	// a panic here is not recovered again. When nil (the default) the panic is
	// only logged through PanicLogger. It is not called for a ctx.GoBackground
	// on a ServerContext synthesised without server wiring (NewBackground),
	// which has no Config to consult.
	OnBackgroundPanic func(recovered any, stack []byte)

	// Trace configures pipeline tracing for debug purposes.
	// Set Trace.Enabled to true to activate all standard trace output (step
	// enter/exit, timings, and abort call sites). Individual sub-flags allow
	// finer control — see PipelineTrace for details.
	//
	// All trace output is emitted at DEBUG level through Config.Logger, so it
	// is invisible unless the logger's handler accepts DEBUG records.
	Trace PipelineTrace

	// Strict promotes startup warnings that describe a defensible-but-suspect
	// configuration into hard startup failures.
	//
	// It does NOT gate configuration that is unambiguously a mistake: a
	// misplaced ModelConfig, an invalid mfx:"scheduled" tag, a relation on a
	// field with no "ID" suffix, and a middleware registered on a step its
	// operations never reach all fail without it. Those silently dropped what
	// the author asked for, and a fix nobody opts into is not a fix.
	//
	// What it does gate is the handful of warnings that describe something a
	// reasonable application might mean:
	//
	//   - a mfx:"relation" whose target model is not registered (it may simply
	//     be a plain foreign id that wants no relation tag),
	//   - the standalone /files endpoints mounted with neither auth middleware
	//     nor an explicit FilesConfig.AllowPublic declaration,
	//   - a Config.StaticDir that does not exist (a missing asset directory
	//     should not take down a working API, and by default it does not).
	//
	// Turn it on in CI and staging, where a boot failure costs a re-run rather
	// than an outage. Every problem found is reported in one message, so one
	// pass finds all of them.
	//
	// Default: false.
	Strict bool

	// QueryTimeout is the maximum duration allowed for a single request's
	// database operations. When non-zero a context.WithTimeout deadline is
	// attached to ServerContext.Ctx before the pipeline runs, so every DB adapter
	// call made during the request — including calls from middleware — inherits
	// the same deadline.
	//
	// If a query exceeds this deadline the DB step returns HTTP 504 with error
	// code "TIMEOUT" instead of the usual 500.
	//
	// Zero (the default) means no per-request timeout is applied; ctx.Ctx
	// carries the HTTP request context as-is, which has no deadline unless the
	// client disconnects.
	//
	// Typical values:
	//   5s  — tight APIs where every response must be fast
	//   30s — general OLTP; catches runaway queries without affecting normal use
	//   0   — no timeout (legacy / migration path)
	QueryTimeout time.Duration

	// HealthCheckDB controls whether GET /health pings the database.
	//
	// When false (the default) the endpoint always returns {"status":"ok"} with
	// HTTP 200 — matching the previous behaviour and suitable for liveness
	// probes that only need to know the process is alive.
	//
	// When true the handler calls db.Ping() with a HealthTimeout deadline:
	//   - On success: HTTP 200  {"status":"ok",      "db":"ok"}
	//   - On failure: HTTP 503  {"status":"degraded","db":"error","error":"..."}
	//
	// This flag governs /health alone. Prefer the split probes — GET
	// {prefix}/live for liveness and GET {prefix}/ready for readiness — which
	// have fixed meanings and do not read this field. One endpoint whose
	// meaning changes with configuration is what the split exists to end: point
	// a liveness probe at it with the flag on, and an unreachable database
	// restarts a perfectly healthy process.
	HealthCheckDB bool

	// ReadinessChecks are the application's own dependency probes, reported by
	// GET {prefix}/ready alongside the framework's database check. They run
	// concurrently on every readiness request under one HealthTimeout budget.
	//
	// Leave it empty when the database is the only dependency that decides
	// whether this process can serve traffic. See ReadinessCheck.
	ReadinessChecks []ReadinessCheck

	// Probes gates or unmounts the probe endpoints. Its zero value mounts
	// {prefix}/live, {prefix}/ready and {prefix}/health publicly — the probes
	// bypass Pipeline.Auth by design, and this is the only lever scoped to them
	// alone. See ProbesConfig.
	Probes ProbesConfig

	// DBWriteURL is the DSN/connection-string for the primary (write) database.
	// Not used by the framework directly — set Config.DB with the adapter you
	// open from this URL. Populated by ConfigFromEnv.
	DBWriteURL string

	// DBReadURL is the DSN/connection-string for the read replica. Pass an empty
	// string to route reads to the write primary. Populated by ConfigFromEnv.
	DBReadURL string

	FilesConfig FilesConfig

	// KeyProvider is the encryption key provider for mfx:"encrypted" fields.
	// When nil, any attempt to create or update a record with encrypted fields
	// will be rejected with HTTP 500 ENCRYPTION_NOT_CONFIGURED.
	// Reads of already-encrypted values return the raw stored ciphertext string.
	//
	// Use pkg/encryption.EnvKeyProvider for keys in environment variables, or
	// pkg/encryption.VaultKeyProvider for HashiCorp Vault Transit.
	KeyProvider KeyProvider

	// HealthTimeout is the budget the dependency checks share: the database ping
	// on GET {prefix}/ready and on /health when HealthCheckDB is true, plus
	// every ReadinessChecks entry. Default: 3s.
	//
	// Unlike the connection timeouts there is no "disable" spelling: a negative
	// value is refused at startup rather than read as unbounded. The budget is
	// what stops an unauthenticated probe from holding a dependency check open.
	//
	// Choose a value smaller than your probe's timeoutSeconds so the handler
	// can return a clean 503 before the probe itself times out:
	//
	//   readinessProbe:
	//     httpGet:
	//       path: /api/ready
	//     timeoutSeconds: 5        # probe timeout
	//   # → set HealthTimeout to 3s so 503 arrives before 5s probe timeout
	HealthTimeout time.Duration

	// OnStart is a lightweight lifecycle hook run once during Start or
	// StartServices. In the normal Start path it runs after migration and
	// DB-ready but before the HTTP listener opens — the same slot as
	// Service.Start, and ahead of any registered services. A non-nil error
	// aborts boot. The ctx is cancelled when shutdown begins.
	//
	// Use it for callers that want a start hook without defining a Service type;
	// for components that also need an ordered Stop, register a Service instead.
	OnStart func(ctx context.Context) error

	// OnShutdown is the symmetric hook run once during graceful shutdown, after
	// the HTTP listener has drained and all services have stopped. The ctx is a
	// fresh deadline context bounded by ShutdownTimeout. A returned error is
	// logged but does not change the shutdown outcome.
	OnShutdown func(ctx context.Context) error
}

// PipelineTrace controls per-request debug tracing through the middleware pipeline.
// All output is at DEBUG level; set Config.Logger to a handler that accepts
// DEBUG records to see it.
type PipelineTrace struct {
	// Enabled is a shorthand for the three standard flags — Steps, Timings and
	// Aborts — and turns them on unless one of those three is already set, in
	// which case the caller is choosing precisely and the shorthand stays out of
	// the way.
	//
	// Bodies and Skips are NOT among them, and setting one does not suppress the
	// expansion: they are additive opt-ins, high-volume or capable of exposing
	// request data, so asking for one cannot be read as declining the rest.
	Enabled bool

	// Steps logs an "enter" record before each named middleware runs and an
	// "exit" record after it returns, with step name and middleware name.
	Steps bool

	// Timings adds an elapsed duration to each "exit" record. Requires Steps.
	Timings bool

	// Aborts logs when ctx.Abort() is called: the HTTP status, error code, and
	// the source file:line of the Abort call site inside the middleware.
	Aborts bool

	// Bodies logs the field names present in ctx.ParsedBody after the Deserialize
	// step. WARNING: may expose sensitive fields (passwords, tokens). Disabled by
	// Enabled; must be set explicitly.
	Bodies bool

	// Skips logs when a registered middleware is skipped because its ForModel or
	// ForOperation filter did not match the current request.
	Skips bool
}

// standardSet reports whether any flag Enabled expands into is already set.
//
// ADDING A SUB-FLAG: decide which of the two methods below it belongs to. If
// Enabled should turn it on, name it here; if it is an additive opt-in like
// Bodies and Skips, name it only in anySet. Both lists used to be written out at
// their call sites — three flags in ApplyDefaults, five in traceConfig — so a new
// field meant remembering two conditions in two places, and forgetting either
// failed silently: a flag that never activates tracing, or a shorthand that
// quietly stops expanding (audit 11D.5).
func (t *PipelineTrace) standardSet() bool {
	return t.Steps || t.Timings || t.Aborts
}

// anySet reports whether any flag at all is set — i.e. whether tracing does
// anything. Enabled is excluded deliberately: it is shorthand, expanded into the
// standard three by ApplyDefaults, and on its own it selects no output.
func (t *PipelineTrace) anySet() bool {
	return t.standardSet() || t.Bodies || t.Skips
}

func (c *Config) ApplyDefaults() {
	if c.Port == 0 {
		c.Port = 8080
	}
	if c.PathPrefix == "" {
		c.PathPrefix = "/api"
	}
	c.PathPrefix = normalisePrefix(c.PathPrefix)
	c.QueryLimits = resolveQueryLimits(defaultQueryLimits, c.QueryLimits)
	if c.StaticPrefix == "" {
		c.StaticPrefix = "/static"
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = 30 * time.Second
	}
	// A framework that owns the http.Server owes it defensive read deadlines:
	// net/http sets none, so an unconfigured server answers slowloris by holding
	// the connection open forever. ReadTimeout/WriteTimeout stay unset — see their
	// docs; they cut off uploads and streams, so they are the caller's call.
	if c.ReadHeaderTimeout == 0 {
		c.ReadHeaderTimeout = 10 * time.Second
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = 120 * time.Second
	}
	// Safe to default because it bounds silence, not the upload: every read that
	// makes progress pushes it out again.
	if c.BodyReadTimeout == 0 {
		c.BodyReadTimeout = 30 * time.Second
	}
	// PanicLogger falls back to Logger so callers only need to set one field.
	if c.PanicLogger == nil {
		c.PanicLogger = c.Logger // PanicRecoverer accepts nil and uses slog.Default()
	}
	// Expand Trace.Enabled into the standard sub-flags when none is set explicitly.
	if c.Trace.Enabled && !c.Trace.standardSet() {
		c.Trace.Steps = true
		c.Trace.Timings = true
		c.Trace.Aborts = true
	}
	// Unconditional: /ready always checks its dependencies, so this budget is
	// always in use. It used to default only alongside HealthCheckDB, which
	// would leave readiness pinging an unreachable database unbounded.
	if c.HealthTimeout == 0 {
		c.HealthTimeout = 3 * time.Second
	}
	// An export holds its whole result set in memory, so concurrency multiplies
	// the largest allocation the server makes. Unlike QueryTimeout below, this
	// defaults rather than staying off: there is no configuration in which an
	// unbounded number of them is what the caller wanted, and the ceiling is
	// high enough not to be felt. Negative means unlimited.
	if c.MaxConcurrentExports == 0 {
		c.MaxConcurrentExports = DefaultMaxConcurrentExports
	}
	// QueryTimeout intentionally has no default — zero means disabled.
	// Users opt in explicitly so a misconfigured timeout does not silently
	// break long-running imports or migrations.
}

// logger returns the configured Logger, or slog.Default() when nil.
func (c *Config) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// traceConfig returns a pointer to the active PipelineTrace when any flag is
// set, or nil when all flags are false. The nil check in hot paths avoids any
// overhead when tracing is disabled.
func (c *Config) traceConfig() *PipelineTrace {
	tr := &c.Trace
	if !tr.anySet() {
		return nil
	}
	return tr
}
