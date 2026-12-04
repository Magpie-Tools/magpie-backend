package checker

import (
	"context"
	"sync"

	"maglane/internal/checkpace"
)

// Runtime owns the checker's shared batchers, the failure tracker, the
// ownership verifier and the settler of routes without owners, and holds the
// process's Pacer. app/bootstrap constructs
// one per process. Workers started by its ThreadDispatcher submit to its
// batchers, so concurrent cycles share one batch of statements, and read the
// allowance snapshot from and charge requests to its Pacer.
//
// Constructing a Runtime starts nothing. RunBatchers runs the batch loops
// until its context ends; stop it after the dispatcher has joined its workers
// and before the Pacer's final flush.
type Runtime struct {
	failures  *failureTracker
	ownership *ownershipVerifier
	ownerless *ownerlessSettler
	pace      *checkpace.Pacer
}

// NewRuntime constructs the batchers without starting them. pace is the
// process's Pacer, which the caller runs; it must not be nil, because a nil
// Pacer would admit every request without metering it.
func NewRuntime(pace *checkpace.Pacer) *Runtime {
	if pace == nil {
		panic("checker: NewRuntime needs the process's Pacer")
	}
	return &Runtime{failures: newFailureTracker(), ownership: newOwnershipVerifier(), ownerless: newOwnerlessSettler(), pace: pace}
}

// RunBatchers runs one failure-tracking loop, one ownership loop and one loop
// that settles routes without owners, until ctx ends. The first two process the
// requests they have already received. The third stops at once, because a claim
// it drops is recovered when its lease expires. RunBatchers then returns.
func (r *Runtime) RunBatchers(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	var loops sync.WaitGroup
	loops.Go(func() { r.failures.run(ctx) })
	loops.Go(func() { r.ownership.run(ctx) })
	loops.Go(func() { r.ownerless.run(ctx) })
	loops.Wait()
}
