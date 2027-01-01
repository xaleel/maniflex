# Models & BaseModel

A _model_ is a Go struct registered with the server. From it, maniflex derives a
database table, the JSON request and response shapes, the set of REST routes,
and the validation applied to every write. This page covers what a struct must
contain to be a valid model, how it maps to a table, and the options available
at registration. Field-level tags are documented in
[Field Tags Reference](tags.md); relationships in [Relations](relations.md).

## Definition

A model is an ordinary struct that embeds `maniflex.BaseModel`:

```go
type Article struct {
    maniflex.BaseModel
    Title string `json:"title" mfx:"required,filterable,sortable"`
    Body  string `json:"body"  mfx:"required"`
}
```

Registration validates the struct and adds it to the registry:

```go
server.MustRegister(Article{})
```

`Register` returns an error; `MustRegister` panics on failure and is intended
for use in `main` or package initialisation. A struct is rejected at
registration if it is not a struct type or does not embed `BaseModel`.

Register every model before the first call to `Handler` or `Start`. That call
atomically seals the server's routes, specifications, and middleware pipeline.
A later `Register` returns `maniflex.ErrRegistrationClosed` without changing
the registry; `MustRegister` panics on the same error. Actions, rollups,
computed fields, realtime documentation, global search, storage, and pipeline
middleware share the same setup window.

Two embedding rules are enforced there as well:

- **Embed by value, never by pointer.** `*maniflex.BaseModel` — or any other
  pointer embed — is left nil by the record scanner, so every field access
  through it panics on the first request. It is refused at registration instead.
- **Two fields cannot map to the same column.** A field shadowing one of
  `BaseModel`'s columns produced two entries with the same DB name, and the
  framework then disagreed with itself about which was meant: lookups took the
  first, writes took the last. Rename one, or give it an explicit `db:"..."`.

## BaseModel

Every model must embed `maniflex.BaseModel`. It contributes three columns common to
all tables:

```go
type BaseModel struct {
    ID        string    `json:"id"         db:"id"         mfx:"readonly"`
    CreatedAt time.Time `json:"created_at" db:"created_at" mfx:"readonly"`
    UpdatedAt time.Time `json:"updated_at" db:"updated_at" mfx:"readonly"`
}
```

- **`ID`** — the primary key, a UUIDv4 string assigned by the framework on
  create. What that guarantees, and what it rules out, is the
  [Record Identity](identity.md) contract.
- **`CreatedAt`** — set once, when the row is created.
- **`UpdatedAt`** — refreshed on every update.

All three are managed by the framework and all three are `readonly`: values
supplied for them in a request body are ignored rather than stored — including
`id`, so a client cannot choose the primary key. Because they are part of
`BaseModel`, they are never declared on individual models.

A struct that does not embed `BaseModel` — or otherwise lacks an `id` column —
fails registration.

### Querying the BaseModel columns

`readonly` is the *only* default. None of the three columns is filterable or
sortable unless the model says so — `filterable` and `sortable` widen a model's
public query surface, and that is a decision each model makes rather than
inherits.

`BaseModel` lives in the framework, so its struct tags are the one place you
cannot edit. `ModelConfig.BaseModelTags` is the knob instead:

```go
server.MustRegister(Post{}, maniflex.ModelConfig{
    BaseModelTags: map[string]string{
        "id":         "filterable,sortable",
        "created_at": "filterable,sortable,index",
    },
})
```

Keys are DB column names; values use the same comma-separated syntax as an `mfx`
struct tag. Each column accepts only the options meaningful for it:

| Column       | Accepts                                     |
| ------------ | ------------------------------------------- |
| `id`         | `filterable`, `sortable`                     |
| `created_at` | `filterable`, `sortable`, `index`, `hidden` |
| `updated_at` | `filterable`, `sortable`, `index`, `hidden` |

Anything else is a registration error. `index` is not offered on `id` because
`id` is the primary key and already indexed, so the option would only add a
redundant duplicate.

Options are **unioned onto** `readonly`, never replacing it. There is no way to
make `created_at` client-writable through this — a form that let `readonly` fall
off by omission would turn a typo into a silently writable timestamp.

Without the opt-in, `?sort=created_at:desc` and `?filter=created_at:gte:...`
return `400`, and the error names `BaseModelTags` as the fix.

> **Keyset pagination.** `cursor_field:created_at` requires `created_at` to be
> sortable, and does not grant it implicitly — so a model using it needs the
> matching `BaseModelTags` entry too. Registration fails with an explanatory
> error if you write one half without the other.

## Field mapping

Each exported field of a model maps to a database column. Three struct tags
control the mapping:

| Tag        | Purpose                                                           |
| ---------- | ----------------------------------------------------------------- |
| `json`     | the field's name in request and response bodies                   |
| `db`       | the column name; defaults to the snake_case field name if omitted |
| `maniflex` | field behaviour — validation, filterability, and so on            |

A minimal field needs only a `json` tag; `db` is derived and `mfx` is optional.
The `mfx` tag is the largest of the three and has its own reference in
[Field Tags Reference](tags.md). Fields that name a related model — for example
a `UserID` foreign key — are interpreted as relations; see
[Relations](relations.md).

### Nullability is the Go type

A **pointer** field gets a `NULL` column; everything else gets `NOT NULL`. No
tag controls this — the type is the whole declaration:

```go
type Note struct {
    maniflex.BaseModel
    Title string  `json:"title"`  // NOT NULL — cannot be null
    Body  *string `json:"body"`   // NULL     — may be null
}
```

That decides what a request may send. `{"body": null}` stores SQL `NULL`;
`{"title": null}` is refused with `422` naming the field, because the column has
no null to store:

```json
{
  "error": {
    "code": "VALIDATION_ERROR",
    "details": [{
      "field": "title",
      "message": "field \"title\" cannot be null; its type has no null value — send a value, omit the field, or make it a pointer to allow null"
    }]
  }
}
```

Three things are distinct and stay distinct: `null` (refused unless the field is
a pointer), `""` (a value, stored as written), and **omitting the key** (leaves
the stored value alone on a `PATCH`).

If you need to tell "empty" from "not set", make the field a pointer. A
non-pointer field genuinely cannot represent the difference — it reads back as
the zero value either way.

Note the corollary for anything reading the database directly: because every
non-pointer field is `NOT NULL`, `NOT NULL` says nothing about whether a value
is *required*, and the zero value rather than `NULL` is what "absent" means. If
you are writing a migration script, a reporting query, or another service
against a maniflex schema, read [Field Schema & Nullability](schema.md) first — that
distinction has cost real data.

## Table names

By default the table name is the struct name converted to snake_case and
pluralised:

| Struct     | Table        |
| ---------- | ------------ |
| `Article`  | `articles`   |
| `BlogPost` | `blog_posts` |
| `Category` | `categories` |
| `Analysis` | `analyses`   |
| `Matrix`   | `matrices`   |

A short list of Latin and Greek stems inflect classically — `analysis`, `basis`,
`axis`, `diagnosis`, `thesis` (and `hypothesis`), `datum`, `medium`, `matrix`,
`vertex`, `criterion`, `phenomenon` — including inside a compound name, so
`BloodAnalysis` becomes `blood_analyses`. Everything else takes the English
ending: `album` → `albums`, `complex` → `complexes`, and `index` → `indexes`,
since that is the plural the database world uses.

To use a different name, pass a `ModelConfig` with `TableName` set when
registering:

```go
server.MustRegister(
    Article{}, maniflex.ModelConfig{TableName: "articles"},
)
```

`TableName` is also how you pin an existing table whose generated name has
changed — see the v0.3.0 note in the changelog if you have a model named after
one of the stems above.

## Registration options

`ModelConfig` carries per-model options. All fields are optional; an omitted
`ModelConfig` applies the defaults described above.

| Field               | Purpose                                                                                                                  |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| `TableName`         | override the derived table name                                                                                          |
| `SoftDelete`        | opt the model into soft deletion — see [Soft Delete](soft-delete.md)                                                     |
| `Middleware`        | pipeline middleware scoped to this model, installed at registration — see [Writing Middleware](../the-request-pipeline/middleware.md)            |
| `Versioned`         | record field-change history in a sibling `{model}_history` table                                                         |
| `VersionedDiffOnly` | with `Versioned`, store only changed fields rather than full snapshots                                                   |
| `Indices`           | additional database indexes created during `AutoMigrate`                                                                 |
| `ExportEnabled`     | mount `GET /:model/export` (CSV / XLSX) — see [CSV / XLSX Export](../advanced-topics/export.md)                                    |
| `ExportRawCSV`      | write CSV cells exactly as stored, without [formula protection](../advanced-topics/export.md#formula-protection)                    |
| `MaxExportRows`     | row cap for the export endpoint; default 100,000                                                                         |
| `QueryLimits`       | override individual global query/aggregate complexity limits for this model; see [Configuration](../deployment/config.md#limits) |
| `AggregateEnabled`  | mount `GET /:model/aggregate?aggregate=<url-encoded JSON>` (grouped count/sum/avg/min/max) — see [Aggregations](../advanced-topics/raw-queries.md#auto-generated-aggregate-endpoint) |
| `OptimisticLock`    | enable `If-Match` / ETag concurrency control on PATCH and DELETE                                                         |
| `Adapter`           | route this model to a separate database adapter                                                                          |
| `Singleton`         | expose the model as a single-row resource (`GET` / `PATCH`, no id) — global, or [one row per tenant](#one-row-per-tenant) when scoped; see [Singleton models](#singleton-models-singleton) |
| `Headless`          | register the model fully but mount no REST routes, freeing its path for a custom action — see [Serving a model's own path from an action](../advanced-topics/actions.md#serving-a-models-own-path-from-an-action) |

### Optimistic locking (`OptimisticLock`)

When `OptimisticLock: true`, every PATCH and DELETE request that includes an
`If-Match` header is checked against the current record's ETag before the write
executes. A mismatch returns **412 Precondition Failed** (`PRECONDITION_FAILED`).
Requests without `If-Match` are unaffected — the flag opts in to enforcement,
not mandatory locking.

The ETag format is identical to the one emitted by `response.Cache` (MD5 of the
JSON response body), so clients can use the header from a preceding GET directly:

```go
server.MustRegister(Invoice{}, maniflex.ModelConfig{OptimisticLock: true})

server.Pipeline.Response.Register(
    response.Cache(response.CacheConfig{MaxAge: 300}),
    maniflex.ForModel("Invoice"),
    maniflex.ForOperation(maniflex.OpRead),
    maniflex.AtPosition(maniflex.After),
)
```

```
GET  /invoices/42          → 200  ETag: "d41d8cd9..."
PATCH /invoices/42         If-Match: "d41d8cd9..."  → 200
PATCH /invoices/42         If-Match: "stale"        → 412
PATCH /invoices/42         If-Match: *              → 200
PATCH /invoices/99         If-Match: *              → 404  (no such record)
```

`If-Match: *` is the RFC 9110 wildcard: it holds for any existing record, so it
means "overwrite whatever is there, but do not create it" rather than pinning a
particular version. It still takes the row lock, so it is safe to use on a
contended record — it just does not care which version it lands on.

The check and the write it guards run as a single transaction, with the record
held under a row lock (`SELECT … FOR UPDATE` on Postgres) from the ETag
comparison until the write commits. Two clients holding the same ETag therefore
cannot both succeed: the loser waits on the lock, then re-reads a record whose
ETag has moved on and gets its 412. When the request already runs inside a
transaction (`maniflex.WithTransaction`) the guard joins it and the lock is held
until that transaction commits; otherwise the DB step opens and commits one of
its own.

### Singleton models (`Singleton`)

Some resources are inherently single-row: an application config record, a set of
feature flags, the banner an admin edits and every client reads at launch. With
`Singleton: true` the model drops its collection and item routes and exposes just
two endpoints on the bare table path — no id in the URL:

```
GET   /:model   → read the one row
PATCH /:model   → update the one row
```

There is no `POST`, `DELETE`, or list endpoint; requesting them returns
**405 Method Not Allowed**, and there is no `/:model/:id` subtree.

The single backing row is provisioned lazily under the well-known
`maniflex.SingletonID` on first access, from each column's default. So the first
`GET` returns defaults before anything has been written, and `PATCH` always
targets an existing row — it behaves like an upsert:

```go
type AppConfig struct {
    maniflex.BaseModel
    MaintenanceMode bool   `json:"maintenance_mode" mfx:"default:false"`
    MinAppVersion   string `json:"min_app_version"  mfx:"default:1.0.0"`
    Banner          string `json:"banner"`
}

server.MustRegister(
    AppConfig{}, maniflex.ModelConfig{Singleton: true, TableName: "config"},
)
```

```
GET   /config                                  → 200  {"data":{"id":"singleton","maintenance_mode":false,"min_app_version":"1.0.0","banner":""}}
PATCH /config   {"maintenance_mode": true}     → 200  {"data":{"id":"singleton","maintenance_mode":true, ...}}
GET   /config                                  → 200  (reflects the update)
POST  /config                                  → 405
```

Because the row is auto-provisioned from column defaults, a singleton model may
not declare `mfx:"required"` fields — there would be no value to satisfy them on
first access. Such a model is rejected at registration. Give fields sensible
`mfx:"default:…"` values (or make them pointers) instead.

#### One row per tenant

The example above is one row for the whole application. The other common shape is
one row *per tenant* — a storefront, a profile, a per-org settings record — which
is near-universal in B2B SaaS.

You get it by scoping the model the same way you scope any other: register a
`db.Tenancy` or `db.ForceFilter` for it on the DB step. The singleton then
resolves and provisions **the caller's** row rather than a global one.

```go
type StoreSite struct {
    maniflex.BaseModel
    OwnerID string `json:"owner_id" db:"owner_id" mfx:"filterable,unique,default:"`
    Banner  string `json:"banner"                 mfx:"default:untitled"`
}

server.MustRegister(StoreSite{}, maniflex.ModelConfig{Singleton: true})

server.Pipeline.DB.Register(
    db.Tenancy("owner_id", func(ctx *maniflex.ServerContext) string {
        return ctx.Auth.Claims["owner_id"].(string)
    }),
    maniflex.ForModel("StoreSite"),
)
```

```
GET   /store_sites   (as owner A)   → 200  A's storefront, created on first access
GET   /store_sites   (as owner B)   → 200  B's storefront — a different row
PATCH /store_sites   (as owner A)   → 200  updates A's, never B's
```

There is no separate `SingletonScope` setting, because a bare column name cannot
say *where the value comes from* — whether it is `ctx.Auth.UserID`, a tenant
claim, or something else. The scoping middleware already answers that, so the
singleton reads its scope from the request's forced filters and there is exactly
one place to configure it.

The route shape is unchanged: still the bare table path, still no id, still no
`POST`/`DELETE`. Only *which* row it addresses changes.

A few consequences worth knowing:

- **A scoped row keeps an ordinary generated primary key.** `maniflex.SingletonID`
  names the global row only; one fixed id could not name one row per scope.
- **Give the scope column a unique index** (`mfx:"unique"`, above). Two concurrent
  first accesses would otherwise both provision a row; with the index, the loser
  collides and re-reads the winner's.
- **A request with no scope gets the global row.** If your resolver returns `nil`
  for an unauthenticated caller, that caller reads the `SingletonID` row.
  Scope-or-refuse is what `db.Tenancy` does (it answers `403` when it cannot
  determine the tenant); `db.ForceFilter` applies no filter instead.
- **The scope has to be one the framework can *write*, not merely read.** It is
  stamped onto the provisioned row, so it must be a plain equality — which is
  what `db.Tenancy` and `db.ForceFilter` build. A scope that names no single value
  (an `in` filter, or a `db.ForceFilterVia` whose value lives on another table)
  cannot provision a row and is refused rather than creating one its own author
  could not then read.

This replaces the previous workaround — `Headless` plus a hand-written action —
which cost 40–60 lines and, because [actions skip the Validate
step](../advanced-topics/actions.md#the-trimmed-pipeline), silently gave up every
`mfx` tag rule (`required`, `enum`, `min`/`max`, `immutable`) and the generated
OpenAPI schema along with them.

> **Upgrading:** a singleton that already has a global row and then gains a scope
> does not migrate that row — it has no scope column value, so it matches nobody
> and each tenant is provisioned a fresh one. Backfill or drop it deliberately.

### `ModelConfig` registration order

A `ModelConfig` is positioned immediately after the model it configures:

```go
server.MustRegister(
    User{},
    Article{}, maniflex.ModelConfig{Versioned: true},
    Comment{},
)
```

Here `User` and `Comment` use defaults; only `Article` is versioned.

Two argument shapes are **registration errors**, because there is no valid
reading of either and both used to silently discard the config you wrote:

- A `ModelConfig` at position 0 (no preceding model to attach to).
- Two `ModelConfig`s in a row (the second has no fresh model to bind to).

See [Strict mode](../reference/strict-mode.md) for the full set of
configuration problems caught at startup.

## Optional embeds

Beyond `BaseModel`, the framework provides embeds that add columns and switch on
behaviour when present:

| Embed                    | Adds                              | Effect                      |
| ------------------------ | --------------------------------- | --------------------------- |
| `maniflex.WithDeletedAt` | `deleted_at` (nullable timestamp) | timestamp-based soft delete |
| `maniflex.WithIsDeleted` | `is_deleted` (boolean)            | flag-based soft delete      |

Embedding one of these is equivalent to setting `SoftDelete` in `ModelConfig`.
The two approaches and their query semantics are covered in
[Soft Delete](soft-delete.md).

```go
type Article struct {
    maniflex.BaseModel
    maniflex.WithDeletedAt          // DELETE marks deleted_at instead of removing the row
    Title string `json:"title" mfx:"required"`
}
```

## Registration order

Models must be registered before the database adapter is opened. The adapter is
constructed from the registry — it reads the registered models to run
migrations and resolve relations — so the registry must be complete first:

```go
server.MustRegister(User{}, Article{}, Comment{})   // 1. populate the registry
db, err := sqlite.Open("./app.db", server.Registry()) // 2. build the adapter from it
server.SetDB(db)                                      // 3. inject the adapter
```

Registering a model after `SetDB` has no effect on an already-open adapter.

## Next

- **[Field Tags Reference](tags.md)** — every `mfx:` tag and its meaning.
- **[Relations](relations.md)** — foreign keys and slice fields.
- **[Soft Delete](soft-delete.md)** — `WithDeletedAt`, `WithIsDeleted`, and query behaviour.
