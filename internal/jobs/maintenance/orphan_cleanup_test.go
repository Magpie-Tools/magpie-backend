package maintenance

import (
	"context"
	"errors"
	"testing"
	"time"

	"maglane/internal/database"
)

func TestOrphanCleanupRetriesInterruptedPassBeforeHourlyInterval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	passes := 0
	runOrphanCleanupPasses(ctx, time.Hour, 5*time.Millisecond, func(context.Context) error {
		passes++
		if passes == 1 {
			return context.DeadlineExceeded
		}
		cancel()
		return nil
	})
	if passes != 2 {
		t.Fatalf("interrupted pass did not retry before normal interval: passes=%d", passes)
	}
}

func TestOrphanCleanupInvalidDurationsUseDefaults(t *testing.T) {
	for _, raw := range []string{"0s", "-1s", "invalid"} {
		t.Setenv(envCleanupMaxRunDuration, raw)
		t.Setenv(envCleanupRetryInterval, raw)
		if got := resolveCleanupDuration(envCleanupMaxRunDuration, defaultCleanupBudget); got != 45*time.Second {
			t.Fatalf("invalid budget %q became %v", raw, got)
		}
		if got := resolveCleanupDuration(envCleanupRetryInterval, defaultCleanupRetry); got != time.Minute {
			t.Fatalf("invalid retry %q became %v", raw, got)
		}
	}
}

func TestOrphanProxyPagesResumeFromTheLastCommittedPage(t *testing.T) {
	cursors := []*database.OrphanProxyCleanupCursor{{}, {}, {}}
	var seen []*database.OrphanProxyCleanupCursor
	calls := 0
	page := func(ctx context.Context, cursor *database.OrphanProxyCleanupCursor, _ int) (database.OrphanProxyCleanupPage, error) {
		seen = append(seen, cursor)
		calls++
		if calls == 3 {
			return database.OrphanProxyCleanupPage{}, errors.New("page failed")
		}
		return database.OrphanProxyCleanupPage{Deleted: 2, Next: cursors[calls-1]}, nil
	}
	var cursor *database.OrphanProxyCleanupCursor
	removed, err := deleteOrphanProxyPages(context.Background(), time.Second, &cursor, page)
	if err == nil || removed != 4 {
		t.Fatalf("removed %d, err %v; want the two committed pages counted and the failure reported", removed, err)
	}
	if cursor != cursors[1] || seen[0] != nil || seen[1] != cursors[0] || seen[2] != cursors[1] {
		t.Fatal("cursor did not stay at the last committed page")
	}
	// The next run resumes from that page and ends the pass.
	page = func(ctx context.Context, got *database.OrphanProxyCleanupCursor, _ int) (database.OrphanProxyCleanupPage, error) {
		if got != cursors[1] {
			t.Fatal("next run did not resume from the kept cursor")
		}
		return database.OrphanProxyCleanupPage{Deleted: 1}, nil
	}
	if removed, err := deleteOrphanProxyPages(context.Background(), time.Second, &cursor, page); err != nil || removed != 1 || cursor != nil {
		t.Fatalf("removed %d, err %v, cursor %v; want the pass ended", removed, err, cursor)
	}
}

func TestOrphanProxyPagesStopAtThePhaseBudget(t *testing.T) {
	kept := &database.OrphanProxyCleanupCursor{}
	cursor := kept
	page := func(ctx context.Context, _ *database.OrphanProxyCleanupCursor, _ int) (database.OrphanProxyCleanupPage, error) {
		<-ctx.Done()
		return database.OrphanProxyCleanupPage{}, ctx.Err()
	}
	start := time.Now()
	removed, err := deleteOrphanProxyPages(context.Background(), 20*time.Millisecond, &cursor, page)
	if err != nil || removed != 0 || cursor != kept {
		t.Fatalf("removed %d, err %v; a spent phase budget is not a failure and keeps the cursor", removed, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("phase ran %v past its budget", elapsed)
	}
	// A cancelled run is a failure, not a spent budget.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := deleteOrphanProxyPages(ctx, time.Second, &cursor, page); err == nil {
		t.Fatal("cancelled run was reported as success")
	}
}
