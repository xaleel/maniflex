# Scheduled Fields & the Runner

A `mfx:"scheduled"` tag on a `*time.Time` field declares a time-driven
transition: when the timestamp falls into the past, the framework applies
a configured action to the row. The mechanism is small but covers a
surprising number of real workflows — auto-publish, auto-archive,
soft-delete after expiry, scheduled status transitions.

This page covers both halves: the tag (declarative, per-model) and the
runner (the background goroutine that actually applies transitions).

## The tag

`mfx:"scheduled"` must appear on a `*time.Time` field (the pointer type
is required so "unset" is distinguishable from the zero time). The tag
takes one action and any number of qualifiers, separated by semicolons:

```go
type Post struct {
    maniflex.BaseModel
    maniflex.WithDeletedAt

    Title  string `json:"title"`
    Status string `json:"status" mfx:"required,enum:draft|published|archived,default:draft"`

    // Auto-publish: set status=published when publish_at falls in the past.
    PublishAt *time.Time `json:"publish_at" mfx:"scheduled;field=status;from=draft;to=published"`

    // Auto-archive: set status=archived once archive_at falls in the past
    // (no from= — applies regardless of current status).
    ArchiveAt *time.Time `json:"archive_at" mfx:"scheduled;field=status;to=archived"`

    // Auto-soft-delete: requires WithDeletedAt above.
    ExpiresAt *time.Time `json:"expires_at" mfx:"scheduled;soft-delete"`
}
```

### Actions

Exactly one action per scheduled field:

| Action | Effect when the timestamp passes |
|---|---|
| `soft-delete` | sets the soft-delete marker — requires `maniflex.WithDeletedAt` or `WithIsDeleted` |
| `hard-delete` | physically deletes the row, regardless of soft-delete config |
| `field=NAME;to=VALUE` | sets the named field to the value |

### Qualifiers

The `field=...;to=...` action accepts optional qualifiers:

| Qualifier | Effect |
|---|---|
| `from=VALUE` | apply only when the named field currently equals this value |
| `to=VALUE` | the value to assign (required for `field=...`) |

`from=` and `to=` are validated against the field's `enum` (if any) at
registration time — a typo aborts the boot, not the first sweep.

### Validation at registration

Every scheduled tag is resolved when `ScanModel` runs. Configurations
that don't make sense are reported and the field is dropped from the
runner's scope:

- Field type must be `*time.Time`.
- Exactly one of `soft-delete`, `hard-delete`, `field=` is required.
- `soft-delete` requires the model to be soft-deletable.
- `field=` requires a `to=` and references an existing column.
- `from=` / `to=` must be members of the target field's `enum`, if it
  has one.

A scheduled column automatically gets an `IndexSpec` added to the model
so the runner can locate due rows without a full scan.

## The runner

The runner lives in `maniflex/scheduled` (its own satellite-style package).
It is opt-in — declaring scheduled tags makes the rows ready to be acted
on, but nothing happens until a runner is started.

```go
import "github.com/xaleel/maniflex/scheduled"

runner, err := scheduled.New(server, scheduled.Config{
    Interval:  time.Minute,
    BatchSize: 500,
})
if err != nil {
    log.Fatal(err)
}

ctx, cancel := context.WithCancel(context.Background())
defer cancel()
runner.Start(ctx)
defer runner.Stop()
```

`scheduled.New` walks the registry, picks up every model that declares a
scheduled field, and binds them to the runner. A registry with no
scheduled fields produces a usable no-op runner — callers can wire it
unconditionally and pay no cost.

### `Config`

| Field | Default | Purpose |
|---|---|---|
| `Interval` | `1m` | how often the loop ticks |
| `BatchSize` | `500` | maximum rows processed per (model, spec) per tick, not counting further batches read because rows failed; a larger backlog sets `Report.Truncated` and logs a WARN |
| `Logger` | `slog.Default()` | structured log sink |
| `Clock` | `time.Now().UTC` | injectable; tests override |
| `Locker` | nil | leader election: gate each tick so one replica sweeps per interval (see [Distributed runners](#distributed-runners)) |
| `OnDelete` | nil | callback `func(model, id string)` after a delete commits |
| `OnSetField` | nil | callback `func(model, id, field, to string)` after a set-field commits |

The two hooks fire once per affected row, after the per-model transaction
has committed. They run outside the transaction, so a hook panic does
not roll back the write. A panicking hook is also recovered and logged
(with a stack trace); it does not strand the model's remaining hooks,
abort later models, or kill the background loop — the sweep continues.

### What one tick does

For each registered model with scheduled specs, in turn:

1. Run a `SELECT id, <column>, <conditional fields> FROM <table>
    WHERE <column> <= now() AND ...` to find rows due for action.
   The `from=` qualifier becomes an additional `AND field = 'value'`
   clause.
2. Open a per-model transaction.
3. For each row in the batch, lock it (`SELECT … FOR UPDATE`) and
   re-check the due predicate against the locked row before acting:
   - `soft-delete` → `UPDATE table SET deleted_at = now() WHERE id = ?`
   - `hard-delete` → `DELETE FROM table WHERE id = ?` (via the adapter's
     `HardDelete` if available)
   - `field=NAME;to=VALUE` → `UPDATE table SET name = ? WHERE id = ?`
4. Commit the transaction.
5. Fire `OnDelete` / `OnSetField` hooks for each row, in order.
6. Move to the next model.

The due predicate is read in step 1 outside any transaction, so step 3
re-asserts it under the row lock before mutating. If a user moved the
`from=` field off its guard value, or nulled/pushed the timestamp to
un-schedule the row, in the window between the read and the write, the
row is no longer due and is skipped — the sweep never clobbers that
concurrent edit. On Postgres the lock is `FOR UPDATE`; on SQLite the
whole transaction is serialized (`BEGIN IMMEDIATE`).

A row an action can no longer touch — already deleted this tick by a
prior spec on the same row, already soft-deleted, or removed by a
concurrent replica — matches zero rows. That is an idempotent no-op, not
a failure: the row is skipped (counted in `Report.Skipped`) and the batch
continues. Without this, a same-row `hard-delete` + `set-field` would
delete the row, fail the follow-up update, roll the whole batch back, and
re-read the identical rows next tick — starving the model forever.

If an action fails — a `hard-delete` of a row other rows refer to, say —
the model's transaction rolls back, and its rows are applied again one at a
time, each in a transaction of its own. Only the bad row is then left out,
and it is tried again on the next tick. `Report.Errors` names each failed
row, up to ten per model, and the errors are logged. An error reading the
due rows skips that model for the tick, not the whole sweep. A panic inside a model's sweep (from
an adapter, `MapToRecord`, or a transaction op) is contained the same
way: it is recovered into a `Report.Errors` entry, the transaction rolls
back, and the remaining models are still swept.

### `Sweep` for one-shot ticks

`runner.Sweep(ctx)` runs exactly one tick and returns the `Report`:

```go
report, err := runner.Sweep(ctx)
log.Printf("deleted %d, updated %d across %d models",
    report.Deleted, report.Updated, len(report.PerModel))
```

Useful in tests and for cron-driven deployments where the framework's
internal ticker is the wrong fit. `Sweep` blocks until the pass completes.

Each tick processes at most `BatchSize` rows per (model, spec); a larger
backlog drains over successive ticks. When that happens the tick sets
`Report.Truncated` and logs a WARN, so a backlog building faster than it
drains is visible rather than silent. Act on it by raising `BatchSize`,
tightening `Interval`, or draining out-of-band with `Sweep`.

A row whose action fails stays due and is tried again on every tick. So that such
rows cannot hide the ones behind them, a spec with a backlog reads another batch
when rows in the last one failed, up to 10 batches per tick. Fix or unschedule
the rows named in `Report.Errors`: more than 10 batches of them do block the rest.

## Distributed runners

A single runner per cluster is enough for most workloads. Two runners
sweeping the same batch do redundant *work* but their *writes* stay
correct: a soft-delete or set-field that the other replica already
applied matches zero rows and is skipped (`Report.Skipped`), never
double-applied. The one thing that is *not* idempotent is the **hooks** —
a set-field transition fires `OnSetField` on every replica that commits
it, so N replicas mean up to N duplicate events or audit rows.

For single-firing hooks across replicas you have three options:

1. **Run `Start` in exactly one replica** (a leader-elected pod, a
   sidecar, a separate deployment). Simplest when your platform already
   elects a leader.
2. **Pass a `Config.Locker`** — the in-process analogue of the
   `jobs/cron` locker. It gates each tick behind an atomic claim keyed on
   the interval, so only one replica sweeps per tick; the others skip.
   Nil (the default) keeps every replica sweeping. A lock backend outage
   fails open — a claim error sweeps anyway rather than stalling all
   scheduled work.

   ```go
   runner, _ := scheduled.New(server, scheduled.Config{
       Locker: myLocker, // Acquire(ctx, key, ttl) (bool, error)
   })
   ```

   Any single-winner primitive works: `SET key val NX PX ttl` on Redis,
   an `INSERT` on a unique column, a Postgres advisory lock.
3. **Use the `scheduled/jobsx` adapter**, which bridges the runner to a
   `jobs` queue so the sweep is enqueued as a durable job and dispatched
   by the worker pool — exactly one worker picks up any given tick:

```go
import (
    "time"

    "github.com/xaleel/maniflex/jobs"
    "github.com/xaleel/maniflex/jobs/cron"
    "github.com/xaleel/maniflex/scheduled"
    "github.com/xaleel/maniflex/scheduled/jobsx"
)

// Register the sweep handler on the worker, keyed by jobsx.JobType
// ("maniflex.scheduled.sweep").
w, _ := jobs.NewWorker(jobs.WorkerConfig{
    Source:   queue.(jobs.Source),
    Handlers: map[string]jobs.Handler{jobsx.JobType: jobsx.JobHandler(runner)},
})
go w.Run(ctx)

// A fixed-interval ticker enqueues one sweep job per minute; exactly one worker
// picks up any given tick.
sched := cron.New(queue, nil)
sched.Add(cron.Entry{Every: time.Minute, Job: jobs.Job{Type: jobsx.JobType}})
sched.Start(ctx)
```

In this setup the ticker drives the queue, not the runner directly —
exactly one worker processes each sweep job, even with many app replicas.
The ticker itself runs in its own process, though: started on every replica,
it enqueues a sweep on each. Start it on one, or pass `cron.WithLocker`.

A sweep with anything in `Report.Errors` fails its job, so it is retried and,
after `MaxRetry` attempts, dead-lettered. What succeeded stays done.

## Hooks for events and audit

`OnDelete` and `OnSetField` are the natural place to emit events for
scheduled transitions, so downstream systems learn that a row's status
changed even though no HTTP request caused the change:

```go
runner, _ := scheduled.New(server, scheduled.Config{
    OnSetField: func(model, id, field, to string) {
        data, _ := json.Marshal(map[string]any{
            "model": model, "id": id, "field": field, "to": to,
        })
        _ = bus.Publish(context.Background(), events.Event{
            Type: "scheduled-transition",
            Data: data, // Event.Data is json.RawMessage
        })
    },
})
```

The hook fires outside the database transaction. For at-least-once
delivery semantics, write a row to an outbox table from inside the
runner's transaction (via a custom DB middleware on the affected models)
rather than relying on the hook.

## Interaction with versioning and audit

A scheduled transition is just an `UPDATE` (or `DELETE`) issued by the
runner. It flows through the model's normal middleware:

- `Versioned` models get a history row for the transition, with
  `actor_id = NULL` (no `ctx.Auth` exists in the runner).
- `db.AuditLog` records the write the same way.

This is intentional — a status change is a status change, regardless of
whether a human or the runner triggered it.

## Security: scheduled actions run privileged and un-scoped

The runner sweeps through the **raw DB adapter**, not the request
pipeline. It has no `ServerContext` and no authenticated principal, so it
bypasses every **request-level** scope your middleware normally enforces —
tenant partitioning (`ctx.Auth.TenantID`), owner/row-level filters, and
auth checks. The consequences:

- **A scheduled action applies to _every_ tenant's due rows, not one
  tenant's.** A `mfx:"scheduled;soft-delete"` on a tenant-partitioned
  model soft-deletes all tenants' expired rows globally; a `set-field`
  flips the field on every matching row across all tenants.
- **Hooks receive no tenant/owner context.** `OnDelete(model, id)` and
  `OnSetField(model, id, field, to)` get the model name and row id only —
  not the principal, tenant, or owner the row belongs to.

This is inherent to a background sweep: there is no request, so there is
no caller to scope to. Treat the runner and its hooks as **privileged**.

**What still applies:** DB-layer middleware wired into the adapter —
`Versioned` history, `db.AuditLog`, `mfx:"encrypted"` — runs as usual,
because it lives below the request pipeline (versioned rows record
`actor_id = NULL`, as above). Only request-level scoping is skipped.

If a model needs per-tenant scheduling *policy*, encode it in the row
itself — a per-row timestamp and guard are already tenant-local — or gate
the action inside the hook (which knows the id and can look the row up
under the right scope). Do not rely on the sweep to honour a tenant
boundary; it does not see one.

## When to use scheduled fields

| Need | Fit |
|---|---|
| Auto-publish at a fixed time | yes |
| Auto-archive / auto-expire | yes |
| Soft-delete on retention deadline | yes |
| Send an email at 9 AM tomorrow | not directly — use a job queue; the runner only mutates rows |
| Run a multi-step workflow at a deadline | not directly — hook into `OnSetField` to enqueue the workflow |

The runner is deliberately simple: timestamp + row-local change. For
side-effecting work outside the database, use it as a *trigger* and
delegate the actual work to a job queue.

## Operational checklist

- One runner per cluster, started once, stopped on shutdown. `Start` is
  idempotent — a duplicate call is a safe no-op, never a second loop.
- Set `Interval` to the desired granularity — `1m` is plenty for most
  workflows; tighten if you have sub-minute deadlines.
- Set `BatchSize` to a value the database can absorb in one transaction
  without blocking writers. 500 is a safe default; for very high-volume
  tables tune lower so each batch is shorter.
- Use `OnDelete` / `OnSetField` hooks for observability — emit events,
  increment metrics, log structured records.
- For deployments with multiple app replicas, gate the runner to one
  process or use `scheduled/jobsx` to dispatch sweeps through your job
  queue.
- Combine with `maniflex.WithDeletedAt` for the soft-delete-on-expiry pattern;
  the indexed `deleted_at IS NULL` predicate keeps the sweep query
  cheap as the table grows.
