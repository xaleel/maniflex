package e2e

// Audit JOB-8: replicas that boot together each run jobs/sql.Migrate. On
// Postgres, CREATE … IF NOT EXISTS does not make that safe: two sessions can both
// find the table missing, and the slower one fails with a duplicate-key error on
// a system catalogue, which takes that replica's boot down.
//
//	MANIFLEX_TEST_DB=postgres go test ./e2e/ -run TestJobsSQLMigrate

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	jobssql "github.com/xaleel/maniflex/jobs/sql"
	"github.com/xaleel/maniflex/tests/e2e/testutil"
)

func TestJobsSQLMigrate_ReplicasBootingTogether(t *testing.T) {
	if !testutil.IsPostgres() {
		t.Skip("Postgres-only: SQLite serialises DDL")
	}
	db := rawJobsDB(t)
	db.SetMaxOpenConns(8)
	const replicas = 8
	for round := range 10 {
		table := fmt.Sprintf("boot_jobs_%d", round)
		if _, err := db.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS ` + table) })
		var wg sync.WaitGroup
		start, errs := make(chan struct{}), make(chan error, replicas)
		for range replicas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- jobssql.Migrate(context.Background(), db, "postgres", jobssql.WithTableName(table))
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
		var indexes int
		if err := db.QueryRow(`SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename=$1`, table).Scan(&indexes); err != nil || indexes != 7 {
			t.Errorf("round %d: %d indexes (err %v), want the primary key and 6 more", round, indexes, err)
		}
	}
}

// WithDriver takes these names too, but Migrate knew only "postgres" and gave
// the others a table with TEXT timestamps.
func TestJobsSQLMigrate_PostgresDriverNames(t *testing.T) {
	if !testutil.IsPostgres() {
		t.Skip("Postgres-only")
	}
	db := rawJobsDB(t)
	for i, driver := range []string{"postgres", "postgresql", "pgx", "PGX", ""} {
		table := fmt.Sprintf("driver_jobs_%d", i)
		db.Exec(`DROP TABLE IF EXISTS ` + table)
		t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS ` + table) })
		if err := jobssql.Migrate(context.Background(), db, driver, jobssql.WithTableName(table)); err != nil {
			t.Fatalf("%q: %v", driver, err)
		}
		var typ string
		if err := db.QueryRow(`SELECT data_type FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1 AND column_name='lease_until'`, table).Scan(&typ); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(typ, "timestamp") {
			t.Errorf("driver %q: lease_until is %s, want a timestamp", driver, typ)
		}
	}
}
