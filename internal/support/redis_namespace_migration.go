package support

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/redis/go-redis/v9"
)

const (
	legacyRedisPrefix = "magpie:"
	redisPrefix       = "maglane:"

	legacyStatisticsStreamKey = legacyRedisPrefix + "proxy_statistics:stream"
	legacyStatisticsGroup     = legacyRedisPrefix + "proxy_statistics:consumers"
	statisticsStreamKey       = redisPrefix + "proxy_statistics:stream"
	statisticsStreamGroup     = redisPrefix + "proxy_statistics:consumers"

	statisticsMaintenanceLock = "leader:statistics_stream_maintenance:"
	redisNamespaceLock        = redisPrefix + "migration:redis_namespace"
	// The proxy payloads share this keyspace, so a SCAN visits millions of keys
	// on large installs. Once a pass moves everything, later starts skip it.
	redisNamespaceDone = redisPrefix + "migration:redis_namespace:done"
)

// ProxyStatisticsStreamNames returns the Redis key and group and the stream's
// identity in the PostgreSQL deduplication ledger. An explicit override keeps
// the pre-upgrade key/group pairing, including any implicit half of that pair.
func ProxyStatisticsStreamNames() (key, group, ledger string) {
	key, group = customStatisticsStreamNames()
	if key == "" && group == "" {
		return statisticsStreamKey, statisticsStreamGroup, legacyStatisticsStreamKey
	}
	if key == "" {
		key = legacyStatisticsStreamKey
	}
	if group == "" {
		group = legacyStatisticsGroup
	}
	return key, group, key
}

func customStatisticsStreamNames() (key, group string) {
	return strings.TrimSpace(GetEnv("PROXY_STATISTICS_REDIS_STREAM_KEY", "")),
		strings.TrimSpace(GetEnv("PROXY_STATISTICS_REDIS_STREAM_GROUP", ""))
}

// The lease token fences writes even if the running migrator pauses past its
// expiry. The existence check handles expiring keys and duplicate SCAN results.
var renameRedisNamespaceKey = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return redis.error_reply('Redis namespace migration lease lost')
end
if redis.call('EXISTS', KEYS[2]) == 0 then return -1 end
return redis.call('RENAMENX', KEYS[2], KEYS[3])
`)

// RENAME preserves the original group. Seed the replacement at the old
// last-delivered ID, then transfer one pending page atomically. Each page
// shrinks the old pending list, so an interrupted migration resumes there.
// FORCE restores pending entries behind the new group's cursor without
// rereading acknowledged entries. Redis skips IDs already trimmed from the
// stream. The synthetic consumer's entries are immediately old enough for the
// ordinary XAUTOCLAIM recovery path.
var transferStatisticsGroup = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return redis.error_reply('Redis namespace migration lease lost')
end
if redis.call('TYPE', KEYS[2]).ok ~= 'stream' then return 0 end
local old, new, delivered, newExists = ARGV[2], ARGV[3], nil, false
for _, group in ipairs(redis.call('XINFO', 'GROUPS', KEYS[2])) do
  local name, lastID
  for i = 1, #group, 2 do
    if group[i] == 'name' then name = group[i+1] end
    if group[i] == 'last-delivered-id' then lastID = group[i+1] end
  end
  if name == old then delivered = lastID end
  if name == new then newExists = true end
end
if not delivered then return 0 end
if not newExists then redis.call('XGROUP', 'CREATE', KEYS[2], new, delivered) end
local pending = redis.call('XPENDING', KEYS[2], old, '-', '+', 256)
if #pending == 0 then
  redis.call('XGROUP', 'DESTROY', KEYS[2], old)
  return 0
end
local ids = {}
for i, entry in ipairs(pending) do ids[i] = entry[1] end
local claim = {KEYS[2], new, 'maglane-namespace-migration', 0}
for _, id in ipairs(ids) do claim[#claim+1] = id end
for _, option in ipairs({'IDLE', 60000, 'FORCE', 'JUSTID'}) do claim[#claim+1] = option end
redis.call('XCLAIM', unpack(claim))
redis.call('XACK', KEYS[2], old, unpack(ids))
return #ids
`)

// Every old backend must stop before any new backend connects. Old processes
// can recreate legacy keys and groups while workers use the new names.
func migrateRedisNamespace(ctx context.Context, client *redis.Client) error {
	if done, err := redisNamespaceMigrated(ctx, client); err != nil || done {
		return err
	}
	var session *leaderSession
	for {
		var err error
		session, err = tryAcquireLeaderSession(ctx, client, redisNamespaceLock, DefaultLeadershipTTL)
		if !errors.Is(err, ErrLeaderLockNotAcquired) {
			if err != nil {
				return err
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer session.Close()
	// Another instance may have finished while this one waited for the lease.
	if done, err := redisNamespaceMigrated(session.ctx, client); err != nil || done {
		return err
	}

	complete := true
	customKey, customGroup := customStatisticsStreamNames()
	useDefault := customKey == "" && customGroup == ""
	if useDefault {
		collision, err := session.migrateStatisticsGroup()
		if err != nil {
			return err
		}
		complete = !collision
	}

	var cursor uint64
	for {
		keys, next, err := client.Scan(session.ctx, cursor, legacyRedisPrefix+"*", 512).Result()
		if err != nil {
			return fmt.Errorf("scan legacy Redis namespace: %w", err)
		}
		for _, old := range keys {
			if old == legacyStatisticsStreamKey || old == customKey {
				continue
			}
			target := redisPrefix + strings.TrimPrefix(old, legacyRedisPrefix)
			if useDefault && old == legacyRedisPrefix+statisticsMaintenanceLock+legacyStatisticsStreamKey {
				target = redisPrefix + statisticsMaintenanceLock + statisticsStreamKey
			}
			collision, err := session.renameNamespaceKey(old, target)
			if err != nil {
				return err
			}
			if collision {
				complete = false
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	if err := session.ctx.Err(); err != nil {
		return err
	}
	// Collisions keep the scan running on later starts, so the warning repeats
	// until an operator resolves them.
	if complete {
		if err := client.Set(session.ctx, redisNamespaceDone, "1", 0).Err(); err != nil {
			return fmt.Errorf("mark Redis namespace migration done: %w", err)
		}
	}
	return nil
}

func redisNamespaceMigrated(ctx context.Context, client *redis.Client) (bool, error) {
	n, err := client.Exists(ctx, redisNamespaceDone).Result()
	if err != nil {
		return false, fmt.Errorf("check Redis namespace migration: %w", err)
	}
	return n == 1, nil
}

func (session *leaderSession) migrateStatisticsGroup() (collision bool, err error) {
	collision, err = session.renameNamespaceKey(legacyStatisticsStreamKey, statisticsStreamKey)
	if err != nil || collision {
		return collision, err
	}
	for {
		moved, err := transferStatisticsGroup.Run(session.ctx, session.client, []string{session.key, statisticsStreamKey},
			session.value, legacyStatisticsGroup, statisticsStreamGroup).Int()
		if err != nil {
			return false, fmt.Errorf("move statistics consumer group: %w", err)
		}
		if moved == 0 {
			return false, nil
		}
	}
}

func (session *leaderSession) renameNamespaceKey(old, target string) (collision bool, err error) {
	outcome, err := renameRedisNamespaceKey.Run(session.ctx, session.client, []string{session.key, old, target}, session.value).Int()
	if err != nil {
		return false, fmt.Errorf("rename Redis key %q to %q: %w", old, target, err)
	}
	if outcome == 0 {
		log.Warn("Redis namespace migration kept existing target and legacy key", "legacy", old, "target", target)
	}
	return outcome == 0, nil
}
