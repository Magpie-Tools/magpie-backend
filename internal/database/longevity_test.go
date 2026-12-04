package database

import (
	"context"
	"fmt"
	"testing"
	"time"

	"maglane/internal/domain"
	"maglane/internal/platform/pg"
	"maglane/internal/platform/schema"
)

func TestBackendLongevityMonthlyPartitionHorizon(t *testing.T) {
	db := setupProxyIngestionPostgresTest(t)
	t.Setenv(schema.EnvProxyStatisticsPartitionPrecreateMonths, "2")
	t.Setenv(schema.EnvProxyStatisticsPartitionPastMonths, "2")
	// A DEFAULT partition for a same-named table elsewhere must not suppress
	// this table's own DEFAULT partition during startup or maintenance.
	otherSchema := fmt.Sprintf("longevity_other_partition_%d", time.Now().UnixNano())
	if err := db.Exec("CREATE SCHEMA " + pg.QuoteIdentifier(otherSchema)).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Exec("DROP SCHEMA " + pg.QuoteIdentifier(otherSchema) + " CASCADE").Error })
	otherParent := pg.QuoteIdentifier(otherSchema) + ".proxy_statistics"
	if err := db.Exec("CREATE TABLE " + otherParent + " (created_at timestamptz NOT NULL) PARTITION BY RANGE(created_at)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE " + pg.QuoteIdentifier(otherSchema) + ".other_default PARTITION OF " + otherParent + " DEFAULT").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("DROP TABLE proxy_statistics CASCADE").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE proxy_statistics (id bigint GENERATED ALWAYS AS IDENTITY, created_at timestamptz NOT NULL, PRIMARY KEY(id,created_at)) PARTITION BY RANGE(created_at)").Error; err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	if err := schema.EnsureProxyStatisticsMonthlyPartitions(db, started); err != nil {
		t.Fatal(err)
	}
	later := started.AddDate(0, 3, 0)
	if err := db.Exec("INSERT INTO proxy_statistics(created_at) VALUES (?)", later).Error; err != nil {
		t.Fatal(err)
	}
	var relation string
	if err := db.Raw("SELECT tableoid::regclass::text FROM proxy_statistics WHERE created_at = ?", later).Scan(&relation).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("migration_date=%s after_three_months=%s physical_partition=%s", started.Format(time.DateOnly), later.Format(time.DateOnly), relation)
	if err := schema.EnsureProxyStatisticsMonthlyPartitions(db, later); err != nil {
		t.Fatalf("monthly maintenance cannot catch up once future data reached DEFAULT: %v", err)
	}
	if err := db.Raw("SELECT tableoid::regclass::text FROM proxy_statistics WHERE created_at = ?", later).Scan(&relation).Error; err != nil {
		t.Fatal(err)
	}
	if relation != "proxy_statistics_2027_01" {
		t.Fatalf("recovered partition = %s", relation)
	}
	t.Setenv("DB_AUTO_MIGRATE", "false")
	if err := MaintainProxyStatisticsPartitions(context.Background(), later.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestBackendLongevityEventLedgerStorage(t *testing.T) {
	db := setupProxyIngestionPostgresTest(t)
	const total = 200000
	for start := 0; start < total; start += 5000 {
		stats := make([]domain.ProxyStatistic, 5000)
		for i := range stats {
			stats[i].EventStream = "maglane:proxy_statistics:stream"
			stats[i].EventID = fmt.Sprintf("%d-0", 1700000000000+start+i)
		}
		accepted, err := acceptProxyStatisticEvents(db, stats)
		if err != nil || len(accepted) != len(stats) {
			t.Fatalf("accept events: %d %v", len(accepted), err)
		}
	}
	var count, bytes int64
	if err := db.Model(&domain.ProxyStatisticEvent{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw("SELECT pg_total_relation_size('proxy_statistic_events'::regclass)").Scan(&bytes).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("ledger_rows=%d relation_bytes=%d bytes_per_event=%.1f", count, bytes, float64(bytes)/float64(count))
	if count != total {
		t.Fatalf("ledger count=%d", count)
	}
}
