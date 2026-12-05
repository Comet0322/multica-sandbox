// Package keys keeps the members' LLM keys in the gateway's own Postgres
// database: one key per member email and provider. A key is sealed with
// AES-256-GCM before it is written, its email and provider as additional
// data, so a dump of the database holds no usable key.
package keys

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"sandbox-gateway/policy"
)

// migrations are applied in order, each once; a migration's version is its
// index plus one. Append only.
var migrations = []string{
	`CREATE TABLE llm_key (
		email      text NOT NULL,
		provider   text NOT NULL,
		sealed     bytea NOT NULL,
		updated_at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (email, provider)
	)`,
}

// Store is the key database.
type Store struct {
	pool *pgxpool.Pool
	aead cipher.AEAD
}

// Open connects to the key database and brings its schema up to date.
// sealKey is the 32-byte AES-256 key the LLM keys are sealed with. Its
// errors never carry the URL's password.
func Open(ctx context.Context, url string, sealKey []byte) (*Store, error) {
	if len(sealKey) != 32 {
		return nil, fmt.Errorf("the seal key is %d bytes, want 32", len(sealKey))
	}
	block, err := aes.NewCipher(sealKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("the key database URL does not parse")
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the key database: %w", err)
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate the key database: %w", err)
	}
	return &Store{pool: pool, aead: aead}, nil
}

// migrate applies the migrations not yet applied, under a transaction-wide
// advisory lock so that gateways starting together take turns.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('sandbox-gateway schema'))`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version int PRIMARY KEY)`); err != nil {
			return err
		}
		var applied int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_version`).Scan(&applied); err != nil {
			return err
		}
		for v := applied + 1; v <= len(migrations); v++ {
			if _, err := tx.Exec(ctx, migrations[v-1]); err != nil {
				return fmt.Errorf("migration %d: %w", v, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_version VALUES ($1)`, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close closes the connections.
func (s *Store) Close() { s.pool.Close() }

// normal is the form an email is kept and looked up in.
func normal(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func additional(email string, p policy.Provider) []byte {
	return []byte(email + "\x00" + string(p))
}

// Set keeps key as the member's key for provider p, replacing any.
func (s *Store) Set(ctx context.Context, email string, p policy.Provider, key string) error {
	email = normal(email)
	nonce := make([]byte, s.aead.NonceSize())
	rand.Read(nonce)
	sealed := s.aead.Seal(nonce, nonce, []byte(key), additional(email, p))
	_, err := s.pool.Exec(ctx, `
		INSERT INTO llm_key (email, provider, sealed) VALUES ($1, $2, $3)
		ON CONFLICT (email, provider) DO UPDATE SET sealed = excluded.sealed, updated_at = now()`,
		email, string(p), sealed)
	return err
}

// Delete removes the member's key for provider p, and reports whether there
// was one.
func (s *Store) Delete(ctx context.Context, email string, p policy.Provider) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM llm_key WHERE email = $1 AND provider = $2`, normal(email), string(p))
	return tag.RowsAffected() > 0, err
}

// Keys returns the member's keys by provider; a member with none gets an
// empty map. A key that does not open (the seal key changed) is an error.
func (s *Store) Keys(ctx context.Context, email string) (map[policy.Provider]string, error) {
	email = normal(email)
	rows, err := s.pool.Query(ctx, `SELECT provider, sealed FROM llm_key WHERE email = $1`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[policy.Provider]string{}
	for rows.Next() {
		var (
			p      string
			sealed []byte
		)
		if err := rows.Scan(&p, &sealed); err != nil {
			return nil, err
		}
		n := s.aead.NonceSize()
		if len(sealed) < n {
			return nil, fmt.Errorf("the %s key of %s is not sealed", p, email)
		}
		key, err := s.aead.Open(nil, sealed[:n], sealed[n:], additional(email, policy.Provider(p)))
		if err != nil {
			return nil, fmt.Errorf("the %s key of %s does not open: was the seal key changed?", p, email)
		}
		out[policy.Provider(p)] = string(key)
	}
	return out, rows.Err()
}
