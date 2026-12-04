package devseed

import (
	"testing"

	"maglane/internal/platform/pg"
	testdb "maglane/internal/testkit/db"

	"gorm.io/gorm"
)

// setupDevSeedPostgres opens an isolated, migrated PostgreSQL schema from the
// test kit and makes it the shared pool handle for one test. It skips outside
// integration mode.
func setupDevSeedPostgres(t testing.TB) *gorm.DB {
	t.Helper()
	db := testdb.OpenPostgres(t)
	previous := pg.DB
	pg.DB = db
	t.Cleanup(func() { pg.DB = previous })
	return db
}
