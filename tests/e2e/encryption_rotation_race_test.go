package e2e_test

// Rotation is run with clients writing. It read a page, re-encrypted what it had
// read, and wrote that back whatever the row held by then, so a PATCH in between
// answered 200 and was undone (audit FILE-2).
//
//	go test ./e2e/ -run TestEncryptionRotationRace

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/xaleel/maniflex"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

type rotationNote struct {
	maniflex.BaseModel
	Secret string `json:"secret" db:"secret" mfx:"encrypted,key:new"`
	Other  string `json:"other"  db:"other"  mfx:"encrypted,key:new"`
	Label  string `json:"label"  db:"label"`
}

// racingAdapter runs onRead after the nth read that returns rows, and onLock while
// a row is locked.
type racingAdapter struct {
	maniflex.DBAdapter
	reads, nth     int
	onRead, onLock func()
}

func (a *racingAdapter) FindMany(ctx context.Context, m *maniflex.ModelMeta, q *maniflex.QueryParams) ([]any, int64, error) {
	rows, n, err := a.DBAdapter.FindMany(ctx, m, q)
	if len(rows) > 0 && a.onRead != nil {
		if a.reads++; a.reads == a.nth {
			a.onRead()
		}
	}
	return rows, n, err
}

func (a *racingAdapter) BeginTx(ctx context.Context, opts *maniflex.TxOptions) (maniflex.Tx, error) {
	tx, err := a.DBAdapter.BeginTx(ctx, opts)
	if err != nil || a.onLock == nil {
		return tx, err
	}
	return racingTx{tx, a.onLock}, nil
}

type racingTx struct {
	maniflex.Tx
	onLock func()
}

func (x racingTx) FindByIDForUpdate(ctx context.Context, m *maniflex.ModelMeta, id string) (any, error) {
	rec, err := x.Tx.FindByIDForUpdate(ctx, m, id)
	x.onLock()
	return rec, err
}

func TestEncryptionRotationRace(t *testing.T) {
	type env struct {
		srv     *testutil.Server
		id      string
		encrypt func(key, plaintext string) string
		store   func(secret string)
	}
	for _, tc := range []struct {
		name                 string
		race                 func(t *testing.T, e env)
		underLock            bool
		secret, other, label string // "" means the row is gone
		rotated              int
	}{
		{"no write", func(*testing.T, env) {}, false, "old secret", "old other", "l", 1},
		{"the field is changed", func(t *testing.T, e env) {
			e.srv.PATCH("/rotation_notes/"+e.id, map[string]any{"secret": "changed"}).AssertStatus(http.StatusOK)
		}, false, "changed", "old other", "l", 1},
		{"both fields are changed", func(t *testing.T, e env) {
			e.srv.PATCH("/rotation_notes/"+e.id, map[string]any{"secret": "changed", "other": "also"}).AssertStatus(http.StatusOK)
		}, false, "changed", "also", "l", 0},
		{"another column is changed", func(t *testing.T, e env) {
			e.srv.PATCH("/rotation_notes/"+e.id, map[string]any{"label": "changed"}).AssertStatus(http.StatusOK)
		}, false, "old secret", "old other", "changed", 1},
		// A replica from before the deploy still writes with the old key.
		{"the field is changed under the old key", func(t *testing.T, e env) {
			e.store(e.encrypt("old", "changed"))
		}, false, "changed", "old other", "l", 1},
		{"the row is deleted", func(t *testing.T, e env) {
			e.srv.DELETE("/rotation_notes/" + e.id).AssertStatus(http.StatusNoContent)
		}, false, "", "", "", 0},
		// The write starts once the row is locked, so it waits and lands last.
		{"the field is changed during the write", func(t *testing.T, e env) {
			e.srv.PATCH("/rotation_notes/"+e.id, map[string]any{"secret": "changed"}).AssertStatus(http.StatusOK)
		}, true, "changed", "old other", "l", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kp := sec05Provider(t)
			adapter := &racingAdapter{nth: 2} // the preflight reads the row once
			srv := testutil.NewServer(t, testutil.Options{
				Models: []any{rotationNote{}}, KeyProvider: kp,
				DBAdapter: func(reg maniflex.RegistryAccessor) (maniflex.DBAdapter, error) {
					var err error
					adapter.DBAdapter, err = testutil.OpenLaneDB(t, reg)
					return adapter, err
				},
			})
			server := srv.ManiflexServer()
			meta, _ := server.Registry().Get("rotationNote")
			ctx := context.Background()
			e := env{srv: srv}
			e.encrypt = func(key, plaintext string) string {
				b, err := kp.Encrypt(ctx, key, []byte(plaintext))
				if err != nil {
					t.Fatal(err)
				}
				return "enc:" + base64.StdEncoding.EncodeToString(b)
			}
			e.store = func(secret string) {
				sql := fmt.Sprintf(`UPDATE %s SET secret='%s' WHERE id='%s'`, meta.TableName, secret, e.id)
				if _, err := adapter.Raw(ctx, sql).RowsAffected(); err != nil {
					t.Error(err)
				}
			}
			rec, err := adapter.Create(ctx, meta, map[string]any{
				"secret": e.encrypt("old", "old secret"), "other": e.encrypt("old", "old other"), "label": "l",
			})
			if err != nil {
				t.Fatal(err)
			}
			e.id = fmt.Sprint(maniflex.RecordToMap(meta, rec)["id"])

			landed := make(chan struct{})
			if tc.underLock {
				adapter.onLock = func() {
					adapter.onLock = nil
					go func() { defer close(landed); tc.race(t, e) }()
					time.Sleep(200 * time.Millisecond)
				}
			} else {
				close(landed)
				adapter.onRead = func() { tc.race(t, e) }
			}
			report, err := maniflex.RotateEncryptionKeyWithOptions(ctx, server, "rotationNote", "old", "new", maniflex.EncryptionRotationOptions{})
			if err != nil || !report.Complete || report.Rotated != tc.rotated {
				t.Errorf("report %+v, error %v; want complete with %d rotated", report, err, tc.rotated)
			}
			if adapter.onLock != nil {
				t.Fatal("rotation never locked the row")
			}
			<-landed

			got := srv.GET("/rotation_notes/" + e.id)
			if tc.secret == "" {
				got.AssertStatus(http.StatusNotFound)
				return
			}
			for field, want := range map[string]string{"secret": tc.secret, "other": tc.other, "label": tc.label} {
				if v := got.Data()[field]; v != want {
					t.Errorf("%s = %v, want %q", field, v, want)
				}
			}
			stored, err := adapter.FindByID(ctx, meta, e.id, &maniflex.QueryParams{Page: 1, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"secret", "other"} {
				b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(fmt.Sprint(maniflex.RecordToMap(meta, stored)[field]), "enc:"))
				if key, err := kp.KeyIDOf(b); err != nil || key != "new" {
					t.Errorf("%s is still under key %q (err %v) though the rotation reported itself complete", field, key, err)
				}
			}
		})
	}
}
