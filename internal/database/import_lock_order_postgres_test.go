package database

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"maglane/internal/domain"

	"gorm.io/gorm"
)

// These tests cover the lock order that keeps route imports, statistics
// ingestion and orphan cleanup from deadlocking on proxy routes. See
// docs/design/import-statistics-deadlock.md.

const lockTestTimeout = 5 * time.Second

func importLockFixture(t *testing.T) (*gorm.DB, domain.Workspace, domain.Workspace, domain.Judge) {
	t.Helper()
	db := setupProxyIngestionPostgresTest(t)
	a, b, _, judge := seedCheckerEvidenceTest(t, db)
	for _, workspace := range []domain.Workspace{a, b} {
		if err := db.Create(&domain.WorkspaceSubscription{WorkspaceID: workspace.ID, OverageMode: domain.WorkspaceOverageUnlimited}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return db, a, b, judge
}

func lockTestRoutes(first, count int) []domain.Proxy {
	routes := make([]domain.Proxy, count)
	for i := range routes {
		routes[i] = domain.Proxy{IP: fmt.Sprintf("198.51.100.%d", first+i), Port: 8080}
	}
	return routes
}

func lockTestStatistic(proxyID uint64, judgeID, workspaceID uint, eventID string) domain.ProxyStatistic {
	return domain.ProxyStatistic{ProxyID: proxyID, ProtocolID: 1, JudgeID: judgeID, Alive: true,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond), WorkspaceIDs: []uint{workspaceID},
		EventStream: "checks", EventID: eventID,
		CheckEvidence: []domain.WorkspaceCheckEvidence{{WorkspaceID: workspaceID, ConfigKey: "current", Alive: true}}}
}

// lockTestPause blocks the first statement a registered callback matches until
// release runs. reached closes when that statement blocks.
type lockTestPause struct {
	reached chan struct{}
	resume  chan struct{}
	once    sync.Once
	matched sync.Once
}

func newLockTestPause(t *testing.T) *lockTestPause {
	pause := &lockTestPause{reached: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(pause.release)
	return pause
}

func (p *lockTestPause) hold() {
	p.matched.Do(func() {
		close(p.reached)
		<-p.resume
	})
}

func (p *lockTestPause) release() { p.once.Do(func() { close(p.resume) }) }

func (p *lockTestPause) wait(t *testing.T, what string) {
	t.Helper()
	select {
	case <-p.reached:
	case <-time.After(lockTestTimeout):
		t.Fatalf("%s did not reach its pause", what)
	}
}

// pauseAfterCreate pauses the first insert into table, after the rows exist.
func pauseAfterCreate(t *testing.T, db *gorm.DB, table string) *lockTestPause {
	t.Helper()
	pause := newLockTestPause(t)
	name := "test:pause_create_" + table
	if err := db.Callback().Create().After("gorm:create").Register(name, func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			pause.hold()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Create().Remove(name) })
	return pause
}

// pauseBeforeExec pauses the first Exec whose SQL contains marker.
func pauseBeforeExec(t *testing.T, db *gorm.DB, marker string) *lockTestPause {
	t.Helper()
	pause := newLockTestPause(t)
	name := "test:pause_exec"
	if err := db.Callback().Raw().Before("gorm:raw").Register(name, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), marker) {
			pause.hold()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Raw().Remove(name) })
	return pause
}

// waitForLockWait waits until a backend running a query that starts with
// prefix is blocked by another backend.
func waitForLockWait(t *testing.T, db *gorm.DB, prefix string) {
	t.Helper()
	deadline := time.Now().Add(lockTestTimeout)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND cardinality(pg_blocking_pids(pid)) > 0 AND query LIKE ?`, prefix+"%").Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no query starting with %q waited for a lock", prefix)
}

func awaitError(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(lockTestTimeout):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

func orphanLockTestRoutes(t *testing.T, db *gorm.DB, workspaceID uint, routes []domain.Proxy) []domain.Proxy {
	t.Helper()
	saved, err := InsertAndGetProxiesWithWorkspace(routes, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Where("workspace_id = ?", workspaceID).Delete(&domain.ManagedProxy{}).Error; err != nil {
		t.Fatal(err)
	}
	return saved
}

// On main, the re-import's upsert took an exclusive lock on each existing
// route and waited here for the statistics transaction, which could then wait
// for the import: a deadlock.
func TestReimportProceedsWhileStatisticsHoldRouteLocksPostgres(t *testing.T) {
	db, a, _, judge := importLockFixture(t)
	input := lockTestRoutes(10, 2)
	saved, err := InsertAndGetProxiesWithWorkspace(input, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	statistics := pauseAfterCreate(t, db, "proxy_statistics")
	statisticsDone := make(chan error, 1)
	go func() {
		statisticsDone <- InsertProxyStatistics(context.Background(), []domain.ProxyStatistic{
			lockTestStatistic(saved[1].ID, judge.ID, a.ID, "1-0"),
			lockTestStatistic(saved[0].ID, judge.ID, a.ID, "2-0"),
		}, 0)
	}()
	// Foreign-key checks now hold FOR KEY SHARE on both routes.
	statistics.wait(t, "statistics insert")

	importDone := make(chan error, 1)
	go func() {
		_, err := InsertAndGetProxiesWithWorkspace(input, a.ID)
		importDone <- err
	}()
	if err := awaitError(t, importDone, "re-import beside open statistics transaction"); err != nil {
		t.Fatal(err)
	}
	statistics.release()
	if err := awaitError(t, statisticsDone, "statistics transaction"); err != nil {
		t.Fatal(err)
	}
}

func TestStatisticsProceedWhileReimportHoldsRouteLocksPostgres(t *testing.T) {
	db, a, _, judge := importLockFixture(t)
	input := lockTestRoutes(20, 2)
	saved, err := InsertAndGetProxiesWithWorkspace(input, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The re-import holds FOR KEY SHARE on both routes when it reaches the
	// credentials update.
	reimport := pauseBeforeExec(t, db, "UPDATE user_proxies AS managed")
	importDone := make(chan error, 1)
	go func() {
		_, err := InsertAndGetProxiesWithWorkspace(input, a.ID)
		importDone <- err
	}()
	reimport.wait(t, "re-import")

	statisticsDone := make(chan error, 1)
	go func() {
		statisticsDone <- InsertProxyStatistics(context.Background(), []domain.ProxyStatistic{
			lockTestStatistic(saved[1].ID, judge.ID, a.ID, "1-0"),
			lockTestStatistic(saved[0].ID, judge.ID, a.ID, "2-0"),
		}, 0)
	}()
	if err := awaitError(t, statisticsDone, "statistics beside open re-import"); err != nil {
		t.Fatal(err)
	}
	reimport.release()
	if err := awaitError(t, importDone, "re-import"); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentImportsOfOneNewRouteShareItsIDPostgres(t *testing.T) {
	db, a, b, _ := importLockFixture(t)
	input := lockTestRoutes(30, 1)
	first := pauseAfterCreate(t, db, "proxies")
	type outcome struct {
		saved []domain.Proxy
		err   error
	}
	firstDone, secondDone := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		saved, err := InsertAndGetProxiesWithWorkspace(input, a.ID)
		firstDone <- outcome{saved, err}
	}()
	first.wait(t, "first import")
	go func() {
		saved, err := InsertAndGetProxiesWithWorkspace(input, b.ID)
		secondDone <- outcome{saved, err}
	}()
	// The second import missed the uncommitted route and waits on it.
	waitForLockWait(t, db, `INSERT INTO "proxies"`)
	first.release()

	var results [2]outcome
	for i, done := range []chan outcome{firstDone, secondDone} {
		select {
		case results[i] = <-done:
		case <-time.After(lockTestTimeout):
			t.Fatal("import did not finish")
		}
		if results[i].err != nil {
			t.Fatal(results[i].err)
		}
	}
	if results[0].saved[0].ID != results[1].saved[0].ID {
		t.Fatalf("imports resolved IDs %d and %d", results[0].saved[0].ID, results[1].saved[0].ID)
	}
	var stored []domain.Proxy
	if err := db.Where("host = ?", input[0].IP).Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || !stored[0].CreatedAt.Equal(results[0].saved[0].CreatedAt) {
		t.Fatalf("conflict arm changed the winning route: %d rows", len(stored))
	}
	var owners int64
	if err := db.Model(&domain.ManagedProxy{}).Where("proxy_id = ?", stored[0].ID).Count(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if owners != 2 {
		t.Fatalf("route has %d owners, want 2", owners)
	}
}

func TestMixedReimportDoesNotResurrectConcurrentDeletionPostgres(t *testing.T) {
	db, w := reimportUsageFixture(t, domain.WorkspaceOverageUnlimited, 0)
	managed := domain.Proxy{IP: "192.0.2.81", Port: 8080}
	saved, err := InsertAndGetProxiesWithWorkspace([]domain.Proxy{managed}, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	fresh := domain.Proxy{IP: "192.0.2.82", Port: 8080}
	pause := pauseBeforeExec(t, db, "UPDATE user_proxies AS managed")
	importDone := make(chan error, 1)
	go func() {
		_, err := InsertAndGetProxiesWithWorkspace([]domain.Proxy{managed, fresh}, w.ID)
		importDone <- err
	}()
	pause.wait(t, "mixed re-import")
	ctx, cancel := context.WithTimeout(context.Background(), lockTestTimeout)
	defer cancel()
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("workspace_id = ? AND proxy_id = ?", w.ID, saved[0].ID).Delete(&domain.ManagedProxy{}).Error; err != nil {
			return err
		}
		return refreshWorkspaceUsageActiveRoutes(tx, w.ID)
	}); err != nil {
		t.Fatal(err)
	}
	pause.release()
	if err := awaitError(t, importDone, "mixed re-import"); err != nil {
		t.Fatal(err)
	}
	var owned []domain.ManagedProxy
	if err := db.Where("workspace_id = ?", w.ID).Find(&owned).Error; err != nil {
		t.Fatal(err)
	}
	if len(owned) != 1 || owned[0].ProxyID == saved[0].ID {
		t.Fatalf("deleted management was resurrected or the new route is unmanaged: %+v", owned)
	}
	if usage := reimportUsagePeriod(t, db, w.ID); usage.ActiveRoutes != 1 {
		t.Fatalf("active routes = %d, want 1", usage.ActiveRoutes)
	}
}

func TestOrphanCleanupSkipsRoutesAnImportHoldsPostgres(t *testing.T) {
	db, w := reimportUsageFixture(t, domain.WorkspaceOverageUnlimited, 0)
	input := lockTestRoutes(40, 2)
	orphans := orphanLockTestRoutes(t, db, w.ID, input)
	pause := pauseAfterCreate(t, db, "user_proxies")
	type outcome struct {
		saved []domain.Proxy
		err   error
	}
	importDone := make(chan outcome, 1)
	go func() {
		saved, err := InsertAndGetProxiesWithWorkspace(input, w.ID)
		importDone <- outcome{saved, err}
	}()
	// The import holds FOR KEY SHARE on both routes and has inserted, but not
	// committed, their management.
	pause.wait(t, "import")
	ctx, cancel := context.WithTimeout(context.Background(), lockTestTimeout)
	defer cancel()
	page, err := DeleteOrphanProxiesPage(ctx, nil, 0)
	if err != nil {
		t.Fatalf("cleanup waited on the import or failed: %v", err)
	}
	if page.Examined != 2 || page.Deleted != 0 {
		t.Fatalf("cleanup page = %+v, want two examined and none deleted", page)
	}
	pause.release()
	var result outcome
	select {
	case result = <-importDone:
	case <-time.After(lockTestTimeout):
		t.Fatal("import did not finish")
	}
	if result.err != nil {
		t.Fatal(result.err)
	}
	for i := range orphans {
		if result.saved[i].ID != orphans[i].ID {
			t.Fatalf("route %d changed ID from %d to %d", i, orphans[i].ID, result.saved[i].ID)
		}
	}
}

func TestImportWaitsForOrphanCleanupAndRecreatesDeletedRoutesPostgres(t *testing.T) {
	db, w := reimportUsageFixture(t, domain.WorkspaceOverageUnlimited, 0)
	input := lockTestRoutes(50, 2)
	orphans := orphanLockTestRoutes(t, db, w.ID, input)
	pause := pauseBeforeExec(t, db, "DELETE FROM proxies WHERE id IN")
	type cleanupOutcome struct {
		page OrphanProxyCleanupPage
		err  error
	}
	cleanupDone := make(chan cleanupOutcome, 1)
	go func() {
		page, err := DeleteOrphanProxiesPage(context.Background(), nil, 0)
		cleanupDone <- cleanupOutcome{page, err}
	}()
	// Cleanup holds FOR UPDATE on both routes.
	pause.wait(t, "cleanup")
	type importOutcome struct {
		saved []domain.Proxy
		err   error
	}
	importDone := make(chan importOutcome, 1)
	go func() {
		saved, err := InsertAndGetProxiesWithWorkspace(input, w.ID)
		importDone <- importOutcome{saved, err}
	}()
	waitForLockWait(t, db, "SELECT p.hash, p.id")
	pause.release()

	var cleanup cleanupOutcome
	select {
	case cleanup = <-cleanupDone:
	case <-time.After(lockTestTimeout):
		t.Fatal("cleanup did not finish")
	}
	if cleanup.err != nil || cleanup.page.Deleted != 2 {
		t.Fatalf("cleanup = %+v, %v", cleanup.page, cleanup.err)
	}
	var imported importOutcome
	select {
	case imported = <-importDone:
	case <-time.After(lockTestTimeout):
		t.Fatal("import did not finish")
	}
	if imported.err != nil {
		t.Fatal(imported.err)
	}
	for i := range orphans {
		if imported.saved[i].ID == 0 || imported.saved[i].ID == orphans[i].ID {
			t.Fatalf("route %d was not recreated: old ID %d, new ID %d", i, orphans[i].ID, imported.saved[i].ID)
		}
	}
	var owned int64
	if err := db.Model(&domain.ManagedProxy{}).Where("workspace_id = ?", w.ID).Count(&owned).Error; err != nil {
		t.Fatal(err)
	}
	if owned != 2 {
		t.Fatalf("workspace manages %d routes, want 2", owned)
	}
}

func TestOrphanCleanupPageLocksOnlyTheIDsItExaminedPostgres(t *testing.T) {
	db := setupProxyIngestionPostgresTest(t)
	first := domain.Proxy{IP: "192.0.2.71", Port: 8080}
	if err := db.Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	late := db.Begin()
	defer late.Rollback()
	gap := domain.Proxy{IP: "192.0.2.72", Port: 8080}
	if err := late.Create(&gap).Error; err != nil {
		t.Fatal(err)
	}
	third := domain.Proxy{IP: "192.0.2.73", Port: 8080}
	if err := db.Create(&third).Error; err != nil {
		t.Fatal(err)
	}
	if !(first.ID < gap.ID && gap.ID < third.ID) {
		t.Fatalf("IDs %d, %d, %d are not interleaved", first.ID, gap.ID, third.ID)
	}
	// Commit the gap route after the page has read its ID list and before it
	// locks candidates.
	name := "test:commit_gap_route"
	var committed sync.Once
	if err := db.Callback().Row().Before("gorm:row").Register(name, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE OF p SKIP LOCKED") {
			committed.Do(func() {
				if err := late.Commit().Error; err != nil {
					t.Error(err)
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Row().Remove(name) })

	page, err := DeleteOrphanProxiesPage(context.Background(), nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if page.Examined != 2 || page.Deleted != 2 || page.Next != nil {
		t.Fatalf("page = %+v, want two examined, two deleted and the pass ended", page)
	}
	var remaining []uint64
	if err := db.Model(&domain.Proxy{}).Pluck("id", &remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0] != gap.ID {
		t.Fatalf("remaining routes %v, want only the late route %d", remaining, gap.ID)
	}
	page, err = DeleteOrphanProxiesPage(context.Background(), nil, 2)
	if err != nil || page.Deleted != 1 {
		t.Fatalf("next pass = %+v, %v; want the late route deleted", page, err)
	}
}

func TestOrphanCleanupPassAdvancesThroughSparseInventoryPostgres(t *testing.T) {
	db, w := reimportUsageFixture(t, domain.WorkspaceOverageUnlimited, 0)
	low := orphanLockTestRoutes(t, db, w.ID, lockTestRoutes(60, 1))[0]
	if _, err := InsertAndGetProxiesWithWorkspace(lockTestRoutes(61, 30), w.ID); err != nil {
		t.Fatal(err)
	}
	other := domain.Workspace{Name: "Sparse orphan"}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	high := orphanLockTestRoutes(t, db, other.ID, lockTestRoutes(91, 1))[0]
	// Something else holds the low orphan, so the first pass skips it.
	holder := db.Begin()
	defer holder.Rollback()
	if err := holder.Exec("SELECT id FROM proxies WHERE id = ? FOR KEY SHARE", low.ID).Error; err != nil {
		t.Fatal(err)
	}

	var cursor *OrphanProxyCleanupCursor
	var pages, deleted int64
	advancedEmpty := false
	for {
		page, err := DeleteOrphanProxiesPage(context.Background(), cursor, 5)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		deleted += page.Deleted
		if page.Examined == 5 && page.Deleted == 0 && page.Next != nil {
			advancedEmpty = true
		}
		// Carrying the cursor stands in for consecutive scheduled runs.
		cursor = page.Next
		if cursor == nil {
			break
		}
	}
	if pages != 7 || deleted != 1 || !advancedEmpty {
		t.Fatalf("pass took %d pages and deleted %d (advanced on empty page: %v); want 7 pages and the high orphan", pages, deleted, advancedEmpty)
	}
	var remaining int64
	if err := db.Model(&domain.Proxy{}).Where("id IN ?", []uint64{low.ID, high.ID}).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("%d of the two orphans remain, want only the skipped one", remaining)
	}
	holder.Rollback()
	if removed, err := DeleteOrphanProxies(context.Background()); err != nil || removed != 1 {
		t.Fatalf("next pass removed %d, %v; want the previously skipped orphan", removed, err)
	}
}

func TestOrphanCleanupDeleteRechecksOwnersAndRecentHistoryPostgres(t *testing.T) {
	db, a, _, judge := importLockFixture(t)
	routes := lockTestRoutes(100, 3)
	for i := range routes {
		if err := db.Create(&routes[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	// The locking statement selected all three; before the delete, one gained
	// an owner and one a statistic inside the alert window.
	if err := db.Create(&domain.ManagedProxy{WorkspaceID: a.ID, ProxyID: routes[1].ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&domain.ProxyStatistic{ProxyID: routes[2].ID, ProtocolID: 1, JudgeID: judge.ID, CreatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().Add(-time.Hour)
	deleted, err := deleteLockedOrphanProxies(db, []uint64{routes[0].ID, routes[1].ID, routes[2].ID}, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("guarded delete removed %d routes, want only the true orphan", deleted)
	}
}

func TestMissingRouteInsertAssignsOnlyCreatedAtPostgres(t *testing.T) {
	db := setupProxyIngestionPostgresTest(t)
	statement := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		return missingRouteInsert(tx).Create(&[]domain.Proxy{{IP: "192.0.2.90", Port: 8080}})
	})
	if !strings.Contains(statement, `ON CONFLICT ("hash") DO UPDATE SET "created_at"=proxies.created_at`) ||
		!strings.Contains(statement, `RETURNING "id","hash"`) || strings.Contains(statement, `"hash"="excluded"."hash"`) {
		t.Fatalf("conflict arm must assign only created_at and return id and hash:\n%s", statement)
	}
	// A unique index containing created_at would make the conflict arm a key
	// update with an exclusive lock again.
	var unique int64
	if err := db.Raw(`SELECT count(*) FROM pg_index i
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
WHERE i.indrelid = 'proxies'::regclass AND i.indisunique AND a.attname = 'created_at'`).Scan(&unique).Error; err != nil {
		t.Fatal(err)
	}
	if unique != 0 {
		t.Fatal("a unique index on proxies includes created_at")
	}
}

func TestImportMapsMixedRoutesByHashAcrossBatchesPostgres(t *testing.T) {
	db, a, b, _ := importLockFixture(t)
	const count = 70000 // crosses the 65,533-hash lookup chunk
	all := make([]domain.Proxy, count)
	for i := range all {
		all[i] = domain.Proxy{IP: fmt.Sprintf("10.%d.%d.%d", i/65536, (i/256)%256, i%256), Port: 8080}
	}
	existing := make([]domain.Proxy, 0, count/2)
	for i := 0; i < count; i += 2 {
		existing = append(existing, all[i])
	}
	first, err := InsertAndGetProxiesWithWorkspace(existing, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstIDs := make(map[string]uint64, len(first))
	for _, proxy := range first {
		firstIDs[fmt.Sprintf("%s:%d", proxy.IP, proxy.Port)] = proxy.ID
	}
	if err := db.Model(&domain.ManagedProxy{}).Where("workspace_id = ? AND proxy_id = ?", a.ID, first[0].ID).
		Updates(map[string]any{"state": domain.ManagedProxyStatePaused, "pause_reason": domain.ManagedProxyPauseReasonManual}).Error; err != nil {
		t.Fatal(err)
	}

	// Reverse the input, repeat a few routes and add routes that differ only
	// by credentials.
	input := make([]domain.Proxy, 0, count+20)
	for i := count - 1; i >= 0; i-- {
		input = append(input, all[i])
	}
	input = append(input, all[:10]...)
	for i := 0; i < 10; i++ {
		variant := all[i]
		variant.Username, variant.Password = fmt.Sprintf("user-%d", i), fmt.Sprintf("secret-%d", i)
		input = append(input, variant)
	}
	saved, err := InsertAndGetProxiesWithWorkspace(input, a.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != count+10 {
		t.Fatalf("import returned %d routes, want %d", len(saved), count+10)
	}
	seen := make(map[uint64]bool, len(saved))
	for i, proxy := range saved {
		want := input[i]
		if i >= count {
			want = input[i+10] // the repeated routes collapse into their first occurrence
		}
		if proxy.IP != want.IP || proxy.Port != want.Port || proxy.Username != want.Username || proxy.Password != want.Password {
			t.Fatalf("result %d is %s:%d (%q), want %s:%d (%q) in input order", i, proxy.IP, proxy.Port, proxy.Username, want.IP, want.Port, want.Username)
		}
		if seen[proxy.ID] {
			t.Fatalf("route ID %d returned twice", proxy.ID)
		}
		seen[proxy.ID] = true
		if id, ok := firstIDs[fmt.Sprintf("%s:%d", proxy.IP, proxy.Port)]; ok && want.Username == "" && proxy.ID != id {
			t.Fatalf("existing route %s:%d changed ID from %d to %d", proxy.IP, proxy.Port, id, proxy.ID)
		}
	}
	var paused domain.ManagedProxy
	if err := db.Where("workspace_id = ? AND proxy_id = ?", a.ID, first[0].ID).First(&paused).Error; err != nil {
		t.Fatal(err)
	}
	if paused.State != domain.ManagedProxyStatePaused {
		t.Fatal("re-import changed an existing lifecycle state")
	}
	for _, workspace := range []domain.Workspace{a, b} {
		var managed int64
		if err := db.Model(&domain.ManagedProxy{}).Joins("JOIN proxies p ON p.id = user_proxies.proxy_id").
			Where("user_proxies.workspace_id = ? AND p.host LIKE '10.%'", workspace.ID).Count(&managed).Error; err != nil {
			t.Fatal(err)
		}
		if managed != int64(count+10) {
			t.Fatalf("workspace %d manages %d routes, want %d", workspace.ID, managed, count+10)
		}
	}
}
