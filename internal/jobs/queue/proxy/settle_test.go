package proxyqueue

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"maglane/internal/domain"

	"github.com/redis/go-redis/v9"
)

func claimNext(t *testing.T, queue *RedisProxyQueue) (domain.Proxy, Claim) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	proxy, _, err := queue.GetNextProxyContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	claim, ok := ClaimOf(proxy)
	if !ok {
		t.Fatal("a dequeued route has no claim")
	}
	return proxy, claim
}

// queueAndClaim queues the route and claims it.
func queueAndClaim(t *testing.T, queue *RedisProxyQueue, proxy domain.Proxy) (domain.Proxy, Claim) {
	t.Helper()
	if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
		t.Fatal(err)
	}
	return claimNext(t, queue)
}

func markOne(t *testing.T, queue *RedisProxyQueue, marker *ClaimMarker, claim Claim) MarkedClaim {
	t.Helper()
	marked, err := queue.MarkClaims(context.Background(), marker, []Claim{claim})
	if err != nil || len(marked) != 1 {
		t.Fatalf("marked %d claims, error %v", len(marked), err)
	}
	return marked[0]
}

func settleOne(t *testing.T, queue *RedisProxyQueue, settlement Settlement) {
	t.Helper()
	if err := queue.SettleClaims(context.Background(), []Settlement{settlement}); err != nil {
		t.Fatal(err)
	}
}

func storedPayload(t *testing.T, client *redis.Client, proxy domain.Proxy) string {
	t.Helper()
	raw, err := client.Get(context.Background(), proxyKeyPrefix+string(proxy.Hash)).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		t.Fatal(err)
	}
	return raw
}

func leaseScore(t *testing.T, client *redis.Client, claim Claim) float64 {
	t.Helper()
	score, err := client.ZScore(context.Background(), claim.queueKey, claim.member).Result()
	if errors.Is(err, redis.Nil) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return score
}

// popAt claims the first due route as a worker whose clock shows now.
func popAt(t *testing.T, queue *RedisProxyQueue, client *redis.Client, now int64) domain.Proxy {
	t.Helper()
	raw, err := queue.popScript.Run(context.Background(), client, []string{proxyQueueHeadKey},
		now, processingLease.Milliseconds(), proxyKeyPrefix).Result()
	if err != nil {
		t.Fatal(err)
	}
	result, err := parseProxyPopResult(raw)
	if err != nil || !result.Found {
		t.Fatalf("nothing claimed at %d: %+v, error %v", now, result, err)
	}
	var payload queuedProxy
	if err := json.Unmarshal([]byte(result.ProxyJSON), &payload); err != nil {
		t.Fatal(err)
	}
	proxy, err := payload.toDomainProxy()
	if err != nil {
		t.Fatal(err)
	}
	proxy.QueueLease = &domain.ProxyQueueLease{
		ScoreMS: now + processingLease.Milliseconds(), QueueKey: result.QueueKey, Payload: result.ProxyJSON,
	}
	return proxy
}

func TestMarksAreWhitespaceAndNeverRepeat(t *testing.T) {
	seen := map[string]bool{}
	for _, marker := range []*ClaimMarker{NewClaimMarker(), NewClaimMarker()} {
		for range 1000 {
			mark := marker.next()
			if len(mark) != 64 || strings.Trim(mark, jsonWhitespace) != "" {
				t.Fatalf("mark %q is not 64 characters of JSON whitespace", mark)
			}
			if seen[mark] {
				t.Fatal("a mark repeated")
			}
			seen[mark] = true
		}
	}
}

// The mark changes no byte of the payload's content, keeps the lease, replaces
// an earlier claim's mark, and no reader sees it.
func TestMarkKeepsPayloadContentAndLease(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	proxy.ID, proxy.Username, proxy.Password = math.MaxUint64, "user \n", "pass\t"
	worker, claim := queueAndClaim(t, queue, proxy)
	marker := NewClaimMarker()
	first := markOne(t, queue, marker, claim)
	if got := storedPayload(t, client, proxy); got != first.marked || got == claim.Payload || strings.TrimRight(got, jsonWhitespace) != claim.Payload {
		t.Fatalf("marked payload %q, want %q and a mark", got, claim.Payload)
	}
	if got := leaseScore(t, client, claim); got != float64(claim.scoreMS)+leaseScoreMarker {
		t.Fatalf("marking moved the lease to %f", got)
	}
	if err := queue.RequeueProxy(worker, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if got := storedPayload(t, client, proxy); got != first.marked {
		t.Fatal("a normal requeue rewrote the payload")
	}

	again, second := claimNext(t, queue)
	if again.ID != proxy.ID || again.Username != proxy.Username || again.Password != proxy.Password {
		t.Fatalf("a reader saw the mark: %+v", again)
	}
	marked := markOne(t, queue, marker, second)
	if len(marked.marked) != len(first.marked) || marked.marked == first.marked {
		t.Fatalf("the second mark did not replace the first: %d and %d bytes", len(first.marked), len(marked.marked))
	}
	if got := storedPayload(t, client, proxy); got != marked.marked {
		t.Fatalf("stored %q, want %q", got, marked.marked)
	}
}

func TestMarkRefusesALostLeaseOrAChangedPayload(t *testing.T) {
	for name, change := range map[string]func(*RedisProxyQueue, domain.Proxy, domain.Proxy) error{
		"completed": func(q *RedisProxyQueue, worker, _ domain.Proxy) error {
			return q.RequeueProxy(worker, time.Now().Add(time.Hour))
		},
		"taken by an explicit requeue": func(q *RedisProxyQueue, _, route domain.Proxy) error {
			return q.AddToQueueNow([]domain.Proxy{route})
		},
		"owners imported": func(q *RedisProxyQueue, _, route domain.Proxy) error {
			route.Workspaces = []domain.Workspace{{ID: 2}}
			return q.AddToQueue([]domain.Proxy{route})
		},
		"removed": func(q *RedisProxyQueue, worker, _ domain.Proxy) error {
			return q.RemoveFromQueue([]domain.Proxy{worker})
		},
	} {
		t.Run(name, func(t *testing.T) {
			queue, client, proxy := queueConcurrencyFixture(t)
			worker, claim := queueAndClaim(t, queue, proxy)
			if err := change(queue, worker, proxy); err != nil {
				t.Fatal(err)
			}
			before := storedPayload(t, client, proxy)
			marked, err := queue.MarkClaims(context.Background(), NewClaimMarker(), []Claim{claim})
			if err != nil || len(marked) != 0 || storedPayload(t, client, proxy) != before {
				t.Fatalf("marked %d stale claims, error %v", len(marked), err)
			}
		})
	}
}

func TestSettleRemovesTheWholeRoute(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	_, claim := queueAndClaim(t, queue, proxy)
	settlement := Settlement{Claim: markOne(t, queue, NewClaimMarker(), claim)}
	settleOne(t, queue, settlement)
	// A replay of the removal finds nothing to do.
	settleOne(t, queue, settlement)
	if storedPayload(t, client, proxy) != "" || leaseScore(t, client, claim) != 0 {
		t.Fatal("the removed route left its payload or its queue entry")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	if _, _, err := queue.GetNextProxyContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the queue still hands the route out: %v", err)
	}
	if n, err := client.ZCard(context.Background(), proxyQueueHeadKey).Result(); err != nil || n != 0 {
		// pop.lua drops the head of an emptied shard once it is due.
		if at, _ := client.ZScore(context.Background(), proxyQueueHeadKey, claim.queueKey).Result(); n != 1 || at > float64(claim.scoreMS)+leaseScoreMarker {
			t.Fatalf("the head index hides the shard until %f: n=%d, error %v", at, n, err)
		}
	}
	// A later import of the route starts over.
	if again, _ := queueAndClaim(t, queue, proxy); again.ID != proxy.ID {
		t.Fatalf("the route could not be queued again: %+v", again)
	}
}

// Whatever is published after the mark wins over the removal and over the
// repair, even if it stores the bytes the claim read.
func TestSettleRefusesAnythingPublishedAfterTheMark(t *testing.T) {
	publish := func(t *testing.T, q *RedisProxyQueue, route domain.Proxy, owner uint) {
		t.Helper()
		route.Workspaces = []domain.Workspace{{ID: owner}}
		if err := q.AddToQueue([]domain.Proxy{route}); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(*testing.T, *RedisProxyQueue, domain.Proxy){
		"identical import": func(t *testing.T, q *RedisProxyQueue, route domain.Proxy) { publish(t, q, route, 1) },
		"other owner":      func(t *testing.T, q *RedisProxyQueue, route domain.Proxy) { publish(t, q, route, 2) },
		"there and back": func(t *testing.T, q *RedisProxyQueue, route domain.Proxy) {
			publish(t, q, route, 2)
			publish(t, q, route, 1)
		},
		"explicit requeue": func(t *testing.T, q *RedisProxyQueue, route domain.Proxy) {
			if err := q.AddToQueueNow([]domain.Proxy{route}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, replacement := range []string{"", `{"ID":1}`} {
			t.Run(fmt.Sprintf("%s, replacement %q", name, replacement), func(t *testing.T) {
				queue, client, proxy := queueConcurrencyFixture(t)
				_, claim := queueAndClaim(t, queue, proxy)
				marked := markOne(t, queue, NewClaimMarker(), claim)
				change(t, queue, proxy)
				payload, score := storedPayload(t, client, proxy), leaseScore(t, client, claim)
				settleOne(t, queue, Settlement{Claim: marked, Payload: replacement})
				if storedPayload(t, client, proxy) != payload || leaseScore(t, client, claim) != score || payload == "" || score == 0 {
					t.Fatal("settling changed a route that was published after its mark")
				}
			})
		}
	}
}

// A settlement of an earlier claim can arrive late. It needs its own lease and
// its own mark, so it does not act on the claim that followed.
func TestLateSettlementDoesNotActOnALaterClaim(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	marker := NewClaimMarker()
	if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	earlier, _ := ClaimOf(popAt(t, queue, client, now))
	old := markOne(t, queue, marker, earlier)
	// The lease expires; a later claim reads the payload with the old mark.
	later, _ := ClaimOf(popAt(t, queue, client, now+processingLease.Milliseconds()+1))
	settleOne(t, queue, Settlement{Claim: old})
	if storedPayload(t, client, proxy) != old.marked {
		t.Fatal("a late removal acted on the next claim's lease")
	}
	current := markOne(t, queue, marker, later)
	// Even with the old lease score restored, the old mark is gone.
	if err := client.ZAdd(context.Background(), earlier.queueKey, redis.Z{Score: float64(earlier.scoreMS) + leaseScoreMarker, Member: earlier.member}).Err(); err != nil {
		t.Fatal(err)
	}
	settleOne(t, queue, Settlement{Claim: old})
	if storedPayload(t, client, proxy) != current.marked {
		t.Fatal("a late removal acted on the next claim's mark")
	}
}

// Two claims in the same millisecond have the same lease score, so a late mark
// of the first can land on the second. No settlement of a route that keeps an
// owner may take the second worker's lease away.
func TestSettlingNeverEndsASameMillisecondLease(t *testing.T) {
	for name, settle := range map[string]func(*RedisProxyQueue, MarkedClaim) error{
		"nothing to change or lookup failed": func(*RedisProxyQueue, MarkedClaim) error { return nil },
		"owners repaired": func(q *RedisProxyQueue, claim MarkedClaim) error {
			payload, err := claim.PayloadForOwners([]uint{1, 2})
			if err != nil {
				return err
			}
			return q.SettleClaims(context.Background(), []Settlement{{Claim: claim, Payload: payload}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			queue, client, proxy := queueConcurrencyFixture(t)
			now := time.Now().UnixMilli()
			if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
				t.Fatal(err)
			}
			first, _ := ClaimOf(popAt(t, queue, client, now))
			if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
				t.Fatal(err)
			}
			second := popAt(t, queue, client, now)
			if second.QueueLease.ScoreMS != first.scoreMS {
				t.Fatal("the claims do not share a score")
			}
			if err := settle(queue, markOne(t, queue, NewClaimMarker(), first)); err != nil {
				t.Fatal(err)
			}
			next := time.UnixMilli(now).Add(time.Hour)
			if err := queue.RequeueProxy(second, next); err != nil {
				t.Fatalf("the second worker lost its lease: %v", err)
			}
			if got := leaseScore(t, client, first); got != float64(next.UnixMilli()) {
				t.Fatalf("the second worker's due time is %f, want %d", got, next.UnixMilli())
			}
			if storedPayload(t, client, proxy) == "" {
				t.Fatal("the route lost its payload")
			}
		})
	}
}

// Two claims in the same millisecond, and the first one's mark lands on the
// second. What the second worker then does is refused or merged, never lost.
func TestSameMillisecondClaimAfterTheMark(t *testing.T) {
	collide := func(t *testing.T) (*RedisProxyQueue, *redis.Client, domain.Proxy, MarkedClaim) {
		queue, client, proxy := queueConcurrencyFixture(t)
		proxy.Workspaces = []domain.Workspace{{ID: 1}, {ID: 2}, {ID: 3}}
		now := time.Now().UnixMilli()
		claims := make([]domain.Proxy, 2)
		for i := range claims {
			if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
				t.Fatal(err)
			}
			claims[i] = popAt(t, queue, client, now)
		}
		first, _ := ClaimOf(claims[0])
		return queue, client, claims[1], markOne(t, queue, NewClaimMarker(), first)
	}
	t.Run("unowned, so the route is gone", func(t *testing.T) {
		queue, client, second, marked := collide(t)
		settleOne(t, queue, Settlement{Claim: marked})
		if err := queue.RequeueProxy(second, time.Now()); !errors.Is(err, ErrProxyLeaseLost) {
			t.Fatalf("requeueing a removed route: %v", err)
		}
		if storedPayload(t, client, second) != "" || leaseScore(t, client, marked.Claim) != 0 {
			t.Fatal("the second worker brought the route back")
		}
	})
	t.Run("the second worker's removal is refused", func(t *testing.T) {
		queue, client, second, marked := collide(t)
		if err := queue.RemoveFromQueue([]domain.Proxy{second}); !errors.Is(err, ErrProxyLeaseLost) {
			t.Fatalf("removing a marked route: %v", err)
		}
		if storedPayload(t, client, second) != marked.marked || leaseScore(t, client, marked.Claim) == 0 {
			t.Fatal("a refused removal changed the route")
		}
	})
	t.Run("the second worker's owner change merges with a repair", func(t *testing.T) {
		queue, client, second, marked := collide(t)
		payload, err := marked.PayloadForOwners([]uint{1, 2})
		if err != nil {
			t.Fatal(err)
		}
		settleOne(t, queue, Settlement{Claim: marked, Payload: payload})
		second.Workspaces = []domain.Workspace{{ID: 1}, {ID: 3}}
		if err := queue.RequeueProxyWithPayload(second, time.Now()); err != nil {
			t.Fatal(err)
		}
		var got queuedProxy
		if err := json.Unmarshal([]byte(storedPayload(t, client, second)), &got); err != nil || !reflect.DeepEqual(got.WorkspaceIDs, []uint{1}) {
			t.Fatalf("owners %v, error %v", got.WorkspaceIDs, err)
		}
	})
}

// Migrating a marked payload drops the mark, and the claim can be marked again.
func TestMigrationDropsTheMark(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	configureProxyQueueEncryption(t)
	proxy.Username, proxy.Password = "user", "secret"
	t.Setenv(envEncryptQueueCredentials, "true")
	_, claim := queueAndClaim(t, queue, proxy)
	markOne(t, queue, NewClaimMarker(), claim)
	// The lease expires, and the instance now stores credentials as plaintext.
	t.Setenv(envEncryptQueueCredentials, "false")
	past := float64(time.Now().Add(-time.Minute).UnixMilli()) + leaseScoreMarker
	if err := errors.Join(
		client.ZAdd(context.Background(), claim.queueKey, redis.Z{Score: past, Member: claim.member}).Err(),
		client.ZAdd(context.Background(), proxyQueueHeadKey, redis.Z{Score: past, Member: claim.queueKey}).Err(),
	); err != nil {
		t.Fatal(err)
	}
	worker, again := claimNext(t, queue)
	raw := storedPayload(t, client, proxy)
	if raw != again.Payload || raw == claim.Payload || strings.Trim(raw, jsonWhitespace) != raw || worker.Password != "secret" {
		t.Fatalf("migrated payload %q", raw)
	}
	settleOne(t, queue, Settlement{Claim: markOne(t, queue, NewClaimMarker(), again)})
	if storedPayload(t, client, proxy) != "" {
		t.Fatal("the migrated route was not removed")
	}
}

// A lease nobody settles is claimed again after it expires, mark included.
func TestMarkedClaimIsRecoveredWhenItsLeaseExpires(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	claim, _ := ClaimOf(popAt(t, queue, client, now))
	marked := markOne(t, queue, NewClaimMarker(), claim)
	recovered := popAt(t, queue, client, now+processingLease.Milliseconds()+1)
	if recovered.ID != proxy.ID || recovered.QueueLease.Payload != marked.marked {
		t.Fatalf("recovered %+v", recovered)
	}
}

// A payload that differs from the worker's copy only by the mark is the same
// payload: merging it would pass its ID through cjson, which rounds large ones.
func TestCompletionIgnoresTheMarkWhenItLooksForAnImport(t *testing.T) {
	const large = uint64(9007199254740993)
	for name, markStored := range map[string]bool{"mark in the worker's copy": false, "mark in the stored payload": true} {
		t.Run(name, func(t *testing.T) {
			queue, client, proxy := queueConcurrencyFixture(t)
			proxy.ID, proxy.Workspaces = large, []domain.Workspace{{ID: 1}, {ID: 2}}
			now := time.Now().UnixMilli()
			if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
				t.Fatal(err)
			}
			worker := popAt(t, queue, client, now)
			claim, _ := ClaimOf(worker)
			markOne(t, queue, NewClaimMarker(), claim)
			if !markStored {
				worker = popAt(t, queue, client, now+processingLease.Milliseconds()+1)
				if err := queue.AddToQueue([]domain.Proxy{proxy}); err != nil {
					t.Fatal(err)
				}
			}
			worker.Workspaces = worker.Workspaces[:1]
			if err := queue.RequeueProxyWithPayload(worker, time.UnixMilli(now)); err != nil {
				t.Fatal(err)
			}
			raw := storedPayload(t, client, proxy)
			var got queuedProxy
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatalf("%v in %s", err, raw)
			}
			if got.ID != large || !reflect.DeepEqual(got.WorkspaceIDs, []uint{1}) || strings.Trim(raw, jsonWhitespace) != raw {
				t.Fatalf("stored %s", raw)
			}
		})
	}
}

// The merge of a real import still drops the mark.
func TestCompletionMergesAnImportIntoAMarkedClaim(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	proxy.Workspaces = []domain.Workspace{{ID: 1}, {ID: 2}}
	now := time.Now().UnixMilli()
	if err := queue.AddToQueueNow([]domain.Proxy{proxy}); err != nil {
		t.Fatal(err)
	}
	claim, _ := ClaimOf(popAt(t, queue, client, now))
	markOne(t, queue, NewClaimMarker(), claim)
	worker := popAt(t, queue, client, now+processingLease.Milliseconds()+1)
	imported := proxy
	imported.Workspaces = append(imported.Workspaces, domain.Workspace{ID: 3})
	if err := queue.AddToQueue([]domain.Proxy{imported}); err != nil {
		t.Fatal(err)
	}
	worker.Workspaces = worker.Workspaces[:1]
	if err := queue.RequeueProxyWithPayload(worker, time.UnixMilli(now)); err != nil {
		t.Fatal(err)
	}
	raw := storedPayload(t, client, proxy)
	var got queuedProxy
	if err := json.Unmarshal([]byte(raw), &got); err != nil || !reflect.DeepEqual(got.WorkspaceIDs, []uint{1, 3}) || strings.Trim(raw, jsonWhitespace) != raw {
		t.Fatalf("stored %s, error %v", raw, err)
	}
}

func TestPayloadForOwners(t *testing.T) {
	const large = `"ID":18446744073709551615,"IP":"192.0.2.1","Port":80`
	for name, test := range map[string]struct {
		payload string
		owners  []uint
		want    []uint
	}{
		"same owners":             {`{` + large + `,"WorkspaceIDs":[1,2]}`, []uint{1, 2}, nil},
		"other order and repeats": {`{` + large + `,"WorkspaceIDs":[2,0,1,2]}`, []uint{1, 2}, nil},
		"mark":                    {`{` + large + `,"WorkspaceIDs":[1]}` + NewClaimMarker().next(), []uint{1}, nil},
		"wiped":                   {`{` + large + `}`, []uint{7}, []uint{7}},
		"missing owner":           {`{` + large + `,"WorkspaceIDs":[1]}`, []uint{1, 2}, []uint{1, 2}},
		"surplus owner":           {`{` + large + `,"WorkspaceIDs":[1,2]}`, []uint{2}, []uint{2}},
		"legacy IDs":              {`{` + large + `,"UserIDs":[1]}`, []uint{1}, nil},
		"legacy IDs replaced":     {`{` + large + `,"UserIDs":[1]}`, []uint{2}, []uint{2}},
		"legacy users":            {`{` + large + `,"Users":[{"ID":1}]}`, []uint{1}, nil},
		"legacy users replaced":   {`{` + large + `,"Users":[{"ID":1}]}`, []uint{2}, []uint{2}},
		"encrypted credentials":   {`{` + large + `,"UsernameEncrypted":"not/valid+cipher=","PasswordEncrypted":"x","Hash":"AAH/"}`, []uint{2}, []uint{2}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Claim{Payload: test.payload}.PayloadForOwners(test.owners)
			if err != nil {
				t.Fatal(err)
			}
			if test.want == nil {
				if got != "" {
					t.Fatalf("equal owners were rewritten: %s", got)
				}
				return
			}
			var before, after queuedProxy
			if err := errors.Join(json.Unmarshal([]byte(test.payload), &before), json.Unmarshal([]byte(got), &after)); err != nil {
				t.Fatal(err)
			}
			before.WorkspaceIDs, before.UserIDs, before.Users = test.want, nil, nil
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("got %s", got)
			}
		})
	}
}

// Legacy payloads are migrated by the claim, so the claim that reaches the
// marker names the migrated payload and member.
func TestMigratedLegacyClaimCanBeMarked(t *testing.T) {
	queue, client, proxy := queueConcurrencyFixture(t)
	legacy, err := json.Marshal(queuedProxy{Version: 2, ID: 5, IP: "192.0.2.5", Port: 80, Hash: proxy.Hash, UserIDs: []uint{4}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROXY_ENCRYPTION_KEY", "settle-test-key")
	ctx := context.Background()
	if err := errors.Join(
		client.Set(ctx, proxyKeyPrefix+string(proxy.Hash), legacy, 0).Err(),
		client.ZAdd(ctx, legacyQueueKey, redis.Z{Score: 1, Member: string(proxy.Hash)}).Err(),
		client.ZAdd(ctx, proxyQueueHeadKey, redis.Z{Score: 1, Member: legacyQueueKey}).Err(),
	); err != nil {
		t.Fatal(err)
	}
	worker, claim := claimNext(t, queue)
	marked := markOne(t, queue, NewClaimMarker(), claim)
	settleOne(t, queue, Settlement{Claim: marked})
	if storedPayload(t, client, worker) != "" || leaseScore(t, client, claim) != 0 {
		t.Fatal("the migrated route was not removed")
	}
}

func queueMany(t *testing.T, queue *RedisProxyQueue, count int, password string) []Claim {
	t.Helper()
	routes := make([]domain.Proxy, count)
	for i := range routes {
		routes[i] = domain.Proxy{
			ID: uint64(i + 1), IP: "192.0.2.1", Port: 80, Password: password,
			Hash: []byte("route-" + strconv.Itoa(i)), Workspaces: []domain.Workspace{{ID: 1}},
		}
	}
	if err := queue.AddToQueueNow(routes); err != nil {
		t.Fatal(err)
	}
	claims := make([]Claim, count)
	for i := range claims {
		_, claims[i] = claimNext(t, queue)
	}
	return claims
}

func TestSettlingPipelinesAreBounded(t *testing.T) {
	const large = 400 << 10
	for name, test := range map[string]struct {
		sizes []int
		want  []int
	}{
		"by commands": {make([]int, 501), []int{500, 501}},
		"by bytes":    {[]int{large, large, large, large, large}, []int{2, 4, 5}},
		"one too big": {[]int{1, 3 << 20, 1}, []int{1, 2, 3}},
	} {
		calls := make([]scriptCall, len(test.sizes))
		for i, size := range test.sizes {
			calls[i].size = size
		}
		var ends []int
		for start := 0; start < len(calls); start = ends[len(ends)-1] {
			ends = append(ends, pipelineEnd(calls, start))
		}
		if !reflect.DeepEqual(ends, test.want) {
			t.Errorf("%s: pipelines end at %v, want %v", name, ends, test.want)
		}
	}
}

// Every claim is marked and settled when a batch needs several pipelines.
func TestSettlingCoversEveryPipeline(t *testing.T) {
	queue, client, _ := queueConcurrencyFixture(t)
	claims := queueMany(t, queue, 2*settlePipelineMaxOps+1, "")
	marked, err := queue.MarkClaims(context.Background(), NewClaimMarker(), claims)
	if err != nil || len(marked) != len(claims) {
		t.Fatalf("marked %d of %d, error %v", len(marked), len(claims), err)
	}
	settlements := make([]Settlement, len(marked))
	for i, claim := range marked {
		settlements[i].Claim = claim
	}
	if err := queue.SettleClaims(context.Background(), settlements); err != nil {
		t.Fatal(err)
	}
	for _, claim := range claims {
		if leaseScore(t, client, claim) != 0 {
			t.Fatal("a route was not removed")
		}
	}
}

// A cold script cache costs one more round and runs every command once.
func TestSettlingLoadsMissingScripts(t *testing.T) {
	queue, client, _ := queueConcurrencyFixture(t)
	claims := queueMany(t, queue, 3, "")
	ctx := context.Background()
	if err := client.ScriptFlush(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	marked, err := queue.MarkClaims(ctx, NewClaimMarker(), claims)
	if err != nil || len(marked) != 3 {
		t.Fatalf("marked %d, error %v", len(marked), err)
	}
	if err := client.ScriptFlush(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	settlements := make([]Settlement, 0, len(marked))
	for _, claim := range marked {
		settlements = append(settlements, Settlement{Claim: claim})
	}
	if err := queue.SettleClaims(ctx, settlements); err != nil {
		t.Fatal(err)
	}
	for _, claim := range claims {
		if leaseScore(t, client, claim) != 0 {
			t.Fatal("a route was not removed")
		}
	}
}

// An error of one command says nothing about the others in its pipeline.
func TestOneFailedCommandKeepsTheOthers(t *testing.T) {
	queue, client, _ := queueConcurrencyFixture(t)
	claims := queueMany(t, queue, 3, "")
	ctx := context.Background()
	if err := client.HSet(ctx, "wrong-type", "a", "b").Err(); err != nil {
		t.Fatal(err)
	}
	broken := claims[1]
	broken.queueKey = "wrong-type"
	marked, err := queue.MarkClaims(ctx, NewClaimMarker(), []Claim{claims[0], broken, claims[2]})
	if err == nil || len(marked) != 2 || marked[0].ProxyID != claims[0].ProxyID || marked[1].ProxyID != claims[2].ProxyID {
		t.Fatalf("marked %+v, error %v", marked, err)
	}
}

func TestCanceledSettlingSendsNothing(t *testing.T) {
	address, sent := fakeRedis(t, true)
	client := redis.NewClient(&redis.Options{Addr: address, Protocol: 2, DisableIdentity: true})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	queue := &RedisProxyQueue{client: client}
	marked, err := queue.MarkClaims(ctx, NewClaimMarker(), []Claim{{member: "m", queueKey: "q"}})
	if !errors.Is(err, context.Canceled) || len(marked) != 0 || sent.Load() != 0 {
		t.Fatalf("marked %d with %d commands sent, error %v", len(marked), sent.Load(), err)
	}
}

// fakeRedis answers the handshake with errors and counts EVALSHA commands. It
// then either closes the connection, or keeps it open without an answer.
func fakeRedis(t *testing.T, closeConnection bool) (string, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = listener.Close() })
	sent := &atomic.Int64{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveFakeRedis(conn, sent, closeConnection, done)
		}
	}()
	return listener.Addr().String(), sent
}

func serveFakeRedis(conn net.Conn, sent *atomic.Int64, closeConnection bool, done <-chan struct{}) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for {
		header, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		count, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "*")))
		name := ""
		for i := range count {
			length, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			size, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(length, "$")))
			if i == 0 {
				word := make([]byte, size+2)
				if _, err := io.ReadFull(reader, word); err != nil {
					return
				}
				name = strings.ToLower(strings.TrimSpace(string(word)))
				if name == "evalsha" && !closeConnection {
					// Read no further: a large command fills the socket. The
					// test's cleanup closes the connection.
					sent.Add(1)
					<-done
					return
				}
			} else if _, err := reader.Discard(size + 2); err != nil {
				return
			}
		}
		if name == "evalsha" {
			sent.Add(1)
			return
		}
		_, _ = conn.Write([]byte("-ERR unknown\r\n"))
	}
}

// A settling command that got no answer may have run. It is not resent, and it
// ends within its own timeout even if the Redis URL disables both.
func TestSettlingCommandsAreSentOnceWithTheirOwnTimeout(t *testing.T) {
	for name, test := range map[string]struct {
		closes  bool
		payload int
	}{
		"closed connection": {true, 100},
		"stalled reply":     {false, 100},
		"stalled write":     {false, 64 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			address, sent := fakeRedis(t, test.closes)
			client := redis.NewClient(&redis.Options{
				Addr: address, Protocol: 2, DisableIdentity: true, ReadTimeout: -1, WriteTimeout: -1,
			})
			t.Cleanup(func() { _ = client.Close() })
			queue := &RedisProxyQueue{client: client}
			claim := Claim{member: "m", queueKey: "q", Payload: strings.Repeat("x", test.payload)}
			for _, send := range []func() error{
				func() error {
					marked, err := queue.MarkClaims(context.Background(), NewClaimMarker(), []Claim{claim})
					if len(marked) != 0 {
						t.Error("a command without an answer counted as applied")
					}
					return err
				},
				func() error {
					return queue.SettleClaims(context.Background(), []Settlement{{Claim: MarkedClaim{Claim: claim, marked: claim.Payload}}})
				},
			} {
				sent.Store(0)
				started := time.Now()
				if err := send(); err == nil {
					t.Fatal("no error")
				}
				if took := time.Since(started); took > 2*settleTimeout {
					t.Fatalf("took %v", took)
				}
				if got := sent.Load(); got != 1 {
					t.Fatalf("sent %d times, want once", got)
				}
			}
		})
	}
}
