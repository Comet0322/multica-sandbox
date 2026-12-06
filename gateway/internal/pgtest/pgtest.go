// Package pgtest gives a test a Postgres schema of its own.
package pgtest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Schema makes a schema of the test's own in the database
// GATEWAY_TEST_DATABASE_URL names, dropped when the test ends, and returns a
// URL that selects it and a connection to it. It skips the test when the
// variable is unset.
func Schema(t *testing.T) (string, *pgx.Conn) {
	t.Helper()
	base := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("GATEWAY_TEST_DATABASE_URL must be a postgres:// URL: %v", err)
	}
	schema := "gateway_test_" + strings.ToLower(rand.Text()[:12])
	quoted := pgx.Identifier{schema}.Sanitize()
	conn, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), statement("CREATE SCHEMA", quoted)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := conn.Exec(ctx, statement("DROP SCHEMA", quoted, "CASCADE")); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
		conn.Close(ctx)
	})
	if _, err := conn.Exec(t.Context(), statement("SET search_path TO", quoted)); err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), conn
}

// statement joins the words of a statement that takes no parameters (DDL
// cannot). The only name in it is the schema's, quoted by
// pgx.Identifier.Sanitize.
func statement(words ...string) string { return strings.Join(words, " ") }
