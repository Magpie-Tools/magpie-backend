package searxng

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"magpie/internal/config"
	"magpie/internal/domain"
	testdb "magpie/internal/testkit/db"
)

type fakeSearchClient struct {
	mu      sync.Mutex
	calls   int
	handler func(req SearchRequest) (SearchResponse, error)
}

func (f *fakeSearchClient) Search(_ context.Context, req SearchRequest) (SearchResponse, error) {
	f.mu.Lock()
	f.calls++
	handler := f.handler
	f.mu.Unlock()
	if handler != nil {
		return handler(req)
	}
	return SearchResponse{}, nil
}

func (f *fakeSearchClient) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// dbSourceManager mirrors the scrapestore subscription contract against the
// SQLite test database (the real writes refresh a PostgreSQL-only read model
// and are covered by the PostgreSQL test) and records queue operations instead
// of touching Redis.
type dbSourceManager struct {
	db             *gorm.DB
	enqueueErr     error
	enqueued       []domain.ScrapeSite
	removedQueued  []domain.ScrapeSite
	deletedOrphans int
	mu             sync.Mutex
}

func newDBSourceManager(t *testing.T, db *gorm.DB) *dbSourceManager {
	t.Helper()
	return &dbSourceManager{db: db}
}

func (m *dbSourceManager) SaveSources(workspaceID uint, urls []string, _ []uint64, afterSave func(tx *gorm.DB, sites []domain.ScrapeSite) error) ([]domain.ScrapeSite, error) {
	var saved []domain.ScrapeSite
	err := m.db.Transaction(func(tx *gorm.DB) error {
		for _, raw := range urls {
			var site domain.ScrapeSite
			if err := tx.Where("url = ?", raw).FirstOrCreate(&site, &domain.ScrapeSite{URL: raw}).Error; err != nil {
				return err
			}
			var existing int64
			if err := tx.Model(&domain.WorkspaceScrapeSite{}).
				Where("workspace_id = ? AND scrape_site_id = ?", workspaceID, site.ID).
				Count(&existing).Error; err != nil {
				return err
			}
			if existing > 0 {
				continue
			}
			if err := tx.Create(&domain.WorkspaceScrapeSite{
				WorkspaceID:  workspaceID,
				ScrapeSiteID: site.ID,
				FetchMode:    domain.ScrapeFetchHTTP,
				ManagedBy:    domain.ScrapeSourceManagedBySearXNG,
			}).Error; err != nil {
				return err
			}
			saved = append(saved, site)
		}
		if afterSave != nil && len(saved) > 0 {
			return afterSave(tx, saved)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func (m *dbSourceManager) DeleteSources(_ context.Context, workspaceID uint, siteIDs []uint64, afterDelete func(tx *gorm.DB, deleted []uint64) error) ([]domain.ScrapeSite, error) {
	var deleted []uint64
	err := m.db.Transaction(func(tx *gorm.DB) error {
		managed := tx.Model(&domain.WorkspaceScrapeSite{}).
			Where("workspace_id = ? AND managed_by = ? AND scrape_site_id IN ?", workspaceID, domain.ScrapeSourceManagedBySearXNG, siteIDs)
		if err := managed.Pluck("scrape_site_id", &deleted).Error; err != nil {
			return err
		}
		if len(deleted) == 0 {
			return nil
		}
		if err := tx.Where("workspace_id = ? AND scrape_site_id IN ?", workspaceID, deleted).
			Delete(&domain.WorkspaceScrapeSite{}).Error; err != nil {
			return err
		}
		if afterDelete != nil {
			return afterDelete(tx, deleted)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var orphans []domain.ScrapeSite
	for _, id := range deleted {
		var count int64
		if err := m.db.Model(&domain.WorkspaceScrapeSite{}).Where("scrape_site_id = ?", id).Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			var site domain.ScrapeSite
			if err := m.db.First(&site, id).Error; err == nil {
				orphans = append(orphans, site)
			}
		}
	}
	return orphans, nil
}

func (m *dbSourceManager) DeleteOrphans(_ context.Context) (int64, error) {
	m.mu.Lock()
	m.deletedOrphans++
	m.mu.Unlock()
	res := m.db.Where("NOT EXISTS (SELECT 1 FROM user_scrape_site us WHERE us.scrape_site_id = scrape_sites.id)").Delete(&domain.ScrapeSite{})
	return res.RowsAffected, res.Error
}

func (m *dbSourceManager) EnqueueSources(sites []domain.ScrapeSite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.enqueueErr != nil {
		return m.enqueueErr
	}
	m.enqueued = append(m.enqueued, sites...)
	return nil
}

func (m *dbSourceManager) RemoveQueuedSources(sites []domain.ScrapeSite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removedQueued = append(m.removedQueued, sites...)
	return nil
}

func seedUserAndWorkspace(t *testing.T, db *gorm.DB, email, role, wsName string) (domain.User, domain.Workspace) {
	t.Helper()
	user := domain.User{Email: email, Password: "hashed-password", Role: role}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	ws := domain.Workspace{Name: wsName}
	if err := db.Create(&ws).Error; err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	member := domain.WorkspaceMembership{
		WorkspaceID: ws.ID,
		UserID:      user.ID,
		Role:        domain.WorkspaceRoleOwner,
	}
	if err := db.Create(&member).Error; err != nil {
		t.Fatalf("create membership: %v", err)
	}
	return user, ws
}

func defaultTestConfig(workspaceID uint) config.SearXNGPluginConfig {
	return config.SearXNGPluginConfig{
		Enabled:             true,
		BaseURL:             "http://searxng:8080",
		TargetWorkspaceID:   workspaceID,
		Queries:             []string{"proxy list txt"},
		TimeRange:           "week",
		PagesPerQuery:       1,
		IntervalMinutes:     60,
		MaxActiveSources:    10,
		MaxNewSourcesPerRun: 5,
		PruneEmptyFailures:  2,
		PruneAfterHours:     24,
		CooldownHours:       72,
		RequestTimeoutMS:    5000,
	}
}

func immediateLock(ctx context.Context, _ string, _ time.Duration, run func(context.Context) error) error {
	return run(ctx)
}

func TestServiceRun_DisabledHasZeroLeaderOrClientActivityAndWakesOnEnable(t *testing.T) {
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Discovery")

	var cfgMu sync.Mutex
	currentCfg := defaultTestConfig(ws.ID)
	currentCfg.Enabled = false

	var leaderAcquisitions atomic.Int32
	leaderStarted := make(chan struct{}, 1)
	leaderReleased := make(chan struct{}, 1)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{}, nil
		},
	}

	svc := NewService(db, ServiceOptions{
		Client:  client,
		Sources: newDBSourceManager(t, db),
		ConfigFunc: func() config.SearXNGPluginConfig {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return currentCfg
		},
		RunWithLeader: func(ctx context.Context, _ string, _ time.Duration, run func(context.Context)) error {
			leaderAcquisitions.Add(1)
			select {
			case leaderStarted <- struct{}{}:
			default:
			}
			run(ctx)
			select {
			case leaderReleased <- struct{}{}:
			default:
			}
			return ctx.Err()
		},
		RunWithLock: immediateLock,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Run(ctx)
	}()

	// While disabled, Run must stay parked with zero leader acquisitions or searches.
	time.Sleep(50 * time.Millisecond)
	if got := leaderAcquisitions.Load(); got != 0 {
		t.Fatalf("disabled plugin acquired leader lock %d times, want 0", got)
	}
	if got := client.CallCount(); got != 0 {
		t.Fatalf("disabled plugin queried SearXNG %d times, want 0", got)
	}

	// Enabling the plugin must wake Run immediately and acquire leadership.
	cfgMu.Lock()
	currentCfg.Enabled = true
	cfgMu.Unlock()
	svc.NotifyConfigChanged()

	select {
	case <-leaderStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("enabled plugin did not wake and acquire leader lock")
	}

	// Disabling the plugin must release leadership immediately without shutting down Run.
	cfgMu.Lock()
	currentCfg.Enabled = false
	cfgMu.Unlock()
	svc.NotifyConfigChanged()

	select {
	case <-leaderReleased:
	case <-time.After(2 * time.Second):
		t.Fatal("disabled plugin did not release leader lock")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on context cancellation")
	}
}

func TestStoreValidateTargetWorkspace_EnforcesAdminOnly(t *testing.T) {
	db := testdb.OpenSQLite(t)
	store := NewStore(db)

	_, adminWS := seedUserAndWorkspace(t, db, "admin1@example.test", "admin", "Admin Only")
	regularUser, userWS := seedUserAndWorkspace(t, db, "user1@example.test", "user", "Regular Workspace")

	if err := store.ValidateTargetWorkspace(context.Background(), adminWS.ID, nil); err != nil {
		t.Fatalf("admin-only workspace rejected: %v", err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), userWS.ID, nil); !errors.Is(err, ErrTargetWorkspaceNotAdmin) {
		t.Fatalf("regular workspace err = %v, want ErrTargetWorkspaceNotAdmin", err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), 999999, nil); !errors.Is(err, ErrTargetWorkspaceNotFound) {
		t.Fatalf("missing workspace err = %v, want ErrTargetWorkspaceNotFound", err)
	}

	// Eligible list must include only adminWS.
	eligible, err := store.ListEligibleWorkspaces(context.Background())
	if err != nil {
		t.Fatalf("ListEligibleWorkspaces failed: %v", err)
	}
	if len(eligible) != 1 || eligible[0].ID != adminWS.ID {
		t.Fatalf("eligible workspaces = %+v, want only ID %d", eligible, adminWS.ID)
	}

	// An unexpired pending invitation to a non-admin user must disqualify the workspace.
	inv := domain.WorkspaceInvitation{
		WorkspaceID:   adminWS.ID,
		InviteeUserID: regularUser.ID,
		InviterEmail:  "admin1@example.test",
		Role:          domain.WorkspaceRoleViewer,
		ExpiresAt:     time.Now().UTC().Add(time.Hour),
	}
	if err := db.Create(&inv).Error; err != nil {
		t.Fatalf("create invitation: %v", err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), adminWS.ID, nil); !errors.Is(err, ErrTargetWorkspaceNotAdmin) {
		t.Fatalf("workspace with pending non-admin invitation err = %v, want ErrTargetWorkspaceNotAdmin", err)
	}

	// Once expired, the invitation no longer blocks eligibility.
	if err := db.Model(&inv).Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), adminWS.ID, nil); err != nil {
		t.Fatalf("expired invitation should not disqualify admin workspace: %v", err)
	}

	// Tag validation must ensure tags belong to target workspace.
	tag := domain.ProxyTag{WorkspaceID: adminWS.ID, Name: "searxng", Color: "#3B82F6"}
	if err := db.Create(&tag).Error; err != nil {
		t.Fatal(err)
	}
	otherTag := domain.ProxyTag{WorkspaceID: userWS.ID, Name: "other", Color: "#3B82F6"}
	if err := db.Create(&otherTag).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), adminWS.ID, []uint64{tag.ID}); err != nil {
		t.Fatalf("valid workspace tag rejected: %v", err)
	}
	if err := store.ValidateTargetWorkspace(context.Background(), adminWS.ID, []uint64{otherTag.ID}); !errors.Is(err, ErrTargetWorkspaceTagAbsent) {
		t.Fatalf("foreign tag err = %v, want ErrTargetWorkspaceTagAbsent", err)
	}

	// The eligible list carries each workspace's own tags for the settings page.
	eligible, err = store.ListEligibleWorkspaces(context.Background())
	if err != nil {
		t.Fatalf("ListEligibleWorkspaces with tags failed: %v", err)
	}
	if len(eligible) != 1 || len(eligible[0].Tags) != 1 {
		t.Fatalf("eligible workspaces = %+v, want one workspace with one tag", eligible)
	}
	if got := eligible[0].Tags[0]; got.ID != tag.ID || got.Name != "searxng" || got.Color != "#3B82F6" {
		t.Fatalf("eligible tag = %+v, want the admin workspace tag %d", got, tag.ID)
	}
}

func TestServiceRunNow_DiscoversNormalizesPreservesManualAndRespectsCaps(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	// Pre-populate a manually subscribed scrape source.
	manualSite := domain.ScrapeSite{URL: "https://manual.example.org/proxies.txt"}
	if err := db.Create(&manualSite).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&domain.WorkspaceScrapeSite{
		WorkspaceID:  ws.ID,
		ScrapeSiteID: manualSite.ID,
		FetchMode:    domain.ScrapeFetchHTTP,
	}).Error; err != nil {
		t.Fatal(err)
	}

	cfg := defaultTestConfig(ws.ID)
	cfg.MaxActiveSources = 2
	cfg.MaxNewSourcesPerRun = 2
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	sourcesMgr := newDBSourceManager(t, db)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{
				Results: []SearchResult{
					{URL: "https://manual.example.org/proxies.txt"},                   // manual -> must NOT be claimed
					{URL: "http://127.0.0.1:8080/internal.txt"},                       // private -> filtered out
					{URL: "https://github.com/org/repo/blob/main/http.txt"},           // rewritten to raw
					{URL: "https://raw.githubusercontent.com/org/repo/main/http.txt"}, // duplicate after rewrite
					{URL: "https://example.org/list-1.txt"},                           // 2nd new
					{URL: "https://example.org/list-2.txt"},                           // exceeds MaxNewSourcesPerRun=2
					{URL: "https://www.youtube.com/watch?v=ignored"},                  // noise domain
				},
			}, nil
		},
	}

	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     sourcesMgr,
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		Now:         func() time.Time { return now },
		RunWithLock: immediateLock,
	})

	summary, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatalf("RunNow failed: %v", err)
	}
	if summary.Status != "success" || summary.SourcesAdded != 2 || summary.ActiveSources != 2 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	var tracked []domain.SearXNGDiscoveredSource
	if err := db.Order("id ASC").Find(&tracked).Error; err != nil {
		t.Fatal(err)
	}
	if len(tracked) != 2 {
		t.Fatalf("tracked sources = %d, want 2 (manual source must not be tracked)", len(tracked))
	}
	if tracked[0].URL != "https://raw.githubusercontent.com/org/repo/main/http.txt" || tracked[1].URL != "https://example.org/list-1.txt" {
		t.Fatalf("unexpected tracked URLs: %+v", tracked)
	}

	// Second run immediately at capacity cap must skip querying SearXNG.
	callsBefore := client.CallCount()
	summary2, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatalf("capped RunNow failed: %v", err)
	}
	if summary2.Status != "capped" || client.CallCount() != callsBefore {
		t.Fatalf("expected capped run without extra SearXNG queries: summary=%+v calls=%d->%d", summary2, callsBefore, client.CallCount())
	}
}

func TestServiceRunNow_PrunesEmptyAndZeroAliveSourcesAndRespectsCooldown(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	cfg.PruneEmptyFailures = 2
	cfg.PruneAfterHours = 24
	cfg.CooldownHours = 72
	cfg.MaxNewSourcesPerRun = 10

	currentTime := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	sourcesMgr := newDBSourceManager(t, db)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{
				Results: []SearchResult{
					{URL: "https://empty.example.org/list.txt"},
					{URL: "https://dead.example.org/list.txt"},
					{URL: "https://unchecked.example.org/list.txt"},
					{URL: "https://partial.example.org/list.txt"},
					{URL: "https://first-failure.example.org/list.txt"},
					{URL: "https://healthy.example.org/list.txt"},
				},
			}, nil
		},
	}

	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     sourcesMgr,
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		Now:         func() time.Time { return currentTime },
		RunWithLock: immediateLock,
	})

	if _, err := svc.RunNow(context.Background()); err != nil {
		t.Fatalf("initial discovery failed: %v", err)
	}

	siteByURL := func(u string) domain.ScrapeSite {
		var site domain.ScrapeSite
		if err := db.Where("url = ?", u).First(&site).Error; err != nil {
			t.Fatalf("load site %s: %v", u, err)
		}
		return site
	}
	emptySite := siteByURL("https://empty.example.org/list.txt")
	deadSite := siteByURL("https://dead.example.org/list.txt")
	uncheckedSite := siteByURL("https://unchecked.example.org/list.txt")
	partialSite := siteByURL("https://partial.example.org/list.txt")
	firstFailureSite := siteByURL("https://first-failure.example.org/list.txt")
	healthySite := siteByURL("https://healthy.example.org/list.txt")

	// Simulate first empty scrape for emptySite: streak becomes 1 (< 2, not pruned yet).
	scrape1 := currentTime.Add(time.Hour)
	if err := db.Model(&domain.WorkspaceScrapeSite{}).
		Where("workspace_id = ? AND scrape_site_id = ?", ws.ID, emptySite.ID).
		Updates(map[string]any{"last_scraped_at": scrape1, "last_scrape_status": "empty", "last_scrape_proxy_count": 0}).Error; err != nil {
		t.Fatal(err)
	}
	currentTime = scrape1.Add(time.Minute)
	sum, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.SourcesPruned != 0 {
		t.Fatalf("pruned after 1st empty scrape = %d, want 0", sum.SourcesPruned)
	}

	// Second empty scrape for emptySite (streak=2 -> pruned),
	// deadSite aged past 24h with 0 alive and 5 dead -> pruned,
	// uncheckedSite aged past 24h with 5 proxies all unknown (dead=0, alive=0) -> NOT pruned yet,
	// healthySite aged past 24h with 3 alive -> kept!
	scrape2 := currentTime.Add(25 * time.Hour)
	for _, upd := range []struct {
		siteID uint64
		status string
		count  int
		total  uint
		alive  uint
		dead   uint
	}{
		{emptySite.ID, "error", 0, 0, 0, 0},
		{deadSite.ID, "success", 5, 5, 0, 5},
		{uncheckedSite.ID, "success", 5, 5, 0, 0},
		{partialSite.ID, "success", 5, 5, 0, 1},    // one dead, four unchecked -> kept
		{firstFailureSite.ID, "error", 0, 0, 0, 0}, // first scrape fails past prune age -> streak 1, kept
		{healthySite.ID, "success", 10, 10, 3, 7},
	} {
		if err := db.Model(&domain.WorkspaceScrapeSite{}).
			Where("workspace_id = ? AND scrape_site_id = ?", ws.ID, upd.siteID).
			Updates(map[string]any{"last_scraped_at": scrape2, "last_scrape_status": upd.status, "last_scrape_proxy_count": upd.count}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&domain.WorkspaceScrapeSourceStat{
			WorkspaceID:  ws.ID,
			ScrapeSiteID: upd.siteID,
			URL:          "stat",
			ProtocolKey:  "https",
			ProxyCount:   upd.total,
			AliveCount:   upd.alive,
			DeadCount:    upd.dead,
			UnknownCount: upd.total - upd.alive - upd.dead,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	currentTime = scrape2.Add(time.Minute)
	sum2, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum2.SourcesPruned != 2 {
		t.Fatalf("pruned = %d, want 2 (empty + zero-alive dead)", sum2.SourcesPruned)
	}
	// Pruned URLs are still returned by SearXNG in the same run, so cooldown must prevent re-adding them!
	if sum2.SourcesAdded != 0 {
		t.Fatalf("re-added pruned sources during cooldown: %d", sum2.SourcesAdded)
	}

	// Verify uncheckedSite, partialSite, firstFailureSite and healthySite remain active.
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.ActiveDiscoveredSources != 4 || status.PrunedDiscoveredSources != 2 || status.InCooldownSources != 2 {
		t.Fatalf("unexpected status counts: %+v", status)
	}

	// Advance clock past cooldown (72h) and verify pruned URLs become eligible again.
	currentTime = currentTime.Add(73 * time.Hour)
	sum3, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum3.SourcesAdded != 2 {
		t.Fatalf("sources re-added after cooldown expiry = %d, want 2", sum3.SourcesAdded)
	}
}

func TestServiceRunNow_RollsBackSubscriptionsWhenQueueFails(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	sourcesMgr := newDBSourceManager(t, db)
	sourcesMgr.enqueueErr = errors.New("redis unavailable")
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{Results: []SearchResult{{URL: "https://example.org/proxies.txt"}}}, nil
		},
	}

	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     sourcesMgr,
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		RunWithLock: immediateLock,
	})

	if _, err := svc.RunNow(context.Background()); err == nil {
		t.Fatal("expected enqueue failure")
	}

	var subCount, trackedCount int64
	_ = db.Model(&domain.WorkspaceScrapeSite{}).Where("workspace_id = ?", ws.ID).Count(&subCount).Error
	_ = db.Model(&domain.SearXNGDiscoveredSource{}).Where("workspace_id = ?", ws.ID).Count(&trackedCount).Error
	if subCount != 0 || trackedCount != 0 {
		t.Fatalf("rollback failed: subscriptions=%d tracked=%d", subCount, trackedCount)
	}
}

func TestServiceRunNow_RespectsManualDeletionWithCooldown(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{Results: []SearchResult{{URL: "https://example.org/unwanted.txt"}}}, nil
		},
	}
	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     newDBSourceManager(t, db),
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		Now:         func() time.Time { return now },
		RunWithLock: immediateLock,
	})

	if _, err := svc.RunNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Admin manually removes the subscription from the workspace.
	if err := db.Where("workspace_id = ?", ws.ID).Delete(&domain.WorkspaceScrapeSite{}).Error; err != nil {
		t.Fatal(err)
	}

	sum, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.SourcesPruned != 1 || sum.SourcesAdded != 0 {
		t.Fatalf("manually deleted source should be marked pruned and cooled down: %+v", sum)
	}
}

func TestServiceRunNow_ConcurrentRunReturnsConflict(t *testing.T) {
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	started := make(chan struct{})
	release := make(chan struct{})
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			close(started)
			<-release
			return SearchResponse{}, nil
		},
	}

	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     newDBSourceManager(t, db),
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		RunWithLock: immediateLock,
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := svc.RunNow(context.Background())
		errCh <- err
	}()

	<-started
	if _, err := svc.RunNow(context.Background()); !errors.Is(err, ErrRunInProgress) {
		t.Fatalf("concurrent RunNow err = %v, want ErrRunInProgress", err)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("first RunNow failed: %v", err)
	}
}

func TestServiceRunNow_NeverPrunesAManualResubscription(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	cfg.PruneEmptyFailures = 1
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			return SearchResponse{Results: []SearchResult{{URL: "https://example.org/kept.txt"}}}, nil
		},
	}
	svc := NewService(db, ServiceOptions{
		Client:      client,
		Sources:     newDBSourceManager(t, db),
		ConfigFunc:  func() config.SearXNGPluginConfig { return cfg },
		Now:         func() time.Time { return now },
		RunWithLock: immediateLock,
	})
	if sum, err := svc.RunNow(context.Background()); err != nil || sum.SourcesAdded != 1 {
		t.Fatalf("initial discovery: %+v %v", sum, err)
	}
	var site domain.ScrapeSite
	if err := db.Where("url = ?", "https://example.org/kept.txt").First(&site).Error; err != nil {
		t.Fatal(err)
	}

	// The admin replaced the plugin subscription with a manual one, which then
	// fails a scrape that would prune a plugin-managed source.
	if err := db.Model(&domain.WorkspaceScrapeSite{}).
		Where("workspace_id = ? AND scrape_site_id = ?", ws.ID, site.ID).
		Updates(map[string]any{"managed_by": "", "last_scraped_at": now.Add(time.Hour), "last_scrape_status": "error"}).Error; err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	sum, err := svc.RunNow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sum.SourcesPruned != 1 || sum.SourcesAdded != 0 {
		t.Fatalf("summary = %+v, want the tracked source released and nothing re-added", sum)
	}
	var sub domain.WorkspaceScrapeSite
	if err := db.Where("workspace_id = ? AND scrape_site_id = ?", ws.ID, site.ID).Take(&sub).Error; err != nil {
		t.Fatalf("manual subscription was deleted: %v", err)
	}
	var tracked domain.SearXNGDiscoveredSource
	if err := db.Where("workspace_id = ? AND url = ?", ws.ID, site.URL).Take(&tracked).Error; err != nil {
		t.Fatal(err)
	}
	if tracked.Status != domain.SearXNGSourceStatusPruned || tracked.PruneReason != "unsubscribed" {
		t.Fatalf("tracked source = %s/%s, want pruned/unsubscribed", tracked.Status, tracked.PruneReason)
	}
}

func TestServiceTriggerRun_RunsInTheBackgroundWhileRunIsActive(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	// The test reads the status while the run writes. Shared-cache SQLite fails
	// such a read or write at once, whatever the busy timeout, so both sides
	// take turns on one connection.
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")

	cfg := defaultTestConfig(ws.ID)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			once.Do(func() { close(started) })
			<-release
			return SearchResponse{Results: []SearchResult{{URL: "https://example.org/manual-run.txt"}}}, nil
		},
	}
	svc := NewService(db, ServiceOptions{
		Client:     client,
		Sources:    newDBSourceManager(t, db),
		ConfigFunc: func() config.SearXNGPluginConfig { return cfg },
		// Hold leadership without scheduling, so only the manual run searches.
		RunWithLeader: func(ctx context.Context, _ string, _ time.Duration, _ func(context.Context)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		RunWithLock: immediateLock,
	})

	if err := svc.TriggerRun(); !errors.Is(err, ErrServiceStopped) {
		t.Fatalf("TriggerRun before Run = %v, want ErrServiceStopped", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := svc.TriggerRun()
		if err == nil {
			break
		}
		if !errors.Is(err, ErrServiceStopped) || time.Now().After(deadline) {
			t.Fatalf("TriggerRun = %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-started
	if err := svc.TriggerRun(); !errors.Is(err, ErrRunInProgress) {
		t.Fatalf("second TriggerRun = %v, want ErrRunInProgress", err)
	}
	close(release)

	for {
		status, err := svc.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if status.LastStatus == "success" && status.LastSourcesAdded == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual run did not finish: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit after cancellation")
	}
}

func TestServiceRunNow_DiscardsResultsWhenRetargetedDuringSearch(t *testing.T) {
	t.Setenv("ALLOW_PRIVATE_NETWORK_EGRESS", "false")
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")
	_, other := seedUserAndWorkspace(t, db, "admin2@example.test", "admin", "Other Pool")

	var cfgMu sync.Mutex
	cfg := defaultTestConfig(ws.ID)
	client := &fakeSearchClient{
		handler: func(_ SearchRequest) (SearchResponse, error) {
			cfgMu.Lock()
			cfg.TargetWorkspaceID = other.ID
			cfgMu.Unlock()
			return SearchResponse{Results: []SearchResult{{URL: "https://example.org/late.txt"}}}, nil
		},
	}
	svc := NewService(db, ServiceOptions{
		Client:  client,
		Sources: newDBSourceManager(t, db),
		ConfigFunc: func() config.SearXNGPluginConfig {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return cfg
		},
		RunWithLock: immediateLock,
	})
	if _, err := svc.RunNow(context.Background()); !errors.Is(err, errConfigChangedDuringRun) {
		t.Fatalf("RunNow = %v, want errConfigChangedDuringRun", err)
	}
	var subs int64
	if err := db.Model(&domain.WorkspaceScrapeSite{}).Count(&subs).Error; err != nil || subs != 0 {
		t.Fatalf("subscriptions after a retargeted run = %d (err %v), want 0", subs, err)
	}
}

func TestServiceCleanupOrphans_RequeuesSitesThatGainedASubscriber(t *testing.T) {
	db := testdb.OpenSQLite(t)
	_, ws := seedUserAndWorkspace(t, db, "admin@example.test", "admin", "Admin Pool")
	orphan := domain.ScrapeSite{URL: "https://example.org/orphan.txt"}
	revived := domain.ScrapeSite{URL: "https://example.org/revived.txt"}
	if err := db.Create(&orphan).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&revived).Error; err != nil {
		t.Fatal(err)
	}
	// Another workspace subscribed to revived after the plugin's orphan check.
	if err := db.Create(&domain.WorkspaceScrapeSite{WorkspaceID: ws.ID, ScrapeSiteID: revived.ID, FetchMode: domain.ScrapeFetchHTTP}).Error; err != nil {
		t.Fatal(err)
	}
	// Maintenance deleted this orphan and another workspace re-added its URL,
	// so the subscribed site has a new ID.
	recreated := domain.ScrapeSite{URL: "https://example.org/recreated.txt"}
	if err := db.Create(&recreated).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&domain.WorkspaceScrapeSite{WorkspaceID: ws.ID, ScrapeSiteID: recreated.ID, FetchMode: domain.ScrapeFetchHTTP}).Error; err != nil {
		t.Fatal(err)
	}
	staleOrphan := domain.ScrapeSite{ID: recreated.ID + 1000, URL: recreated.URL}
	sources := newDBSourceManager(t, db)
	svc := NewService(db, ServiceOptions{Sources: sources, RunWithLock: immediateLock})

	svc.cleanupOrphans(context.Background(), []domain.ScrapeSite{orphan, revived, staleOrphan}, "test")

	if len(sources.removedQueued) != 3 {
		t.Fatalf("removed %d sites from the queue, want 3", len(sources.removedQueued))
	}
	requeued := map[uint64]bool{}
	for _, site := range sources.enqueued {
		requeued[site.ID] = true
	}
	if len(sources.enqueued) != 2 || !requeued[revived.ID] || !requeued[recreated.ID] {
		t.Fatalf("requeued %v, want the resubscribed sites %d and %d", sources.enqueued, revived.ID, recreated.ID)
	}
	var remaining []uint64
	if err := db.Model(&domain.ScrapeSite{}).Order("id").Pluck("id", &remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 || remaining[0] != revived.ID || remaining[1] != recreated.ID {
		t.Fatalf("scrape sites after cleanup = %v, want %d and %d", remaining, revived.ID, recreated.ID)
	}
}
