package support

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func redisNamespaceFixture(t *testing.T) (context.Context, *redis.Client) {
	t.Helper()
	raw := os.Getenv("MAGLANE_TEST_REDIS_URL")
	if raw == "" {
		t.Skip("MAGLANE_TEST_REDIS_URL is not set")
	}
	opts, err := redis.ParseURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The integration suite reserves DB 12 for namespace migration fixtures.
	opts.DB = 12
	client := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if n, err := client.DBSize(ctx).Result(); err != nil || n != 0 {
		cancel()
		_ = client.Close()
		t.Fatalf("migration fixture requires empty test Redis DB 12, size=%d: %v", n, err)
	}
	t.Cleanup(func() {
		cancel()
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			t.Errorf("clean migration Redis fixture: %v", err)
		}
		_ = client.Close()
	})
	t.Setenv("PROXY_STATISTICS_REDIS_STREAM_KEY", "")
	t.Setenv("PROXY_STATISTICS_REDIS_STREAM_GROUP", "")
	return ctx, client
}

func TestRedisNamespaceMigrationPreservesState(t *testing.T) {
	ctx, client := redisNamespaceFixture(t)
	const oldRevocation = "magpie:auth:revoked:jti:token"
	const newRevocation = "maglane:auth:revoked:jti:token"
	const oldMarker = "magpie:runtime:queues_bootstrapped"
	const newMarker = "maglane:runtime:queues_bootstrapped"
	oldMaintenanceLock := legacyRedisPrefix + statisticsMaintenanceLock + legacyStatisticsStreamKey
	newMaintenanceLock := redisPrefix + statisticsMaintenanceLock + statisticsStreamKey

	for key, value := range map[string]string{
		oldMarker: "ready", "proxy:stored-hash": "queue-payload", oldMaintenanceLock: "leader",
		"magpie:collision": "old", "maglane:collision": "current",
	} {
		if err := client.Set(ctx, key, value, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Set(ctx, oldRevocation, "1", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	expiry, err := client.PExpireTime(ctx, oldRevocation).Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, "proxy_queue:0", redis.Z{Score: 42, Member: "stored-hash"}).Err(); err != nil {
		t.Fatal(err)
	}

	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		newRevocation: "1", newMarker: "ready", "proxy:stored-hash": "queue-payload",
		newMaintenanceLock: "leader", "magpie:collision": "old", "maglane:collision": "current",
	} {
		if value, err := client.Get(ctx, key).Result(); err != nil || value != want {
			t.Errorf("%s = %q, want %q: %v", key, value, want, err)
		}
	}
	if value, err := client.PExpireTime(ctx, newRevocation).Result(); err != nil || value != expiry {
		t.Errorf("revocation expiry = %s, want %s: %v", value, expiry, err)
	}
	if count, err := client.Exists(ctx, oldRevocation, oldMarker, oldMaintenanceLock).Result(); err != nil || count != 0 {
		t.Errorf("moved keys still exist in the old namespace, count=%d: %v", count, err)
	}
	if score, err := client.ZScore(ctx, "proxy_queue:0", "stored-hash").Result(); err != nil || score != 42 {
		t.Errorf("queue score = %v, want 42: %v", score, err)
	}
}

func TestRedisNamespaceMigrationPreservesStreamProgress(t *testing.T) {
	ctx, client := redisNamespaceFixture(t)
	if err := client.XGroupCreateMkStream(ctx, legacyStatisticsStreamKey, legacyStatisticsGroup, "0").Err(); err != nil {
		t.Fatal(err)
	}
	// Use more than one 256-entry migration page, and leave an acknowledged
	// entry in the stream so an accidental replay from zero is observable.
	var ids []string
	for i := 1; i <= 262; i++ {
		id, err := client.XAdd(ctx, &redis.XAddArgs{Stream: legacyStatisticsStreamKey, ID: fmt.Sprintf("%d-0", i), Values: map[string]any{"sample": i}}).Result()
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	read := func(stream, group string, count int64) []string {
		t.Helper()
		result, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: group, Consumer: "worker", Streams: []string{stream, ">"}, Count: count, Block: -1,
		}).Result()
		if err != nil || len(result) != 1 {
			t.Fatalf("read stream %q: %v, %v", stream, result, err)
		}
		return messageIDsForMigrationTest(result[0].Messages)
	}
	if got := read(legacyStatisticsStreamKey, legacyStatisticsGroup, 261); !slices.Equal(got, ids[:261]) {
		t.Fatalf("old deliveries don't match fixture IDs: %v", got)
	}
	if err := client.XAck(ctx, legacyStatisticsStreamKey, legacyStatisticsGroup, ids[0]).Err(); err != nil {
		t.Fatal(err)
	}

	// Simulate a process crash after the stream rename and one pending page.
	session, err := tryAcquireLeaderSession(ctx, client, redisNamespaceLock, DefaultLeadershipTTL)
	if err != nil {
		t.Fatal(err)
	}
	collision, moveErr := session.renameNamespaceKey(legacyStatisticsStreamKey, statisticsStreamKey)
	moved, pageErr := transferStatisticsGroup.Run(session.ctx, client, []string{session.key, statisticsStreamKey},
		session.value, legacyStatisticsGroup, statisticsStreamGroup).Int()
	session.Close()
	if collision || moveErr != nil || pageErr != nil || moved != 256 {
		t.Fatalf("partial migration: collision=%t rename=%v page=%d error=%v", collision, moveErr, moved, pageErr)
	}
	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	if n, err := client.XLen(ctx, statisticsStreamKey).Result(); err != nil || n != int64(len(ids)) {
		t.Fatalf("migrated stream length = %d, want %d: %v", n, len(ids), err)
	}
	groups, err := client.XInfoGroups(ctx, statisticsStreamKey).Result()
	if err != nil || len(groups) != 1 || groups[0].Name != statisticsStreamGroup ||
		groups[0].LastDeliveredID != ids[260] || groups[0].Pending != 260 {
		t.Fatalf("group handover lost progress: %+v, %v", groups, err)
	}
	claimed, _, err := client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: statisticsStreamKey, Group: statisticsStreamGroup, Consumer: "new-worker", MinIdle: time.Minute, Start: "0-0", Count: 300,
	}).Result()
	if err != nil || !slices.Equal(messageIDsForMigrationTest(claimed), ids[1:261]) {
		t.Fatalf("pending replay ids = %v, error %v", messageIDsForMigrationTest(claimed), err)
	}
	if err := client.XAck(ctx, statisticsStreamKey, statisticsStreamGroup, ids[1:261]...).Err(); err != nil {
		t.Fatal(err)
	}
	if got := read(statisticsStreamKey, statisticsStreamGroup, 300); !slices.Equal(got, ids[261:]) {
		t.Fatalf("new deliveries = %v, want only %v", got, ids[261:])
	}
	before, err := client.XInfoGroups(ctx, statisticsStreamKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	after, err := client.XInfoGroups(ctx, statisticsStreamKey).Result()
	if err != nil || !slices.Equal(before, after) {
		t.Fatalf("second migration changed the stream group: before=%+v after=%+v err=%v", before, after, err)
	}
}

func TestRedisNamespaceMigrationWaitsAndLeavesCustomStream(t *testing.T) {
	ctx, client := redisNamespaceFixture(t)
	t.Setenv("PROXY_STATISTICS_REDIS_STREAM_KEY", "magpie:custom_stream")
	const oldKey = "magpie:custom_stream"
	key, group, ledger := ProxyStatisticsStreamNames()
	if key != oldKey || group != legacyStatisticsGroup || ledger != oldKey {
		t.Fatalf("custom stream pairing changed: %q, %q, %q", key, group, ledger)
	}
	if err := client.XGroupCreateMkStream(ctx, key, group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "magpie:migrate_after_unlock", "ready", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, redisNamespaceLock, "first-instance", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- migrateRedisNamespace(ctx, client) }()
	select {
	case err := <-done:
		t.Fatalf("migration returned before the lease was released: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := client.Del(ctx, redisNamespaceLock).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if n, err := client.Exists(ctx, key, "maglane:migrate_after_unlock").Result(); err != nil || n != 2 {
		t.Fatalf("custom stream or migrated key absent: %d %v", n, err)
	}
	if n, err := client.Exists(ctx, strings.Replace(key, legacyRedisPrefix, redisPrefix, 1)).Result(); err != nil || n != 0 {
		t.Fatalf("custom stream was renamed: %d %v", n, err)
	}
}

func TestRedisNamespaceMigrationSkipsScanOnceComplete(t *testing.T) {
	ctx, client := redisNamespaceFixture(t)
	for key, value := range map[string]string{"magpie:collision": "old", "maglane:collision": "current"} {
		if err := client.Set(ctx, key, value, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Exists(ctx, redisNamespaceDone).Result(); err != nil || n != 0 {
		t.Fatalf("a pass with a collision marked the migration done: %d %v", n, err)
	}

	if err := client.Del(ctx, "maglane:collision").Err(); err != nil {
		t.Fatal(err)
	}
	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	if value, err := client.Get(ctx, "maglane:collision").Result(); err != nil || value != "old" {
		t.Fatalf("resolved collision was not migrated: %q %v", value, err)
	}
	if n, err := client.Exists(ctx, redisNamespaceDone).Result(); err != nil || n != 1 {
		t.Fatalf("a complete pass did not mark the migration done: %d %v", n, err)
	}

	// Later starts skip the scan, so a key written afterwards stays where it is.
	if err := client.Set(ctx, "magpie:after_done", "ready", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := migrateRedisNamespace(ctx, client); err != nil {
		t.Fatal(err)
	}
	if n, err := client.Exists(ctx, "magpie:after_done").Result(); err != nil || n != 1 {
		t.Fatalf("migration scanned again after it was marked done: %d %v", n, err)
	}
}

func messageIDsForMigrationTest(messages []redis.XMessage) []string {
	ids := make([]string, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
	}
	return ids
}
