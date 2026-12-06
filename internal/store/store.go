// Package store keeps the core's dispatch record in Postgres: the pods the
// core holds and the tasks it claimed, so a manager that restarts takes over
// what the previous run left. It implements core.Store.
//
// It also holds the one leadership over the record, so that of several
// replicas only one writes it: a replica acquires it as a new term, renews
// it, and releases it, on Postgres's clock. Every write of the record checks,
// in the statement that writes, that the store still holds the term it was
// elected in; a store another replica took over from writes nothing and
// returns core.ErrDeposed.
//
// A task's payload is kept encrypted with AES-256-GCM, the task ID as
// additional data, and only while the task is placed or handed. One that
// does not decrypt (the key changed) is loaded as none. A task's email is
// never kept.
package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"sandbox-manager/internal/core"
)

// Retention is how long PruneLoop keeps a pod that is gone, and a task that
// ended and whose failure report the source took.
const Retention = 30 * 24 * time.Hour

//go:embed migrations/*.sql
var migrations embed.FS

// Config is what Open needs.
type Config struct {
	// URL is the Postgres connection string.
	URL string
	// PayloadKey is the AES-256 key, 32 bytes, that task payloads are
	// encrypted with.
	PayloadKey []byte
	// Replica names the replica the store writes for in the leadership. Two
	// live replicas must not share it: one that comes back under the name
	// of one that died takes the leadership over at once.
	Replica string
	// Log is the store's logger. Nil means slog.Default().
	Log *slog.Logger
}

// Store is the dispatch record in Postgres.
type Store struct {
	pool    *pgxpool.Pool
	aead    cipher.AEAD
	log     *slog.Logger
	replica string
	// term is the term of the leadership the store holds, 0 while it holds
	// none. It writes only under it.
	term atomic.Int64
}

var _ core.Store = (*Store)(nil)

// Open connects to the database and brings its schema up to date. Its
// errors never carry the URL's password.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Replica == "" {
		return nil, errors.New("the store needs the replica's name")
	}
	aead, err := newAEAD(cfg.PayloadKey)
	if err != nil {
		return nil, err
	}
	pcfg, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		// pgx takes the password out of a parse error only as best it can.
		return nil, errors.New("the database URL does not parse")
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	if err := migrate(ctx, pcfg.ConnConfig, cfg.Log); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate the database: %w", err)
	}
	return &Store{pool: pool, aead: aead, log: cfg.Log, replica: cfg.Replica}, nil
}

// migrate runs the migrations not yet applied, holding an advisory lock so
// that managers starting together take turns. It uses connections of its
// own, closed when it returns, so the lock never outlives it.
func migrate(ctx context.Context, conn *pgx.ConnConfig, log *slog.Logger) error {
	dir, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return err
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	db := stdlib.OpenDB(*conn.Copy())
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, dir,
		goose.WithTableName("schema_version"),
		goose.WithSessionLocker(locker),
	)
	if err != nil {
		return err
	}
	applied, err := p.Up(ctx)
	for _, m := range applied {
		log.Info("database migrated", "version", m.Source.Version, "file", m.Source.Path)
	}
	return err
}

// Close closes the connections.
func (s *Store) Close() {
	s.pool.Close()
}

// fence selects the leader row while the store holds the leadership of its
// term ($1 the replica, $2 the term), and locks it until the transaction
// ends: an acquisition waits for a write in flight to commit, and a write
// that waited for an acquisition finds the new term and writes nothing.
const fence = `name = 'manager' AND holder = $1 AND generation = $2`

const upsertPod = `
INSERT INTO pods (id, state, phase, tenant, kind, key, since, until, created_at, ready_at, gone_at, gone_why)
SELECT $3::text, $4::text, $5::text, $6::text, $7::text, $8::text, $9::timestamptz, $10::timestamptz,
	$11::timestamptz, $12::timestamptz, $13::timestamptz, $14::text
FROM leader WHERE ` + fence + ` FOR SHARE
ON CONFLICT (id) DO UPDATE SET
	state = excluded.state, phase = excluded.phase, tenant = excluded.tenant,
	kind = excluded.kind, key = excluded.key, since = excluded.since,
	until = excluded.until, created_at = excluded.created_at,
	ready_at = excluded.ready_at, gone_at = excluded.gone_at,
	gone_why = excluded.gone_why`

const upsertTask = `
INSERT INTO tasks (id, tenant, kind, key, pod, state, payload, claimed_at, started_at, ended_at, end_reason, fail_reason, fail_pending)
SELECT $3::text, $4::text, $5::text, $6::text, nullif($7::text, ''), $8::text, $9::bytea, $10::timestamptz,
	$11::timestamptz, $12::timestamptz, $13::text, $14::text, $15::boolean
FROM leader WHERE ` + fence + ` FOR SHARE
ON CONFLICT (id) DO UPDATE SET
	tenant = excluded.tenant, kind = excluded.kind, key = excluded.key,
	pod = excluded.pod, state = excluded.state, payload = excluded.payload,
	claimed_at = excluded.claimed_at, started_at = excluded.started_at,
	ended_at = excluded.ended_at, end_reason = excluded.end_reason,
	fail_reason = excluded.fail_reason, fail_pending = excluded.fail_pending`

// Write saves the rows in one transaction, each replacing the row of the
// same ID, while the store holds the leadership. Once another replica took
// it over, it writes nothing and returns core.ErrDeposed.
func (s *Store) Write(ctx context.Context, pods []core.PodRow, tasks []core.TaskRow) error {
	if len(pods)+len(tasks) == 0 {
		return nil
	}
	term := s.term.Load()
	if term == 0 {
		return fmt.Errorf("write the dispatch record: not the leader: %w", core.ErrDeposed)
	}
	b := &pgx.Batch{}
	for _, p := range pods {
		b.Queue(upsertPod, s.replica, term, p.ID, podState(p), p.Phase, p.Tenant, p.Kind, p.Key,
			tz{&p.Since}, tz{&p.Until}, tz{&p.CreatedAt}, tz{&p.ReadyAt}, tz{&p.GoneAt}, p.GoneWhy)
	}
	for _, t := range tasks {
		b.Queue(upsertTask, s.replica, term, t.ID, t.Tenant, t.Kind, t.Key, t.PodID, t.State, sealPayload(s.aead, t),
			tz{&t.ClaimedAt}, tz{&t.StartedAt}, tz{&t.EndedAt}, t.EndReason, t.FailReason, t.FailPending)
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		br := tx.SendBatch(ctx, b)
		defer br.Close()
		for range b.Len() {
			tag, err := br.Exec()
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return core.ErrDeposed
			}
		}
		return br.Close()
	})
	if errors.Is(err, core.ErrDeposed) {
		s.term.CompareAndSwap(term, 0)
		return fmt.Errorf("write the dispatch record: another replica leads: %w", err)
	}
	if err != nil {
		return fmt.Errorf("write the dispatch record: %w", err)
	}
	return nil
}

// podState is the state column of a pod row: gone once the core let it go.
func podState(p core.PodRow) string {
	if p.GoneAt.IsZero() {
		return "ready"
	}
	return "gone"
}

const loadPods = `
SELECT id, phase, tenant, kind, key, since, until, created_at, ready_at, gone_at, gone_why
FROM pods WHERE state <> 'gone' ORDER BY ready_at, id`

const loadTasks = `
SELECT id, tenant, kind, key, coalesce(pod, ''), state, payload, claimed_at, started_at, ended_at, end_reason, fail_reason, fail_pending
FROM tasks WHERE state <> 'ended' OR fail_pending ORDER BY claimed_at, id`

// Load reads, from one snapshot, the pods that are not gone in the order
// they were acquired, and the tasks that did not end or whose failure report
// is pending in the order they were claimed. A payload that does not
// decrypt is logged and loaded as none.
func (s *Store) Load(ctx context.Context) (core.Record, error) {
	var rec core.Record
	snapshot := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, snapshot, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, loadPods)
		pods, err := pgx.CollectRows(rows, scanPod)
		if err != nil {
			return err
		}
		rows, _ = tx.Query(ctx, loadTasks)
		tasks, err := pgx.CollectRows(rows, s.scanTask)
		if err != nil {
			return err
		}
		rec = core.Record{Pods: pods, Tasks: tasks}
		return nil
	})
	if err != nil {
		return core.Record{}, fmt.Errorf("load the dispatch record: %w", err)
	}
	return rec, nil
}

func scanPod(row pgx.CollectableRow) (core.PodRow, error) {
	var p core.PodRow
	err := row.Scan(&p.ID, &p.Phase, &p.Tenant, &p.Kind, &p.Key,
		tz{&p.Since}, tz{&p.Until}, tz{&p.CreatedAt}, tz{&p.ReadyAt}, tz{&p.GoneAt}, &p.GoneWhy)
	return p, err
}

func (s *Store) scanTask(row pgx.CollectableRow) (core.TaskRow, error) {
	var t core.TaskRow
	var sealed []byte
	err := row.Scan(&t.ID, &t.Tenant, &t.Kind, &t.Key, &t.PodID, &t.State, &sealed,
		tz{&t.ClaimedAt}, tz{&t.StartedAt}, tz{&t.EndedAt}, &t.EndReason, &t.FailReason, &t.FailPending)
	if err != nil {
		return t, err
	}
	if t.Payload, err = openPayload(s.aead, t.ID, sealed); err != nil {
		s.log.Error("load a task without its payload", "task_id", t.ID, "error", err)
	}
	return t, nil
}

// Prune deletes the pods that went before before, and the tasks that ended
// before before and whose failure report is not pending, while the store
// holds the leadership.
func (s *Store) Prune(ctx context.Context, before time.Time) (pods, tasks int64, err error) {
	term := s.term.Load()
	if term == 0 {
		return 0, 0, fmt.Errorf("prune the dispatch record: not the leader: %w", core.ErrDeposed)
	}
	const fenced = ` AND EXISTS (SELECT FROM leader WHERE ` + fence + ` FOR SHARE)`
	tag, err := s.pool.Exec(ctx, `DELETE FROM pods WHERE state = 'gone' AND gone_at < $3`+fenced, s.replica, term, before)
	if err != nil {
		return 0, 0, fmt.Errorf("prune the pods: %w", err)
	}
	pods = tag.RowsAffected()
	tag, err = s.pool.Exec(ctx, `DELETE FROM tasks WHERE state = 'ended' AND NOT fail_pending AND ended_at < $3`+fenced, s.replica, term, before)
	if err != nil {
		return pods, 0, fmt.Errorf("prune the tasks: %w", err)
	}
	return pods, tag.RowsAffected(), nil
}

// PruneLoop prunes what is older than Retention now and then hourly, until
// ctx ends.
func (s *Store) PruneLoop(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		pods, tasks, err := s.Prune(ctx, time.Now().Add(-Retention))
		if err != nil && ctx.Err() == nil {
			s.log.Error("prune the dispatch record", "error", err)
		}
		if pods+tasks > 0 {
			s.log.Info("dispatch record pruned", "pods", pods, "tasks", tasks)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Acquire takes the leadership as a new term lasting ttl, when it is free,
// expired, or held under this replica's name (a replica that came back after
// it died), and records where the replica is reached, by listener; ok is
// false when another replica holds it. The store writes under that term from
// then on.
func (s *Store) Acquire(ctx context.Context, ttl time.Duration, addresses map[string]string) (term int64, ok bool, err error) {
	if addresses == nil {
		addresses = map[string]string{}
	}
	err = s.pool.QueryRow(ctx, `
UPDATE leader SET holder = $1, generation = generation + 1, expires_at = now() + make_interval(secs => $2), addresses = $3
WHERE name = 'manager' AND (expires_at <= now() OR holder = $1)
RETURNING generation`, s.replica, ttl.Seconds(), addresses).Scan(&term)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("acquire the leadership: %w", err)
	}
	s.term.Store(term)
	return term, true, nil
}

// Leader is the replica that leads now, by name, and where it is reached,
// by listener, as it recorded when it acquired the leadership; an empty name
// when no leadership is live, or when this replica holds it.
func (s *Store) Leader(ctx context.Context) (name string, addresses map[string]string, err error) {
	err = s.pool.QueryRow(ctx, `
SELECT holder, addresses FROM leader WHERE name = 'manager' AND expires_at > now() AND holder <> $1`,
		s.replica).Scan(&name, &addresses)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read the leadership: %w", err)
	}
	return name, addresses, nil
}

// Renew extends the leadership the store holds to ttl from now; false when
// it holds none, or another replica took it over.
func (s *Store) Renew(ctx context.Context, ttl time.Duration) (bool, error) {
	term := s.term.Load()
	if term == 0 {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `UPDATE leader SET expires_at = now() + make_interval(secs => $3) WHERE `+fence,
		s.replica, term, ttl.Seconds())
	if err != nil {
		return false, fmt.Errorf("renew the leadership: %w", err)
	}
	if tag.RowsAffected() == 0 {
		s.term.CompareAndSwap(term, 0)
		return false, nil
	}
	return true, nil
}

// Release gives the leadership up, so another replica may take it at once.
// The store writes nothing from then on.
func (s *Store) Release(ctx context.Context) error {
	term := s.term.Swap(0)
	if term == 0 {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `UPDATE leader SET expires_at = '-infinity' WHERE `+fence, s.replica, term); err != nil {
		return fmt.Errorf("release the leadership: %w", err)
	}
	return nil
}

// tz is a time kept in a nullable timestamptz column: a zero time is NULL,
// and a time read back is in UTC.
type tz struct{ t *time.Time }

func (z tz) TimestamptzValue() (pgtype.Timestamptz, error) {
	return pgtype.Timestamptz{Time: *z.t, Valid: !z.t.IsZero()}, nil
}

func (z tz) ScanTimestamptz(v pgtype.Timestamptz) error {
	*z.t = time.Time{}
	if v.Valid {
		*z.t = v.Time.UTC()
	}
	return nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("the payload key is %d bytes, not 32", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealPayload is the payload column of a task row: its payload encrypted,
// bound to its ID, while it is placed or handed; NULL once it runs, or when
// it has none.
func sealPayload(aead cipher.AEAD, t core.TaskRow) []byte {
	if len(t.Payload) == 0 || (t.State != core.TaskPlaced && t.State != core.TaskHanded) {
		return nil
	}
	// A fresh random nonce for every seal, stored in front of the ciphertext
	// (the layout cipher.NewGCMWithRandomNonce uses, so earlier rows open).
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(t.Payload)+aead.Overhead())
	_, _ = rand.Read(nonce) // crypto/rand.Read never fails
	return aead.Seal(nonce, nonce, t.Payload, []byte(t.ID))
}

// openPayload decrypts the payload column of the task with the given ID.
func openPayload(aead cipher.AEAD, id string, sealed []byte) (json.RawMessage, error) {
	if sealed == nil {
		return nil, nil
	}
	n := aead.NonceSize()
	if len(sealed) < n {
		return nil, fmt.Errorf("the payload of task %s does not decrypt: %d bytes, shorter than its nonce", id, len(sealed))
	}
	payload, err := aead.Open(nil, sealed[:n], sealed[n:], []byte(id))
	if err != nil {
		return nil, fmt.Errorf("the payload of task %s does not decrypt: %w", id, err)
	}
	return payload, nil
}
