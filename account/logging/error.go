package logging

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
)

// DatabaseError records diagnostics without copying connection strings or SQL values.
func DatabaseError(err error) slog.Attr {
	fields := []any{"type", fmt.Sprintf("%T", err)}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		fields = append(fields, "sqlstate", pgErr.Code)
	}
	return slog.Group("error", fields...)
}
