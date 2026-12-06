// Package keys reads the members' LLM keys from a table an administrator
// keeps: one row per member, the member's email and their LiteLLM virtual
// key. The gateway only reads it, every transaction read-only; who may read
// or change it is the database's grants. The table and its two columns are
// named in the settings.
package keys

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Table names the administrator's table: Name may carry a schema
// (keys.member_llm_key); EmailColumn and KeyColumn are its two columns.
type Table struct {
	Name, EmailColumn, KeyColumn string
}

// Source is the key table.
type Source struct {
	pool  *pgxpool.Pool
	query string
}

// Open connects to the database that holds the table, read-only, and checks
// that the table and its columns can be read. Its errors never carry the
// URL's password.
func Open(ctx context.Context, url string, t Table) (*Source, error) {
	table, err := identifier(t.Name, 2)
	if err != nil {
		return nil, fmt.Errorf("the key table %q: %w", t.Name, err)
	}
	email, err := identifier(t.EmailColumn, 1)
	if err != nil {
		return nil, fmt.Errorf("the email column %q: %w", t.EmailColumn, err)
	}
	key, err := identifier(t.KeyColumn, 1)
	if err != nil {
		return nil, fmt.Errorf("the key column %q: %w", t.KeyColumn, err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("the key database URL does not parse")
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the key database: %w", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`SELECT %s, %s FROM %s LIMIT 0`, email, key, table)); err != nil {
		pool.Close()
		return nil, fmt.Errorf("read the key table %s (%s, %s): %w", t.Name, t.EmailColumn, t.KeyColumn, err)
	}
	return &Source{
		pool:  pool,
		query: fmt.Sprintf(`SELECT coalesce(%s, '') FROM %s WHERE lower(btrim(%s)) = $1 LIMIT 2`, key, table, email),
	}, nil
}

// identifier quotes a name of at most parts dot-separated parts.
func identifier(name string, parts int) (string, error) {
	p := strings.Split(name, ".")
	if len(p) > parts {
		return "", fmt.Errorf("has more than %d parts", parts)
	}
	for _, s := range p {
		if s == "" {
			return "", errors.New("is empty or has an empty part")
		}
	}
	return pgx.Identifier(p).Sanitize(), nil
}

// Close closes the connections.
func (s *Source) Close() { s.pool.Close() }

// Key returns the member's key, or "" when the table holds none for the
// email (compared without case or surrounding space). Two rows for one
// member is an error: the gateway does not pick one.
func (s *Source) Key(ctx context.Context, email string) (string, error) {
	rows, err := s.pool.Query(ctx, s.query, strings.ToLower(strings.TrimSpace(email)))
	if err != nil {
		return "", err
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return strings.TrimSpace(found[0]), nil
	}
	return "", fmt.Errorf("the key table holds more than one row for %s", email)
}
