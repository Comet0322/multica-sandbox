// Package multica reads, read-only, what Multica's database says about the
// task behind an agent's task token (mat_), and parses it into
// policy.TaskFacts. The queries and why they are right are in
// .scratch/full-path-and-gateway/identity.md.
package multica

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"sandbox-gateway/policy"
)

// DB is a read-only connection to Multica's database.
type DB struct {
	pool *pgxpool.Pool
}

// Open connects to Multica's database. Every transaction is read-only,
// whatever the role the URL names may do. Its errors never carry the URL's
// password.
func Open(ctx context.Context, url string) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("the Multica database URL does not parse")
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the Multica database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to the Multica database: %w", err)
	}
	return &DB{pool: pool}, nil
}

// Close closes the connections.
func (d *DB) Close() { d.pool.Close() }

// Multica keeps only the SHA-256 of a task token (task_token.token_hash).
// The member behind the task is agent_task_queue.originator_user_id, the
// human Multica authorizes the run as, stamped at enqueue for every kind of
// task. task_token.user_id is the runtime's owner, not that member.
const factsQuery = `
SELECT q.id, tt.workspace_id, q.status, tt.expires_at > now(),
       q.issue_id, i.project_id, u.email
FROM task_token tt
JOIN agent_task_queue q ON q.id = tt.task_id
LEFT JOIN issue i ON i.id = q.issue_id
LEFT JOIN "user" u ON u.id = q.originator_user_id
WHERE tt.token_hash = $1`

// liveStatus lists the task statuses that hold a running agent. A token is
// minted when the task is claimed (dispatched); every other status is
// before a claim or after the end.
var liveStatus = map[string]bool{"dispatched": true, "running": true}

// TaskFacts returns what Multica says of the task token names. A token that
// names no task gives facts with State policy.TaskUnknown and no error.
func (d *DB) TaskFacts(ctx context.Context, token string) (policy.TaskFacts, error) {
	if !strings.HasPrefix(token, "mat_") {
		return policy.TaskFacts{}, nil
	}
	sum := sha256.Sum256([]byte(token))
	var (
		taskID, workspaceID, issueID, projectID pgtype.UUID
		status                                  string
		unexpired                               bool
		email                                   pgtype.Text
	)
	err := d.pool.QueryRow(ctx, factsQuery, hex.EncodeToString(sum[:])).
		Scan(&taskID, &workspaceID, &status, &unexpired, &issueID, &projectID, &email)
	if errors.Is(err, pgx.ErrNoRows) {
		return policy.TaskFacts{}, nil
	}
	if err != nil {
		return policy.TaskFacts{}, fmt.Errorf("read the task of a token: %w", err)
	}
	f := policy.TaskFacts{
		State:       policy.TaskEnded,
		TaskID:      uuid(taskID),
		WorkspaceID: uuid(workspaceID),
		IssueID:     uuid(issueID),
		ProjectID:   uuid(projectID),
	}
	if unexpired && liveStatus[status] {
		f.State = policy.TaskLive
	}
	if email.Valid && email.String != "" {
		f.Member = &policy.Member{Email: email.String}
	}
	return f, nil
}

// uuid formats a UUID, or gives "" for NULL.
func uuid(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	return u.String()
}
