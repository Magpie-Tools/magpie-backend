package schema_test

import (
	"testing"

	"maglane/internal/platform/schema"
	testdb "maglane/internal/testkit/db"
)

func TestDropRetiredDailyCheckCountersPostgres(t *testing.T) {
	db := testdb.OpenPostgres(t)
	// One pooled connection, so the check below sees the connection the drop
	// pinned.
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	// An installation upgraded from the dashboard snapshot release still has
	// the tables, with rows.
	for _, statement := range []string{
		`CREATE TABLE proxy_daily_checks (proxy_id bigint, day date, checks_count bigint, PRIMARY KEY (proxy_id, day))`,
		`CREATE TABLE proxy_check_totals (proxy_id bigint PRIMARY KEY, checks_count bigint, compacted_before timestamptz)`,
		`CREATE TABLE proxy_daily_check_proxy_backfills (proxy_id bigint PRIMARY KEY, backfilled_at timestamptz)`,
		`INSERT INTO proxy_daily_checks VALUES (1, CURRENT_DATE, 3)`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	for run := 0; run < 2; run++ {
		if err := schema.DropRetiredDailyCheckCounters(db); err != nil {
			t.Fatal("run", run, err)
		}
	}
	for _, table := range []string{"proxy_daily_checks", "proxy_check_totals", "proxy_daily_check_proxy_backfills"} {
		if db.Migrator().HasTable(table) {
			t.Fatalf("%s survived", table)
		}
	}
	var timeout string
	if err := db.Raw("SHOW lock_timeout").Scan(&timeout).Error; err != nil || timeout != "0" {
		t.Fatalf("the pooled connection kept lock_timeout=%q: %v", timeout, err)
	}
}
