package e2e_test

// A soft-deleted row is hidden from every ordinary read, so rotation left it under
// the old key and still reported Complete. Discarding that key lost its values.
//
//	go test ./e2e/ -run TestEncryptionRotationDeleted

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

type rotationTrash struct {
	maniflex.BaseModel
	maniflex.WithDeletedAt
	Secret string `json:"secret" db:"secret" mfx:"encrypted,unique,key:new"`
}

type rotationFlag struct {
	maniflex.BaseModel
	maniflex.WithIsDeleted
	Secret string `json:"secret" db:"secret" mfx:"encrypted,unique,key:new"`
}

// deletedRaceAdapter runs onList after the nth page that has rows. With plain set,
// its transactions offer only what maniflex.Tx requires.
type deletedRaceAdapter struct {
	maniflex.DBAdapter
	plain      bool
	lists, nth int
	onList     func()
}

func (a *deletedRaceAdapter) BeginTx(ctx context.Context, opts *maniflex.TxOptions) (maniflex.Tx, error) {
	tx, err := a.DBAdapter.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if a.plain {
		return struct{ maniflex.Tx }{tx}, nil
	}
	rot, ok := tx.(maniflex.KeyRotationTx)
	if !ok {
		return tx, nil
	}
	return &deletedRaceTx{Tx: tx, KeyRotationTx: rot, a: a}, nil
}

type deletedRaceTx struct {
	maniflex.Tx
	maniflex.KeyRotationTx
	a      *deletedRaceAdapter
	listed bool
}

func (x *deletedRaceTx) ListForRotation(ctx context.Context, m *maniflex.ModelMeta, after string, limit int) ([]any, error) {
	rows, err := x.KeyRotationTx.ListForRotation(ctx, m, after, limit)
	x.listed = len(rows) > 0
	return rows, err
}

// The page's transaction has to be over first: SQLite has one write connection.
func (x *deletedRaceTx) Rollback() error {
	err := x.Tx.Rollback()
	if x.listed && x.a.onList != nil {
		x.listed = false
		if x.a.lists++; x.a.lists == x.a.nth {
			x.a.onList()
		}
	}
	return err
}

type rotationDeletedEnv struct {
	*testing.T
	srv     *testutil.Server
	db      *deletedRaceAdapter
	meta    *maniflex.ModelMeta
	encrypt func(key, plaintext string) string
	hmac    func(plaintext string) string
}

func newRotationDeletedEnv(t *testing.T, model any, name string) *rotationDeletedEnv {
	kp := sec05Provider(t)
	e := &rotationDeletedEnv{T: t, db: &deletedRaceAdapter{nth: 2}} // the preflight lists once
	e.srv = testutil.NewServer(t, testutil.Options{
		Models: []any{model}, KeyProvider: kp,
		DBAdapter: func(reg maniflex.RegistryAccessor) (maniflex.DBAdapter, error) {
			var err error
			e.db.DBAdapter, err = testutil.OpenLaneDB(t, reg)
			return e.db, err
		},
	})
	e.meta, _ = e.srv.ManiflexServer().Registry().Get(name)
	e.encrypt = func(key, plaintext string) string {
		b, err := kp.Encrypt(context.Background(), key, []byte(plaintext))
		if err != nil {
			t.Fatal(err)
		}
		return "enc:" + base64.StdEncoding.EncodeToString(b)
	}
	e.hmac = func(plaintext string) string {
		b, err := kp.HMAC(context.Background(), "index", []byte(plaintext))
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(b)
	}
	return e
}

// add stores a row under the old key, and soft-deletes it if asked.
func (e *rotationDeletedEnv) add(id, secret string, deleted bool) {
	e.Helper()
	ctx := context.Background()
	if _, err := e.db.Create(ctx, e.meta, map[string]any{
		"id": id, "secret": e.encrypt("old", secret), "secret_hmac": e.hmac(secret),
	}); err != nil {
		e.Fatal(err)
	}
	if deleted {
		if err := e.db.Delete(ctx, e.meta, id); err != nil {
			e.Fatal(err)
		}
	}
}

// column reads one column as stored, deleted row or not.
func (e *rotationDeletedEnv) column(id, col string) string {
	e.Helper()
	rows, err := e.db.Raw(context.Background(), fmt.Sprintf(
		`SELECT %s AS v FROM %s WHERE id='%s'`, col, e.meta.TableName, id)).Rows()
	if err != nil {
		e.Fatal(err)
	}
	defer rows.Close()
	var v sql.NullString
	if !rows.Next() {
		e.Fatalf("row %s is gone", id)
	}
	if err := rows.Scan(&v); err != nil {
		e.Fatal(err)
	}
	return v.String
}

func (e *rotationDeletedEnv) keyOf(id string) string {
	e.Helper()
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(e.column(id, "secret"), "enc:"))
	if err != nil {
		e.Fatal(err)
	}
	key, err := e.srv.ManiflexServer().KeyProvider().KeyIDOf(b)
	if err != nil {
		e.Fatal(err)
	}
	return key
}

func (e *rotationDeletedEnv) rotate(opts maniflex.EncryptionRotationOptions) (maniflex.EncryptionRotationReport, error) {
	return maniflex.RotateEncryptionKeyWithOptions(context.Background(), e.srv.ManiflexServer(), e.meta.Name, "old", "new", opts)
}

func TestEncryptionRotationDeleted(t *testing.T) {
	for _, m := range []struct {
		model        any
		name, marker string
	}{
		{rotationTrash{}, "rotationTrash", "deleted_at"},
		{rotationFlag{}, "rotationFlag", "is_deleted"},
	} {
		setup := func(t *testing.T) *rotationDeletedEnv { return newRotationDeletedEnv(t, m.model, m.name) }
		t.Run(m.marker, func(t *testing.T) {
			t.Run("is rotated and stays deleted", func(t *testing.T) {
				e := setup(t)
				ids := []string{"a", "b", "c", "d", "e"}
				before := map[string]string{}
				for i, id := range ids {
					e.add(id, "secret "+id, i%2 == 1)
					before[id] = e.column(id, m.marker)
				}
				report, err := e.rotate(maniflex.EncryptionRotationOptions{PageSize: 2})
				if err != nil || !report.Complete || report.Scanned != 5 || report.Rotated != 5 {
					t.Fatalf("report %+v, error %v; want 5 scanned, 5 rotated, complete", report, err)
				}
				for _, id := range ids {
					if key := e.keyOf(id); key != "new" {
						t.Errorf("row %s is under key %q after a complete rotation", id, key)
					}
					if got := e.column(id, m.marker); got != before[id] {
						t.Errorf("row %s: %s was %s, now %s", id, m.marker, before[id], got)
					}
					if got := e.column(id, "secret_hmac"); got != e.hmac("secret "+id) {
						t.Errorf("row %s: the blind index changed", id)
					}
				}
			})

			t.Run("resumes after an ID", func(t *testing.T) {
				e := setup(t)
				e.add("a", "1", true)
				e.add("b", "2", true)
				report, err := e.rotate(maniflex.EncryptionRotationOptions{AfterID: "a"})
				if err != nil || report.Rotated != 1 || report.LastID != "b" {
					t.Fatalf("report %+v, error %v; want only b rotated", report, err)
				}
				if a, b := e.keyOf("a"), e.keyOf("b"); a != "old" || b != "new" {
					t.Errorf("keys a=%s b=%s, want old and new", a, b)
				}
			})

			t.Run("a corrupt one is reported before any write", func(t *testing.T) {
				e := setup(t)
				e.add("a", "1", false)
				e.add("b", "2", true)
				if _, err := e.db.Raw(context.Background(), fmt.Sprintf(
					`UPDATE %s SET secret='enc:AA==' WHERE id='b'`, e.meta.TableName)).RowsAffected(); err != nil {
					t.Fatal(err)
				}
				report, err := e.rotate(maniflex.EncryptionRotationOptions{})
				var rowErr *maniflex.EncryptionRotationError
				if !errors.As(err, &rowErr) || report.Complete || len(report.Failures) != 1 || report.Failures[0].RowID != "b" {
					t.Errorf("report %+v, error %v; want row b as a failure", report, err)
				}
				if key := e.keyOf("a"); key != "old" {
					t.Errorf("row a was rotated to %q despite the failure", key)
				}
			})

			t.Run("deleted after it was read", func(t *testing.T) {
				e := setup(t)
				e.add("a", "1", false)
				live := e.column("a", m.marker)
				e.db.onList = func() {
					if err := e.db.Delete(context.Background(), e.meta, "a"); err != nil {
						t.Error(err)
					}
				}
				report, err := e.rotate(maniflex.EncryptionRotationOptions{})
				if e.column("a", m.marker) == live {
					t.Fatal("the row was not deleted during the rotation")
				}
				if err != nil || !report.Complete || report.Rotated != 1 || e.keyOf("a") != "new" {
					t.Errorf("report %+v, error %v, key %q; want it rotated", report, err, e.keyOf("a"))
				}
			})

			t.Run("a concurrent change is kept", func(t *testing.T) {
				e := setup(t)
				e.add("a", "1", false)
				e.db.onList = func() {
					// An older replica: still the old key.
					if _, err := e.db.Raw(context.Background(), fmt.Sprintf(
						`UPDATE %s SET secret='%s', secret_hmac='%s' WHERE id='a'`,
						e.meta.TableName, e.encrypt("old", "changed"), e.hmac("changed"))).RowsAffected(); err != nil {
						t.Error(err)
					}
				}
				report, err := e.rotate(maniflex.EncryptionRotationOptions{})
				if err != nil || report.Rotated != 1 || e.keyOf("a") != "new" {
					t.Errorf("report %+v, error %v; want it rotated", report, err)
				}
				rec, err := e.db.FindByID(context.Background(), e.meta, "a", &maniflex.QueryParams{})
				if err != nil {
					t.Fatal(err)
				}
				env, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(fmt.Sprint(maniflex.RecordToMap(e.meta, rec)["secret"]), "enc:"))
				plain, err := e.srv.ManiflexServer().KeyProvider().Decrypt(context.Background(), env)
				if err != nil || string(plain) != "changed" {
					t.Errorf("value %q (%v), want the concurrent change", plain, err)
				}
			})

			t.Run("an adapter that cannot reach them is refused", func(t *testing.T) {
				e := setup(t)
				e.add("a", "1", false)
				e.db.plain = true
				report, err := e.rotate(maniflex.EncryptionRotationOptions{})
				if err == nil || !strings.Contains(err.Error(), "KeyRotationTx") || report.Complete || report.Rotated != 0 {
					t.Errorf("report %+v, error %v; want a refusal naming KeyRotationTx", report, err)
				}
				if key := e.keyOf("a"); key != "old" {
					t.Errorf("row a was rotated to %q", key)
				}
			})
		})
	}
}

// SQLite databases hold deleted_at as Go prints a time: soft delete stored it that way
// up to v0.20.0, and nothing read it back.
func TestEncryptionRotationDeleted_OldDeletedAtFormat(t *testing.T) {
	if testutil.IsPostgres() {
		t.Skip("SQLite only: Postgres has a timestamp type")
	}
	e := newRotationDeletedEnv(t, rotationTrash{}, "rotationTrash")
	for id, at := range map[string]string{"a": "2026-12-25 15:06:55.186099337 +0000 UTC", "b": "2026-12-25 15:06:55 +0000 UTC"} {
		e.add(id, "secret "+id, true)
		if _, err := e.db.Raw(context.Background(), fmt.Sprintf(
			`UPDATE %s SET deleted_at='%s' WHERE id='%s'`, e.meta.TableName, at, id)).RowsAffected(); err != nil {
			t.Fatal(err)
		}
	}
	report, err := e.rotate(maniflex.EncryptionRotationOptions{})
	if err != nil || report.Rotated != 2 {
		t.Errorf("report %+v, error %v; want both rotated", report, err)
	}
}

// Soft delete stores deleted_at in the format of every other timestamp, in a
// transaction or not.
func TestSoftDelete_StoresCanonicalTime(t *testing.T) {
	if testutil.IsPostgres() {
		t.Skip("SQLite only: Postgres has a timestamp type")
	}
	e := newRotationDeletedEnv(t, rotationTrash{}, "rotationTrash")
	ctx := context.Background()
	e.add("pooled", "1", true)
	e.add("tx", "2", false)
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tx.Delete(ctx, e.meta, "tx"), tx.Commit()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pooled", "tx"} {
		if got := e.column(id, "deleted_at"); len(got) != len("2006-01-02T15:04:05.000000000Z") || got[10] != 'T' {
			t.Errorf("%s: deleted_at = %q, want maniflex.CanonicalTimeLayout", id, got)
		}
	}
}

// Without soft delete there is nothing hidden, and any adapter will do.
func TestEncryptionRotationDeleted_PlainAdapterWithoutSoftDelete(t *testing.T) {
	e := newRotationDeletedEnv(t, rotationNote{}, "rotationNote")
	e.db.plain = true
	if _, err := e.db.Create(context.Background(), e.meta, map[string]any{"id": "a", "secret": e.encrypt("old", "s")}); err != nil {
		t.Fatal(err)
	}
	report, err := e.rotate(maniflex.EncryptionRotationOptions{})
	if err != nil || !report.Complete || report.Rotated != 1 {
		t.Errorf("report %+v, error %v; want 1 rotated", report, err)
	}
}

// Only key rotation sees deleted rows: a handler's own lock does not.
func TestEncryptionRotationDeleted_OrdinaryLockHidesThem(t *testing.T) {
	e := newRotationDeletedEnv(t, rotationTrash{}, "rotationTrash")
	e.add("a", "1", true)
	tx, err := e.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if rec, err := tx.FindByIDForUpdate(context.Background(), e.meta, "a"); !errors.Is(err, maniflex.ErrNotFound) {
		t.Errorf("got %v, %v; want ErrNotFound", rec, err)
	}
}
