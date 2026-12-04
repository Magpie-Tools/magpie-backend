package checker

import (
	"context"
	"fmt"
	"time"

	"maglane/internal/domain"
	"maglane/internal/platform/pg"

	"github.com/charmbracelet/log"
)

const (
	ownershipBatchWindow   = 50 * time.Millisecond
	ownershipBatchMaxItems = 8192
	ownershipQueryTimeout  = 5 * time.Second
)

type ownershipRequest struct {
	proxyID uint64
	ctx     context.Context
	resp    chan ownershipResult
}

type ownershipResult struct {
	owned bool
	err   error
}

type ownershipVerifier struct {
	requests chan *ownershipRequest
}

func newOwnershipVerifier() *ownershipVerifier {
	return &ownershipVerifier{
		requests: make(chan *ownershipRequest, 1024),
	}
}

// verifyProxyOwnership reports whether any workspace still actively manages
// the route. Concurrent requests share a batched database lookup. Recheck before
// requeueing because management can change while a network check is running.
// False with no error means no active management, including an unknown or zero
// ID. On cancellation or lookup failure, ownership is unknown; the worker keeps
// the route scheduled rather than treating the error as permission to remove it.
func (r *Runtime) verifyProxyOwnership(ctx context.Context, proxyID uint64) (bool, error) {
	if proxyID == 0 {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	req := &ownershipRequest{
		proxyID: proxyID,
		ctx:     ctx,
		resp:    make(chan ownershipResult, 1),
	}

	select {
	case r.ownership.requests <- req:
	case <-ctx.Done():
		return false, ctx.Err()
	}

	select {
	case res := <-req.resp:
		return res.owned, res.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// run batches requests until ctx ends. Requests already received are then
// processed before it returns, so stopping it after the workers that submit
// to it loses nothing.
func (v *ownershipVerifier) run(ctx context.Context) {
	batch := make([]*ownershipRequest, 0, ownershipBatchMaxItems)
	var timer *time.Timer
	var timerC <-chan time.Time

	flush := func() {
		if len(batch) == 0 {
			return
		}
		toProcess := make([]*ownershipRequest, len(batch))
		copy(toProcess, batch)
		batch = batch[:0]
		v.processBatch(toProcess)
	}

	for {
		select {
		case req := <-v.requests:
			batch = append(batch, req)
			if len(batch) >= ownershipBatchMaxItems {
				if timer != nil {
					if !timer.Stop() {
						<-timer.C
					}
					timer = nil
					timerC = nil
				}
				flush()
				continue
			}
			if timer == nil {
				timer = time.NewTimer(ownershipBatchWindow)
				timerC = timer.C
			}
		case <-timerC:
			flush()
			timer = nil
			timerC = nil
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			for {
				select {
				case req := <-v.requests:
					batch = append(batch, req)
					continue
				default:
				}
				break
			}
			flush()
			return
		}
	}
}

func (v *ownershipVerifier) processBatch(batch []*ownershipRequest) {
	active := make([]*ownershipRequest, 0, len(batch))
	for _, req := range batch {
		if req == nil {
			continue
		}
		if req.ctx == nil {
			req.ctx = context.Background()
		}
		select {
		case <-req.ctx.Done():
			req.respond(false, req.ctx.Err())
		default:
			active = append(active, req)
		}
	}

	if len(active) == 0 {
		return
	}

	uniqueIDs := make([]uint64, 0, len(active))
	seen := make(map[uint64]struct{}, len(active))
	for _, req := range active {
		if _, ok := seen[req.proxyID]; ok {
			continue
		}
		seen[req.proxyID] = struct{}{}
		uniqueIDs = append(uniqueIDs, req.proxyID)
	}

	// A caller's cancellation must not cancel the lookup shared by other workers.
	results, err := fetchProxyOwnership(context.Background(), uniqueIDs)
	if err != nil {
		log.Error("batch proxy ownership lookup", "error", err)
		for _, req := range active {
			req.respond(false, err)
		}
		return
	}

	for _, req := range active {
		owned := results[req.proxyID]
		req.respond(owned, nil)
	}
}

// fetchProxyOwnership reports which routes a workspace actively manages, with
// its own timeout and without reading credentials.
func fetchProxyOwnership(ctx context.Context, proxyIDs []uint64) (map[uint64]bool, error) {
	if len(proxyIDs) == 0 {
		return nil, nil
	}
	if pg.DB == nil {
		return nil, fmt.Errorf("database not initialised")
	}

	ctx, cancel := context.WithTimeout(ctx, ownershipQueryTimeout)
	defer cancel()

	var rows []uint64
	if err := pg.DB.WithContext(ctx).
		Table("user_proxies").
		Distinct("proxy_id").
		Where("proxy_id IN ? AND state = ?", proxyIDs, domain.ManagedProxyStateActive).
		Pluck("proxy_id", &rows).Error; err != nil {
		return nil, err
	}

	results := make(map[uint64]bool, len(proxyIDs))
	for _, id := range proxyIDs {
		results[id] = false
	}
	for _, id := range rows {
		results[id] = true
	}
	return results, nil
}

// Buffered, nonblocking replies let a caller leave without stalling the batch.
func (req *ownershipRequest) respond(owned bool, err error) {
	select {
	case req.resp <- ownershipResult{owned: owned, err: err}:
	case <-req.ctx.Done():
	default:
	}
}
