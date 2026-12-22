package integration

import (
	"context"
	"database/sql"
	"testing"
)

// 0076 adds the Controller process instance to the global coordination lease so another process
// declaring the same persistent ControllerId cannot adopt a valid holder's epoch (circus#345).
// Fresh databases, upgrades with a live legacy lease row, repeated application and the NOT NULL
// default constraint are verified against real PostgreSQL.
func TestMigration0076ControllerLeaseInstanceFreshUpgradeAndReplay(t *testing.T) {
	instanceColumn := func(t *testing.T, pool *sql.DB, stage string) {
		t.Helper()
		var dataType, nullable, dflt string
		must(t, pool.QueryRow(`SELECT data_type,is_nullable,column_default FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='controller_leases' AND column_name='instance_id'`).Scan(&dataType, &nullable, &dflt))
		if dataType != "text" || nullable != "NO" || dflt != "''::text" {
			t.Fatalf("%s: controller_leases.instance_id = %s/%s/%s; want text/NO/''::text", stage, dataType, nullable, dflt)
		}
	}

	freshPool, _ := testSchema(t, "test_lease76f_")
	migratedTwice(t, newStoreOnSchema(t, freshPool))
	instanceColumn(t, freshPool, "fresh")

	pool, _ := testSchema(t, "test_lease76u_")
	applyMigrationsUpTo(t, pool, migrationsBefore(t, "0076_controller_lease_instance.sql"))
	if n := scalarCount(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='controller_leases' AND column_name='instance_id'`); n != 0 {
		t.Fatalf("before 0076: controller_leases.instance_id already exists")
	}
	// A live lease row written before 0076 keeps its holder, epoch and expiry.
	if _, err := pool.Exec(`INSERT INTO controller_leases(name,holder_id,epoch,expires_at)
		VALUES('global','local-controller',3,clock_timestamp()+interval '30 seconds')`); err != nil {
		t.Fatal(err)
	}
	store := newStoreOnSchema(t, pool)
	must(t, store.Migrate(context.Background()))
	must(t, store.Migrate(context.Background()))
	instanceColumn(t, pool, "upgraded")
	var holder, instance string
	var epoch int64
	must(t, pool.QueryRow(`SELECT holder_id,instance_id,epoch FROM controller_leases WHERE name='global'`).Scan(&holder, &instance, &epoch))
	if holder != "local-controller" || instance != "" || epoch != 3 {
		t.Fatalf("0076 rewrote the legacy lease: holder=%q instance=%q epoch=%d", holder, instance, epoch)
	}
}

func scalarCount(t *testing.T, pool *sql.DB, query string) int {
	t.Helper()
	var count int
	must(t, pool.QueryRow(query).Scan(&count))
	return count
}
