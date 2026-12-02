package pg

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

func IsUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	normalized := strings.ToLower(err.Error())
	return strings.Contains(normalized, "duplicate key value violates unique constraint") ||
		strings.Contains(normalized, "unique constraint failed")
}

// LockConflictCode returns PostgreSQL SQLSTATE 40P01 (deadlock detected) or
// 40001 (serialization failure) when err carries one, and "" otherwise.
func LockConflictCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001") {
		return pgErr.Code
	}
	return ""
}

// IsLockNotAvailable reports PostgreSQL SQLSTATE 55P03, which a statement
// returns when lock_timeout expires before it acquires a lock.
func IsLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}
