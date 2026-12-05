package multica

import "context"

// ExecForTest runs sql on db's connections.
func ExecForTest(ctx context.Context, db *DB, sql string) error {
	_, err := db.pool.Exec(ctx, sql)
	return err
}
