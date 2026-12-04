package checker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"maglane/internal/checkerconfig"
	"maglane/internal/checkpace"
	"maglane/internal/domain"
	proxyqueue "maglane/internal/jobs/queue/proxy"
	"maglane/internal/platform/pg"
	testdb "maglane/internal/testkit/db"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// ownerlessRouteFixture queues routes on miniredis for a checker runtime whose
// settings snapshot knows no workspace, so every queued owner refreshes away
// and each claimed route reaches the worker without owners. The runtime's
// batchers do not run: tests call the settler themselves or start its loop.
type ownerlessRouteFixture struct {
	runtime *Runtime
	queue   *proxyqueue.RedisProxyQueue
	client  *redis.Client
	db      *gorm.DB
	scripts *scriptCounter
	queries *atomic.Int64
	// beforeQuery runs before each database query, with its number.
	beforeQuery func(number int64)
}

func newOwnerlessRouteFixture(t *testing.T) *ownerlessRouteFixture {
	t.Helper()
	t.Setenv("PROXY_QUEUE_ENCRYPT_CREDENTIALS", "false")
	db := setupCheckerTestDB(t)
	if err := db.AutoMigrate(&domain.UserProxy{}); err != nil {
		t.Fatal(err)
	}
	server := miniredis.RunT(t)
	scripts := &scriptCounter{}
	client := redis.NewClient(&redis.Options{
		Addr: server.Addr(),
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			return &countedConn{Conn: conn, scripts: scripts}, err
		},
	})
	t.Cleanup(func() { _ = client.Close() })
	f := &ownerlessRouteFixture{
		runtime: NewRuntime(checkpace.NewPacer()), client: client, db: db, scripts: scripts, queries: &atomic.Int64{},
	}
	count := func(*gorm.DB) {
		number := f.queries.Add(1)
		if f.beforeQuery != nil {
			f.beforeQuery(number)
		}
	}
	if err := errors.Join(
		db.Callback().Query().Before("gorm:query").Register("test:count_queries", count),
		db.Callback().Row().Before("gorm:row").Register("test:count_rows", count),
	); err != nil {
		t.Fatal(err)
	}
	f.queue = proxyqueue.NewRedisProxyQueue(client, f.runtime.pace)
	originalQueue, originalLookup := proxyqueue.PublicProxyQueue, lookupCheckerWorkspace
	proxyqueue.PublicProxyQueue = *f.queue
	lookupCheckerWorkspace = func(uint) (*checkerconfig.Workspace, bool) { return nil, true }
	t.Cleanup(func() {
		proxyqueue.PublicProxyQueue = originalQueue
		lookupCheckerWorkspace = originalLookup
	})
	return f
}

// route stores a route in PostgreSQL and queues it with the given owners,
// which the settings snapshot does not know.
func (f *ownerlessRouteFixture) route(t *testing.T, ip string, owners ...uint) domain.Proxy {
	t.Helper()
	proxy := domain.Proxy{IP: ip, Port: 8080}
	if err := f.db.Create(&proxy).Error; err != nil {
		t.Fatal(err)
	}
	proxy.Hash = []byte("ownerless-" + ip)
	f.publish(t, proxy, true, owners...)
	return proxy
}

func (f *ownerlessRouteFixture) publish(t *testing.T, proxy domain.Proxy, now bool, owners ...uint) {
	t.Helper()
	proxy.Workspaces = nil
	for _, id := range owners {
		proxy.Workspaces = append(proxy.Workspaces, domain.Workspace{ID: id})
	}
	add := f.queue.AddToQueue
	if now {
		add = f.queue.AddToQueueNow
	}
	if err := add([]domain.Proxy{proxy}); err != nil {
		t.Fatal(err)
	}
}

func (f *ownerlessRouteFixture) manage(t *testing.T, proxyID uint64, owners ...uint) {
	t.Helper()
	for _, id := range owners {
		user := domain.User{ID: id, Email: string(rune('a'+id)) + "@example.com", Password: "password123"}
		if err := f.db.FirstOrCreate(&user, id).Error; err != nil {
			t.Fatal(err)
		}
		var workspaces int64
		if err := f.db.Model(&domain.Workspace{}).Where("id = ?", id).Count(&workspaces).Error; err != nil {
			t.Fatal(err)
		}
		if workspaces == 0 {
			createCheckerWorkspace(t, f.db, user)
		}
		if err := f.db.Create(&domain.UserProxy{WorkspaceID: id, ProxyID: proxyID}).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// claim dequeues the next route the way a worker does, up to the point where
// it learns the route has no owners.
func (f *ownerlessRouteFixture) claim(t *testing.T) domain.Proxy {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	proxy, _, err := f.queue.GetNextProxyContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proxy, _ = refreshProxyWorkspaces(proxy)
	if len(proxy.Workspaces) != 0 {
		t.Fatalf("claimed route kept owners %v", proxy.Workspaces)
	}
	return proxy
}

// settle hands a claimed route over and settles everything that waits.
func (f *ownerlessRouteFixture) settle(t *testing.T, ctx context.Context, claimed ...domain.Proxy) {
	t.Helper()
	for _, proxy := range claimed {
		f.runtime.ownerless.settle(ctx, proxy)
	}
	for {
		batch, more := f.runtime.ownerless.take()
		if len(batch) > 0 {
			f.runtime.ownerless.processBatch(ctx, batch)
			f.runtime.ownerless.release(batch)
		}
		if !more {
			return
		}
	}
}

func (f *ownerlessRouteFixture) payload(t *testing.T, proxy domain.Proxy) (string, bool) {
	t.Helper()
	raw, err := f.client.Get(context.Background(), "proxy:"+string(proxy.Hash)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw, true
}

func (f *ownerlessRouteFixture) assertRemoved(t *testing.T, proxy domain.Proxy, queueKey string) {
	t.Helper()
	if raw, ok := f.payload(t, proxy); ok {
		t.Fatalf("route is still stored: %s", raw)
	}
	if score, err := f.client.ZScore(context.Background(), queueKey, string(proxy.Hash)).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("route is still queued at %f, error %v", score, err)
	}
}

// assertKept checks that the route lists owners and that the claim's lease is
// exactly as it was.
func (f *ownerlessRouteFixture) assertKept(t *testing.T, claimed domain.Proxy, owners ...uint) {
	t.Helper()
	raw, ok := f.payload(t, claimed)
	if !ok {
		t.Fatal("route lost its payload")
	}
	var payload struct{ WorkspaceIDs []uint }
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload.WorkspaceIDs, owners) {
		t.Fatalf("queued owners = %v, want %v", payload.WorkspaceIDs, owners)
	}
	score, err := f.client.ZScore(context.Background(), claimed.QueueLease.QueueKey, string(claimed.Hash)).Result()
	if want := float64(claimed.QueueLease.ScoreMS) + 0.5; err != nil || score != want {
		t.Fatalf("lease score = %f, want %f, error %v", score, want, err)
	}
}

// A route nobody manages leaves the queue on its first claim, for pop.lua,
// mark.lua, settle.lua and one statement per batch.
func TestRouteWithoutOwnersLeavesTheQueueOnItsFirstClaim(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	// The first route loads the scripts into Redis' cache.
	f.route(t, "192.0.2.1", 7)
	f.settle(t, context.Background(), f.claim(t))

	const routes = 20
	for i := range routes {
		f.route(t, "192.0.2."+string(rune('a'+i)), 7)
	}
	f.scripts.count.Store(0)
	f.queries.Store(0)
	claimed := make([]domain.Proxy, routes)
	for i := range claimed {
		claimed[i] = f.claim(t)
	}
	f.settle(t, context.Background(), claimed...)
	for _, proxy := range claimed {
		f.assertRemoved(t, proxy, proxy.QueueLease.QueueKey)
	}
	if got := f.scripts.count.Load(); got != 3*routes {
		t.Fatalf("%d routes sent %d scripts, want pop.lua, mark.lua and settle.lua each", routes, got)
	}
	if got := f.queries.Load(); got != 1 {
		t.Fatalf("one batch issued %d database queries, want 1", got)
	}
	if f.runtime.ownerless.items != 0 || f.runtime.ownerless.bytes != 0 {
		t.Fatalf("settled claims are still charged: %d items, %d bytes", f.runtime.ownerless.items, f.runtime.ownerless.bytes)
	}
}

// A route that is still managed by its queued owners, which the snapshot does
// not know yet, keeps them and its lease: pop.lua, mark.lua and two statements.
func TestRouteStillManagedKeepsItsOwnersAndLease(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	f.route(t, "192.0.2.1", 7)
	f.settle(t, context.Background(), f.claim(t))

	queued := f.route(t, "192.0.2.2", 8, 7)
	f.manage(t, queued.ID, 7, 8)
	f.scripts.count.Store(0)
	f.queries.Store(0)
	claimed := f.claim(t)
	f.settle(t, context.Background(), claimed)
	f.assertKept(t, claimed, 8, 7)
	if scripts, queries := f.scripts.count.Load(), f.queries.Load(); scripts != 2 || queries != 2 {
		t.Fatalf("sent %d scripts and %d queries, want 2 and 2", scripts, queries)
	}
}

// A payload that lists the wrong owners gets the ones PostgreSQL has. Versions
// before this one could wipe the list of a route that still had an owner.
func TestWrongOwnerListIsRepaired(t *testing.T) {
	for name, queuedOwners := range map[string][]uint{"drifted": {9}, "one missing": {7}, "one too many": {7, 8, 9}} {
		t.Run(name, func(t *testing.T) {
			f := newOwnerlessRouteFixture(t)
			queued := f.route(t, "192.0.2.3", queuedOwners...)
			f.manage(t, queued.ID, 7, 8)
			claimed := f.claim(t)
			f.settle(t, context.Background(), claimed)
			f.assertKept(t, claimed, 7, 8)
		})
	}
	t.Run("wiped", func(t *testing.T) {
		f := newOwnerlessRouteFixture(t)
		queued := f.route(t, "192.0.2.3", 7)
		f.manage(t, queued.ID, 7)
		raw, _ := f.payload(t, queued)
		wiped := strings.Replace(raw, `,"WorkspaceIDs":[7]`, "", 1)
		if wiped == raw {
			t.Fatalf("no owner list in %s", raw)
		}
		if err := f.client.Set(context.Background(), "proxy:"+string(queued.Hash), wiped, 0).Err(); err != nil {
			t.Fatal(err)
		}
		claimed := f.claim(t)
		f.settle(t, context.Background(), claimed)
		f.assertKept(t, claimed, 7)
		// The route's lease is the worker's to complete or lose, as before.
		if err := f.queue.RequeueProxy(claimed, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	})
}

// One batch settles routes of every kind, each by its own owners.
func TestOneBatchSettlesEveryKindOfRoute(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	gone, equal, drifted := f.route(t, "192.0.2.4", 7), f.route(t, "192.0.2.5", 7), f.route(t, "192.0.2.6", 9)
	f.manage(t, equal.ID, 7)
	f.manage(t, drifted.ID, 7, 8)
	claimed := map[uint64]domain.Proxy{}
	for range 3 {
		proxy := f.claim(t)
		claimed[proxy.ID] = proxy
	}
	f.settle(t, context.Background(), claimed[gone.ID], claimed[equal.ID], claimed[drifted.ID])
	f.assertRemoved(t, gone, claimed[gone.ID].QueueLease.QueueKey)
	f.assertKept(t, claimed[equal.ID], 7)
	f.assertKept(t, claimed[drifted.ID], 7, 8)
}

// An import wins over the removal at every moment: before the mark, between
// the mark and the lookup, and between the lookup and the removal. The last
// case publishes the very bytes the claim read.
func TestImportDuringAClaimIsNeverLost(t *testing.T) {
	for name, owner := range map[string]uint{"other owner": 8, "identical bytes": 7} {
		for _, when := range []string{"before the mark", "before the lookup", "after the lookup"} {
			t.Run(name+", "+when, func(t *testing.T) {
				f := newOwnerlessRouteFixture(t)
				queued := f.route(t, "192.0.2.7", 7)
				claimed := f.claim(t)
				importRoute := func() {
					f.beforeQuery = nil
					f.manage(t, queued.ID, owner)
					f.publish(t, queued, false, owner)
				}
				switch when {
				case "before the mark":
					importRoute()
				case "before the lookup":
					f.beforeQuery = func(int64) { importRoute() }
				case "after the lookup":
					if err := f.db.Callback().Query().After("gorm:query").Register("test:import", func(tx *gorm.DB) {
						if tx.Statement.Table == "user_proxies" && f.beforeQuery != nil {
							importRoute()
						}
					}); err != nil {
						t.Fatal(err)
					}
					f.beforeQuery = func(int64) {}
				}
				f.settle(t, context.Background(), claimed)
				f.assertKept(t, claimed, owner)
			})
		}
	}
}

// A lookup that fails is never permission to change a route.
func TestOwnershipLookupFailureChangesNothing(t *testing.T) {
	t.Run("no database", func(t *testing.T) {
		f := newOwnerlessRouteFixture(t)
		f.route(t, "192.0.2.8", 7)
		claimed := f.claim(t)
		pg.DB = nil
		f.settle(t, context.Background(), claimed)
		f.assertKept(t, claimed, 7)
	})
	t.Run("owner list unreadable", func(t *testing.T) {
		f := newOwnerlessRouteFixture(t)
		queued := f.route(t, "192.0.2.9", 9)
		f.manage(t, queued.ID, 7)
		claimed := f.claim(t)
		if err := f.db.Callback().Row().Before("gorm:row").Register("test:fail", func(tx *gorm.DB) {
			_ = tx.AddError(errors.New("no rows for you"))
		}); err != nil {
			t.Fatal(err)
		}
		f.settle(t, context.Background(), claimed)
		f.assertKept(t, claimed, 9)
	})
}

// Canceled between any two steps, the settler stops, and the route is either
// removed as PostgreSQL said or still queued under its lease.
func TestCancellationBetweenStepsIsSafe(t *testing.T) {
	for name, cancelAt := range map[string]string{"after the mark": "query", "after the lookup": "lookup done"} {
		t.Run(name, func(t *testing.T) {
			f := newOwnerlessRouteFixture(t)
			f.route(t, "192.0.2.10", 7)
			claimed := f.claim(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cancelAt == "query" {
				f.beforeQuery = func(int64) { cancel() }
			} else if err := f.db.Callback().Query().After("gorm:query").Register("test:cancel", func(*gorm.DB) { cancel() }); err != nil {
				t.Fatal(err)
			}
			f.settle(t, ctx, claimed)
			f.assertKept(t, claimed, 7)
		})
	}
	t.Run("before the mark", func(t *testing.T) {
		f := newOwnerlessRouteFixture(t)
		f.route(t, "192.0.2.11", 7)
		claimed := f.claim(t)
		before, _ := f.payload(t, claimed)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.settle(t, ctx, claimed)
		f.assertKept(t, claimed, 7)
		if after, _ := f.payload(t, claimed); after != before || f.queries.Load() != 0 {
			t.Fatal("a canceled settler still worked")
		}
	})
}

// The worker hands a route over without waiting for the database, and a full
// settler turns routes away instead of holding the worker up.
func TestWorkerNeverWaitsForTheSettler(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	f.route(t, "192.0.2.12", 7)
	claimed := f.claim(t)
	release := make(chan struct{})
	entered := make(chan struct{})
	f.beforeQuery = func(int64) { close(entered); <-release }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.runtime.ownerless.run(ctx) }()
	f.runtime.ownerless.settle(ctx, claimed)
	<-entered

	started := time.Now()
	for range 2 * ownerlessMaxItems {
		f.runtime.ownerless.settle(ctx, claimed)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("handing routes to a blocked settler took %v", took)
	}
	if got := f.runtime.ownerless.items; got != ownerlessMaxItems {
		t.Fatalf("the settler holds %d claims, want its limit of %d with the batch in flight", got, ownerlessMaxItems)
	}
	cancel()
	close(release)
	<-done
}

// The limits count a claim until its batch is done, under concurrent workers.
func TestSettlerLimitsHoldUnderConcurrency(t *testing.T) {
	for name, test := range map[string]struct{ payload, want int }{
		"items": {100, ownerlessMaxItems},
		"bytes": {200 << 10, ownerlessMaxBytes / (2 * 200 << 10)},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOwnerlessSettler()
			claim := proxyqueue.Claim{Payload: strings.Repeat("x", test.payload)}
			var admitted atomic.Int64
			fill := func() {
				var workers sync.WaitGroup
				for range 16 {
					workers.Go(func() {
						for range test.want {
							if s.admit(claim) {
								admitted.Add(1)
							}
						}
					})
				}
				workers.Wait()
			}
			fill()
			if got := admitted.Load(); got != int64(test.want) {
				t.Fatalf("admitted %d claims, want %d", got, test.want)
			}
			batch, _ := s.take()
			fill()
			if got := admitted.Load(); got != int64(test.want) {
				t.Fatal("a batch in flight freed its room early")
			}
			s.release(batch)
			fill()
			if got := admitted.Load(); got != int64(test.want+len(batch)) {
				t.Fatalf("admitted %d claims after %d were released, want %d", got, len(batch), test.want+len(batch))
			}
		})
	}
}

// A worker settles an oversized payload itself. A second one at the same time
// is left to its lease, and normal routes are not affected.
func TestOversizedPayloadIsSettledByItsWorker(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	owners := make([]uint, 60_000)
	for i := range owners {
		owners[i] = uint(100_000 + i)
	}
	f.route(t, "192.0.2.13", owners...)
	f.route(t, "192.0.2.14", owners...)
	first, second := f.claim(t), f.claim(t)
	if size := len(first.QueueLease.Payload); size <= ownerlessMaxPayload {
		t.Fatalf("payload has %d bytes", size)
	}
	f.beforeQuery = func(number int64) {
		if number == 1 {
			f.runtime.ownerless.settle(context.Background(), second)
		}
	}
	f.runtime.ownerless.settle(context.Background(), first)
	f.assertRemoved(t, first, first.QueueLease.QueueKey)
	f.assertKept(t, second, owners...)
	if f.queries.Load() != 1 || f.runtime.ownerless.items != 0 {
		t.Fatalf("%d queries, %d waiting claims", f.queries.Load(), f.runtime.ownerless.items)
	}
}

// Batches hold at most 1,024 claims, and everything that waits is settled.
func TestSettlerLoopDrainsABacklogInBatches(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	const routes = ownerlessBatchMaxItems + 10
	queued := make([]domain.Proxy, routes)
	for i := range queued {
		queued[i] = domain.Proxy{
			ID: uint64(i + 1), IP: "192.0.2.1", Port: 80, Hash: []byte{byte(i >> 8), byte(i), 'r'},
			Workspaces: []domain.Workspace{{ID: 7}},
		}
	}
	if err := f.queue.AddToQueueNow(queued); err != nil {
		t.Fatal(err)
	}
	for range queued {
		f.runtime.ownerless.settle(context.Background(), f.claim(t))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.runtime.RunBatchers(ctx) }()
	waitUntilNoPayloads(t, f.client)
	cancel()
	<-done
	if got := f.queries.Load(); got != 2 {
		t.Fatalf("%d claims took %d lookups, want 2", routes, got)
	}
}

// The worker loop drains a queue of routes without owners and keeps running.
func TestWorkerDrainsRoutesWithoutOwners(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	for _, ip := range []string{"192.0.2.20", "192.0.2.21", "192.0.2.22"} {
		f.route(t, ip, 7)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	loops.Go(func() { f.runtime.RunBatchers(ctx) })
	loops.Go(func() { f.runtime.work(ctx) })
	waitUntilNoPayloads(t, f.client)
	f.route(t, "192.0.2.23", 9)
	waitUntilNoPayloads(t, f.client)
	cancel()
	loops.Wait()
}

// The owner query's timeout does not cut the repair's Redis commands short.
func TestRepairOutlivesItsQueryTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the query timeout")
	}
	f := newOwnerlessRouteFixture(t)
	queued := f.route(t, "192.0.2.25", 9)
	f.manage(t, queued.ID, 7, 8)
	claimed := f.claim(t)
	if err := f.db.Callback().Row().Before("gorm:row").Register("test:slow", func(tx *gorm.DB) {
		// The rows arrive, but only when the query's time is up.
		<-tx.Statement.Context.Done()
		tx.Statement.Context = context.Background()
	}); err != nil {
		t.Fatal(err)
	}
	f.settle(t, context.Background(), claimed)
	f.assertKept(t, claimed, 7, 8)
}

// The same steps on PostgreSQL: it binds the IDs and streams the owners.
func TestSettlerOnPostgres(t *testing.T) {
	db := testdb.OpenPostgres(t)
	f := newOwnerlessRouteFixture(t)
	f.db, pg.DB = db, db
	gone, paused := f.route(t, "192.0.2.4", 7), f.route(t, "192.0.2.5", 7)
	equal, drifted := f.route(t, "192.0.2.6", 8, 7), f.route(t, "192.0.2.7", 9)
	f.manage(t, paused.ID, 7)
	f.manage(t, equal.ID, 7, 8)
	f.manage(t, drifted.ID, 7, 8)
	if err := db.Model(&domain.UserProxy{}).Where("proxy_id = ?", paused.ID).Update("state", domain.ManagedProxyStatePaused).Error; err != nil {
		t.Fatal(err)
	}
	claimed := map[uint64]domain.Proxy{}
	for range 4 {
		proxy := f.claim(t)
		claimed[proxy.ID] = proxy
	}
	f.settle(t, context.Background(), claimed[gone.ID], claimed[paused.ID], claimed[equal.ID], claimed[drifted.ID])
	f.assertRemoved(t, gone, claimed[gone.ID].QueueLease.QueueKey)
	f.assertRemoved(t, paused, claimed[paused.ID].QueueLease.QueueKey)
	f.assertKept(t, claimed[equal.ID], 8, 7)
	f.assertKept(t, claimed[drifted.ID], 7, 8)
}

// An owner's point that passes while the settler leaves a lease to expire is
// skipped: it is neither checked late nor charged.
func TestPointInsideAnAbandonedLeaseIsSkipped(t *testing.T) {
	now := time.Now()
	r := withPace(paceFor(now, every(1, time.Hour)))
	proxy := domain.Proxy{ID: 5, Workspaces: []domain.Workspace{{ID: 1}}}
	point := r.pace.FirstRouteCheck(r.pace.Current(), proxy.ID, proxy.Workspaces, now)
	if due, _ := selectDue(r, proxy, point); !due.Any {
		t.Fatal("the owner is not due at its point")
	}
	expired := point.Add(4 * time.Minute)
	due, cycle := selectDue(r, proxy, expired)
	if due.Any {
		t.Fatal("a skipped point was checked when its lease expired")
	}
	if next := nextRouteCheck(cycle, proxy.Workspaces, due, nil, expired); !next.Equal(point.Add(time.Hour)) {
		t.Fatalf("next check %s after the skipped point, want one hour", next.Sub(point))
	}
}

// Canceled while a whole batch waits, the settler takes nothing.
func TestCanceledSettlerDoesNotTakeAFullBatch(t *testing.T) {
	s := newOwnerlessSettler()
	for range ownerlessBatchMaxItems {
		s.admit(proxyqueue.Claim{Payload: "x"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.waitForBatch(ctx) {
		t.Fatal("a canceled settler went on to settle a batch")
	}
}

// Stopping the batchers does not wait for claims the settler holds.
func TestStoppedSettlerReturnsAtOnce(t *testing.T) {
	f := newOwnerlessRouteFixture(t)
	f.route(t, "192.0.2.24", 7)
	claimed := f.claim(t)
	f.runtime.ownerless.settle(context.Background(), claimed)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.runtime.RunBatchers(ctx)
	f.assertKept(t, claimed, 7)
	if f.queries.Load() != 0 {
		t.Fatal("a stopped settler still queried the database")
	}
}

func waitUntilNoPayloads(t *testing.T, client *redis.Client) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		keys, err := client.Keys(context.Background(), "proxy:*").Result()
		if err != nil {
			t.Fatal(err)
		}
		if len(keys) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d routes without owners are still queued", len(keys))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// scriptCounter counts the EVALSHA commands a client writes. The settler's view
// of the client does not run hooks, so this counts them on the connection.
type scriptCounter struct{ count atomic.Int64 }

type countedConn struct {
	net.Conn
	scripts *scriptCounter
}

func (c *countedConn) Write(data []byte) (int, error) {
	c.scripts.count.Add(int64(bytes.Count(data, []byte("$7\r\nevalsha\r\n"))))
	return c.Conn.Write(data)
}
