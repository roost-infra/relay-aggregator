package postgres

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// PostgreSQL SQLSTATE codes mapped to the usage store sentinels.
const (
	sqlStateUniqueViolation     = "23505"
	sqlStateForeignKeyViolation = "23503"
)

// mapError translates the PostgreSQL constraint errors the store contract
// defines into the usage sentinel errors. Everything else is returned
// unchanged so callers can still inspect the driver error.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case sqlStateUniqueViolation:
		// A duplicate request id, client idempotency key, attempt id,
		// settlement or outbox key.
		return fmt.Errorf("%w: %s", usage.ErrAlreadyExists, constraintName(pgErr))
	case sqlStateForeignKeyViolation:
		// An attempt (or another child row) referenced a missing request.
		return fmt.Errorf("%w: %s", usage.ErrNotFound, constraintName(pgErr))
	default:
		return err
	}
}

func constraintName(pgErr *pgconn.PgError) string {
	if pgErr.ConstraintName != "" {
		return pgErr.ConstraintName
	}
	if pgErr.TableName != "" {
		return pgErr.TableName
	}
	return "constraint violation"
}
