package maniflex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// DriverType distinguishes SQL dialects used by DBAdapter implementations.
type DriverType int

const (
	Postgres DriverType = iota
	SQLite
)

// SQLTyper is implemented by Go types that need a driver-specific SQL column
// type instead of the default mapping in goTypeToSQL. The adapter calls
// SQLType before its built-in type switch, so any type implementing this
// interface controls its own schema column definition.
//
//	type Amount struct { ... }
//	func (Amount) SQLType(driver maniflex.DriverType) string {
//	    if driver == maniflex.Postgres { return "NUMERIC(19,4)" }
//	    return "TEXT"
//	}
type SQLTyper interface {
	SQLType(driver DriverType) string
}

// ErrNotFound is returned by adapter methods when a requested record does not exist.
var ErrNotFound = errors.New("record not found")

// ConstraintKind classifies a database constraint violation so the DB step can
// map it to the right HTTP status: unique / foreign-key → 409 Conflict, and
// not-null → 422 Validation. The zero value ("") is treated as a generic
// conflict, preserving the original behaviour for normalisers that don't set it.
type ConstraintKind string

const (
	ConstraintUnique     ConstraintKind = "unique"
	ConstraintForeignKey ConstraintKind = "foreign_key"
	ConstraintNotNull    ConstraintKind = "not_null"
)

// ErrConstraint is returned by adapter methods when a database constraint is
// violated. It is driver-neutral: SQLite "UNIQUE constraint failed:
// table.column" / "NOT NULL constraint failed: table.column" and Postgres error
// codes (23505, 23502, 23503) are normalised into this type before being
// returned to the DB step, which converts it to a 409 Conflict (unique/FK) or a
// 422 Validation error (not-null).
type ErrConstraint struct {
	// Kind classifies the violation (unique, foreign_key, not_null). Empty for
	// normalisers that predate the field; treated as a generic conflict.
	Kind ConstraintKind
	// Table is the DB table name where the violation occurred.
	Table string
	// Column is the column name that was violated, if the driver exposes it.
	// May be empty for drivers that do not provide column-level detail.
	//
	// For a composite constraint this is the first column only. Prefer Columns,
	// which names all of them; Column is kept because it predates it.
	Column string

	// Columns names every column the violated constraint covers, in the order
	// the driver reported them. A composite UNIQUE(phone_number, owner_id)
	// yields both, because neither column is in violation on its own and
	// reporting one of them blames the wrong field (audit 11D.1).
	//
	// Single-column constraints yield one entry, equal to Column. Empty for
	// drivers or violation kinds that expose no column detail.
	Columns []string
	// Detail is the raw driver error message, for logging context.
	Detail string
}

func (e *ErrConstraint) Error() string {
	if e.Column != "" {
		return fmt.Sprintf("constraint violation on %s.%s: %s", e.Table, e.Column, e.Detail)
	}
	return fmt.Sprintf("constraint violation on %s: %s", e.Table, e.Detail)
}

// Row is the sanctioned shape for schemaless query results — raw SQL,
// aggregates, and recursive queries, whose columns aren't a registered model.
// It is an alias for map[string]any, so existing code keeps compiling; the named
// type documents intent and gives the dynamic escape hatch a single home as the
// typed-models migration removes ad-hoc maps elsewhere.
type Row = map[string]any

// ListResult is returned by DBAdapter.FindMany.
//
// As of the typed-models migration (Phase 3) Items holds the type-erased record
// carriers: each element is a *T for the queried model's GoType. The pipeline
// bridges them to maps during the transition; Phase 4 consumes them directly.
type ListResult struct {
	Items []any
	Total int64
	Query *QueryParams

	// HasMore reports whether a row exists past this page. It is read only for
	// a page whose Query declined the count (?count=false), where it takes the
	// place of total and pages in the response meta. Total is -1 on those pages.
	HasMore bool
}

// normalizeQuery fills in the pagination values the list response needs and
// returns the result. The default DB step always sets Query, but a Replace
// middleware building a ListResult by hand naturally sets only Items and Total —
// and an absent Query nil-dereferenced while a zero Limit was an integer
// divide-by-zero in the page count, panicking the Response step on every list
// request (BUG-13).
func (lr *ListResult) normalizeQuery() *QueryParams {
	if lr.Query == nil {
		lr.Query = &QueryParams{}
	}
	if lr.Query.Limit <= 0 {
		lr.Query.Limit = defaultLimit
	}
	if lr.Query.Page <= 0 {
		lr.Query.Page = 1
	}
	return lr.Query
}

// TxOptions mirrors sql.TxOptions so callers do not need to import database/sql.
type TxOptions = sql.TxOptions

// Tx is a transaction handle. It exposes the same write operations as
// DBAdapter so middleware can use it identically to the adapter itself.
//
// Obtain one via ctx.BeginTx() and store it on ctx.Tx:
//
//	tx, err := ctx.BeginTx(ctx.Ctx, nil)
//	if err != nil { ... }
//	ctx.Tx = tx
//	defer tx.Rollback() // no-op after Commit
//
// The default DB step routes through ctx.Tx when it is non-nil, so all
// Create / Update / Delete calls within the same request will use the transaction.
type Tx interface {
	// The same CRUD methods as DBAdapter, used when routing through a transaction.
	// Typed-models contract (Phase 3): the returned any is always a *T for
	// model.GoType; record passed to Create/Update is likewise a *T.
	FindByID(ctx context.Context, model *ModelMeta, id string, q *QueryParams) (any, error)
	FindMany(ctx context.Context, model *ModelMeta, q *QueryParams) ([]any, int64, error)
	Create(ctx context.Context, model *ModelMeta, record any) (any, error)
	Update(ctx context.Context, model *ModelMeta, id string, record any, present map[string]struct{}) (any, error)
	Delete(ctx context.Context, model *ModelMeta, id string) error

	// FindByIDForUpdate fetches the record and acquires a pessimistic row-level
	// lock held until the transaction commits or rolls back.
	// Postgres: appends FOR UPDATE to the SELECT.
	// SQLite: behaves identically to FindByID — the lock is at the transaction
	// level, taken at BEGIN (the sqlite adapter opens write connections with
	// _txlock=immediate).
	FindByIDForUpdate(ctx context.Context, model *ModelMeta, id string) (any, error)

	// Commit finalises the transaction. Returns an error if the commit fails.
	Commit() error

	// Rollback aborts the transaction. Returns nil if the transaction has
	// already been committed (safe to defer unconditionally).
	Rollback() error
}

type RawResult interface {
	// When `Raw` called without select (as Exec), otherwise returns (nil, nil)
	LastInsertId() (*int64, error)
	// When `Raw` called without select (as Exec), otherwise returns (nil, nil)
	RowsAffected() (*int64, error)
	// Result of query if `Raw` called with select, otherwise returns (nil, nil)
	Rows() (*sql.Rows, error)
}

// rawableT is an optional interface satisfied by transaction implementations
// that support arbitrary SQL. Checked at runtime in ServerContext.RawQuery and
// ServerContext.RawExec to route raw statements through an active transaction.
// The unexported name keeps it out of the public API so the Tx interface
// contract remains stable.
type rawableT interface {
	RawQueryContext(ctx context.Context, query string, args ...any) ([]map[string]any, error)
	RawExecContext(ctx context.Context, query string, args ...any) (int64, error)
}

// Restorer is an optional extension a DBAdapter (and its Tx) may implement to
// clear a soft-delete marker, powering Config.RestoreEnabled's
// POST /:model/{id}/restore.
//
// It is separate from DBAdapter so that adding it is not a breaking change for
// third-party adapters: one that does not implement it simply answers 501 on
// the restore route, and everything else is unaffected. The bundled SQLite and
// Postgres adapters implement it via db/sqlcore.
//
// It cannot be expressed through Update. Every read and update path applies the
// adapter's soft-delete condition unconditionally, so a soft-deleted row is
// invisible to FindByID and unreachable by Update — the restore has to be its
// own statement, exactly as the delete already is.
type Restorer interface {
	// Restore clears the soft-delete marker on the row with the given id and
	// returns the restored record.
	//
	// q carries the request's forced filters — the server-imposed scope from
	// db.Tenancy or db.ForceFilter — which must be applied to the statement, so
	// a caller cannot restore a row outside their scope by knowing its id. It is
	// nil when nothing is scoped. A client's own ?filter= is not included, in
	// keeping with how writes are scoped elsewhere.
	//
	// Return ErrNotFound when no row matches, including when the row exists but
	// is not deleted: restoring a live row is a no-op the caller should hear
	// about, mirroring the re-delete guard.
	//
	// The returned record is a typed *T, as FindByID returns.
	Restore(ctx context.Context, model *ModelMeta, id string, q *QueryParams) (any, error)
}

// ScopeChecker is an optional DBAdapter/Tx capability: it answers whether a row
// exists and satisfies a scope, counting soft-deleted rows as present.
//
// It exists for the history endpoint (audit MS-4), which authorises a request by
// the parent record. Every ordinary read applies the adapter's soft-delete
// condition unconditionally, so once a record is soft-deleted its history would
// become unreachable — including the delete entry, which is usually the one an
// audit is looking for. A soft-deleted row still exists and still carries its
// tenant and owner columns, so gating on it is exactly as sound as gating on a
// live one.
//
// It deliberately returns only a bool, never the row. A method that returned
// soft-deleted records would be a general bypass of the soft-delete condition,
// and would eventually be used as one; this one can authorise a request and
// nothing else.
//
// An adapter that does not implement it still works — the history endpoint falls
// back to a normal scoped read, and a deleted record's history 404s.
type ScopeChecker interface {
	// ExistsInScope reports whether a row with this id exists and satisfies
	// filters, including when the row is soft-deleted.
	//
	// filters carries the request's forced filters — the server-imposed scope
	// from db.Tenancy or db.ForceFilter — and is nil when nothing is scoped. A
	// client's own ?filter= is not included, as with every other scope check.
	ExistsInScope(ctx context.Context, model *ModelMeta, id string, filters []*FilterExpr) (bool, error)
}

// KeyRotationTx is an optional extension a DBAdapter's Tx may implement, so that
// RotateEncryptionKey can reach soft-deleted rows. Every ordinary read and update
// hides them, and a row left under the old key is unreadable once that key is gone.
//
// It is separate from Tx so that adding it does not break third-party adapters: on
// one without it, rotation returns an error for a soft-deletable model and works as
// before for any other. The bundled SQLite and Postgres adapters implement it.
//
// It is for key rotation only. No scope or soft-delete condition applies to what it
// returns, so never use it to answer a request.
type KeyRotationTx interface {
	// ListForRotation returns up to limit records (*T) in ascending id order,
	// starting strictly after afterID, or from the first when that is empty.
	// Soft-deleted rows are included.
	ListForRotation(ctx context.Context, model *ModelMeta, afterID string, limit int) ([]any, error)

	// FindByIDForRotation is FindByIDForUpdate, soft-deleted rows included.
	FindByIDForRotation(ctx context.Context, model *ModelMeta, id string) (any, error)

	// UpdateForRotation writes values, keyed by DB column, to the row whether or
	// not it is soft-deleted, and leaves the soft-delete marker as it is. It
	// returns ErrNotFound when there is no such row.
	UpdateForRotation(ctx context.Context, model *ModelMeta, id string, values map[string]any) error
}

// DBAdapter is the interface all database backends must implement.
// Methods receive a *ModelMeta describing the target model and a *QueryParams
// carrying pagination, filters, sorts, and relation includes.
//
// # Implementations must be comparable, and compare by identity
//
// The framework compares DBAdapter values with == and != to decide whether two
// models live on the same database. ModelConfig.Adapter makes that a real
// question: with per-model adapters in play, "same adapter" is what decides
// whether one transaction may span two models.
//
// Two consequences for an implementation:
//
//   - **Use a pointer receiver.** Return *MyAdapter, not MyAdapter. Two separately
//     constructed value-type adapters holding equal fields compare equal, so the
//     framework would treat two distinct databases as one and let a transaction
//     span them — a silent correctness bug, not an error.
//   - **Stay comparable.** Comparing interface values whose dynamic type is not
//     comparable — a struct containing a map, slice, or func field, used as a
//     value rather than a pointer — panics at run time. A pointer receiver
//     satisfies this too, since pointers are always comparable.
//
// Both are what every built-in adapter already does; this is written down
// because nothing in the type system enforces it, and getting it wrong fails at
// run time or not at all (audit 11D.8).
//
// The comparison sites, should the contract need revisiting: Batcher.For
// (batch.go) refuses a model that routes elsewhere, and ServerContext.getModel
// (context.go) drops ctx.Tx when the target model resolves to a different
// adapter than the request's.
type DBAdapter interface {
	// AutoMigrate creates or updates tables/collections for the given models.
	// Called once on Server.Start() unless Config.DisableAutoMigrate is set.
	AutoMigrate(ctx context.Context, reg RegistryAccessor) error

	// BeginTx starts a database transaction with the given options.
	// Pass nil opts for the default isolation level.
	// The returned Tx must be committed or rolled back by the caller.
	BeginTx(ctx context.Context, opts *TxOptions) (Tx, error)

	// Run arbitrary SQL
	Raw(ctx context.Context, query string, args ...any) RawResult

	// Typed-models contract (Phase 3): every method below speaks the
	// type-erased record carrier. The returned any is ALWAYS a *T for
	// model.GoType (or nil with a non-nil error); the record passed to
	// Create/Update is likewise a *T. FindMany returns a []any of *T.
	// The pipeline bridges these to map[string]any during the transition
	// (see MapExec / recordToMap); Phase 4 consumes *T directly.

	// FindByID returns the record (*T) matching id.
	// Includes listed in q.Includes are populated as nested objects.
	// Returns ErrNotFound when the record does not exist.
	FindByID(ctx context.Context, model *ModelMeta, id string, q *QueryParams) (any, error)

	// FindByIDForUpdate fetches the record (*T) and acquires a pessimistic
	// row-level lock. Postgres: appends FOR UPDATE; use inside a transaction so
	// the lock is held until commit/rollback. SQLite: behaves like FindByID —
	// the lock is acquired at the transaction level, at BEGIN IMMEDIATE.
	// Returns ErrNotFound when the record does not exist.
	FindByIDForUpdate(ctx context.Context, model *ModelMeta, id string) (any, error)

	// FindMany returns a page of records ([]any of *T) and the total count
	// before pagination.
	FindMany(ctx context.Context, model *ModelMeta, q *QueryParams) ([]any, int64, error)

	// Create inserts the record (*T). The adapter generates the ID if absent.
	// Returns the stored representation (*T) including generated fields.
	// Returns *ErrConstraint on unique/check violations.
	Create(ctx context.Context, model *ModelMeta, record any) (any, error)

	// Update applies a patch to the record identified by id. record is a *T
	// carrying the new values; present names the DB columns to write (PATCH
	// semantics) — only those (plus updated_at) are updated. Returns the updated
	// representation (*T). Returns ErrNotFound when absent, *ErrConstraint on
	// unique/check violations.
	Update(ctx context.Context, model *ModelMeta, id string, record any, present map[string]struct{}) (any, error)

	// Delete removes or soft-deletes the record identified by id.
	// Returns ErrNotFound when absent.
	Delete(ctx context.Context, model *ModelMeta, id string) error

	// Close releases any resources held by the adapter. The server never calls
	// it — the adapter belongs to whoever opened it, and shutting the server
	// down leaves the pool open for anything else sharing it.
	Close() error
}
