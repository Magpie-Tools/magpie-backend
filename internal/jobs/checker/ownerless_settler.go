package checker

import (
	"context"
	"sync"
	"time"

	"maglane/internal/domain"
	proxyqueue "maglane/internal/jobs/queue/proxy"
	"maglane/internal/platform/pg"

	"github.com/charmbracelet/log"
)

const (
	ownerlessBatchWindow   = 50 * time.Millisecond
	ownerlessBatchMaxItems = 1024
	// The limits cover the claims that wait and the batch in flight. A claim is
	// charged twice its payload, because marking builds a second copy.
	ownerlessMaxItems = 8192
	ownerlessMaxBytes = 32 << 20
	// A payload above this size lists about 25,000 owners. Its worker settles it.
	ownerlessMaxPayload = 256 << 10
	// Repaired payloads are written out at this size.
	ownerlessRepairBytes = 1 << 20
	ownerlessRepairItems = 500
)

// ownerlessSettler settles claimed routes whose owner list is empty, so that
// the worker that claimed one moves on at once. Every queued owner of such a
// route is gone from the checker settings, or the route was queued without one.
//
// It asks PostgreSQL who manages the route. A route nobody manages leaves the
// queue, and a route with other owners than its payload lists gets the right
// list. Everything else, errors included, changes nothing.
//
// It never ends or moves a lease of a route it keeps. Two claims of a route in
// the same millisecond have the same lease score, so it could end another
// worker's. A lease it leaves alone expires within five minutes, and the next
// claim schedules the route or brings it back here.
type ownerlessSettler struct {
	marker *proxyqueue.ClaimMarker
	// wake reports that a claim is waiting, or that a whole batch is.
	wake chan struct{}
	// oversized admits one worker at a time to settle a large payload itself.
	oversized sync.Mutex

	mu      sync.Mutex
	waiting []proxyqueue.Claim
	// items and bytes count the waiting claims and the batch in flight.
	items, bytes int
}

func newOwnerlessSettler() *ownerlessSettler {
	return &ownerlessSettler{marker: proxyqueue.NewClaimMarker(), wake: make(chan struct{}, 1)}
}

// settle takes over a claimed route without owners. It never waits, except for
// the one worker that settles an oversized payload. A claim it has no room for
// is dropped: its lease expires.
func (s *ownerlessSettler) settle(ctx context.Context, proxy domain.Proxy) {
	claim, ok := proxyqueue.ClaimOf(proxy)
	if !ok {
		return
	}
	if len(claim.Payload) <= ownerlessMaxPayload {
		s.admit(claim)
		return
	}
	if !s.oversized.TryLock() {
		return
	}
	defer s.oversized.Unlock()
	s.processBatch(ctx, []proxyqueue.Claim{claim})
}

func (s *ownerlessSettler) admit(claim proxyqueue.Claim) bool {
	s.mu.Lock()
	cost := 2 * len(claim.Payload)
	if s.items >= ownerlessMaxItems || s.bytes+cost > ownerlessMaxBytes {
		s.mu.Unlock()
		return false
	}
	s.items++
	s.bytes += cost
	s.waiting = append(s.waiting, claim)
	waiting := len(s.waiting)
	s.mu.Unlock()
	if waiting == 1 || waiting >= ownerlessBatchMaxItems {
		s.signal()
	}
	return true
}

func (s *ownerlessSettler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// run settles waiting claims in batches, one at a time, until ctx ends. It then
// returns at once and leaves the claims it has to expire, which is safe between
// any two steps.
func (s *ownerlessSettler) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		if !s.waitForBatch(ctx) {
			return
		}
		batch, more := s.take()
		if len(batch) > 0 {
			s.processBatch(ctx, batch)
			s.release(batch)
		}
		if more {
			s.signal()
		}
	}
}

// waitForBatch returns when the window has passed or a whole batch waits.
func (s *ownerlessSettler) waitForBatch(ctx context.Context) bool {
	window := time.NewTimer(ownerlessBatchWindow)
	defer window.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		s.mu.Lock()
		waiting := len(s.waiting)
		s.mu.Unlock()
		if waiting >= ownerlessBatchMaxItems {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-window.C:
			return true
		case <-s.wake:
		}
	}
}

func (s *ownerlessSettler) take() (batch []proxyqueue.Claim, more bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiting) <= ownerlessBatchMaxItems {
		batch, s.waiting = s.waiting, nil
		return batch, false
	}
	batch = append(batch, s.waiting[:ownerlessBatchMaxItems]...)
	s.waiting = append([]proxyqueue.Claim(nil), s.waiting[ownerlessBatchMaxItems:]...)
	return batch, true
}

func (s *ownerlessSettler) release(batch []proxyqueue.Claim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items -= len(batch)
	for _, claim := range batch {
		s.bytes -= 2 * len(claim.Payload)
	}
}

// processBatch marks the claims, reads their ownership and settles them, in
// that order: an import that commits before the read is seen by it, and one
// that is published after it replaces the marked payload, so settling refuses.
func (s *ownerlessSettler) processBatch(ctx context.Context, claims []proxyqueue.Claim) {
	queue := &proxyqueue.PublicProxyQueue
	marked, err := queue.MarkClaims(ctx, s.marker, claims)
	logSettlerError(ctx, "failed to mark routes without owners", err)
	if len(marked) == 0 {
		return
	}

	ids := make([]uint64, 0, len(marked))
	seen := make(map[uint64]struct{}, len(marked))
	for _, claim := range marked {
		if _, ok := seen[claim.ProxyID]; !ok {
			seen[claim.ProxyID] = struct{}{}
			ids = append(ids, claim.ProxyID)
		}
	}
	owned, err := fetchProxyOwnership(ctx, ids)
	if err != nil {
		logSettlerError(ctx, "failed to look up owners of routes without owners", err)
		return
	}

	removals := make([]proxyqueue.Settlement, 0, len(marked))
	managed := make(map[uint64][]proxyqueue.MarkedClaim)
	for _, claim := range marked {
		if owned[claim.ProxyID] {
			managed[claim.ProxyID] = append(managed[claim.ProxyID], claim)
		} else {
			removals = append(removals, proxyqueue.Settlement{Claim: claim})
		}
	}
	logSettlerError(ctx, "failed to remove routes without owners", queue.SettleClaims(ctx, removals))
	if len(managed) > 0 {
		logSettlerError(ctx, "failed to repair owners of queued routes", repairQueuedOwners(ctx, managed))
	}
}

// repairQueuedOwners writes the owners PostgreSQL has into the payloads that
// list others. It holds one route's owners at a time.
func repairQueuedOwners(ctx context.Context, managed map[uint64][]proxyqueue.MarkedClaim) error {
	ids := make([]uint64, 0, len(managed))
	for id := range managed {
		ids = append(ids, id)
	}
	// The timeout is the query's. The Redis commands bound themselves.
	queryCtx, cancel := context.WithTimeout(ctx, ownershipQueryTimeout)
	defer cancel()
	rows, err := pg.DB.WithContext(queryCtx).
		Table("user_proxies").
		Select("proxy_id, workspace_id").
		Where("proxy_id IN ? AND state = ?", ids, domain.ManagedProxyStateActive).
		Order("proxy_id, workspace_id").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	var repairs []proxyqueue.Settlement
	size := 0
	flush := func() error {
		err := proxyqueue.PublicProxyQueue.SettleClaims(ctx, repairs)
		repairs, size = nil, 0
		return err
	}
	var route uint64
	var owners []uint
	finishRoute := func() error {
		if len(owners) == 0 {
			return nil
		}
		for _, claim := range managed[route] {
			payload, err := claim.PayloadForOwners(owners)
			if err != nil {
				return err
			}
			if payload == "" {
				continue
			}
			repairs = append(repairs, proxyqueue.Settlement{Claim: claim, Payload: payload})
			size += len(payload)
			if size >= ownerlessRepairBytes || len(repairs) >= ownerlessRepairItems {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		owners = owners[:0]
		return nil
	}
	for rows.Next() {
		var proxyID uint64
		var workspaceID uint
		if err := rows.Scan(&proxyID, &workspaceID); err != nil {
			return err
		}
		if proxyID != route {
			if err := finishRoute(); err != nil {
				return err
			}
			route = proxyID
		}
		owners = append(owners, workspaceID)
	}
	// A route is complete only when the next one starts or the rows ended well.
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := finishRoute(); err != nil {
		return err
	}
	return flush()
}

// logSettlerError reports an error once per batch. Shutdown is not an error.
func logSettlerError(ctx context.Context, message string, err error) {
	if err != nil && ctx.Err() == nil {
		log.Error(message, "error", err)
	}
}
