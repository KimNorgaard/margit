package collabdb

import (
	"context"
	"database/sql"
)

var NewDatabase = newDatabase

// BootstrapVersion creates the schema as the build with that version did.
func BootstrapVersion(ctx context.Context, db *sql.DB, version int) error {
	return schema[:version].create(ctx, db)
}
