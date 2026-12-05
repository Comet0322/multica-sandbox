package multica_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"reflect"
	"strings"
	"testing"

	"sandbox-gateway/internal/pgtest"
	"sandbox-gateway/multica"
	"sandbox-gateway/policy"
)

// The columns of Multica v0.11's tables that the gateway reads.
const standIn = `
CREATE TABLE "user" (id uuid PRIMARY KEY, email text NOT NULL);
CREATE TABLE issue (id uuid PRIMARY KEY, project_id uuid);
CREATE TABLE agent_task_queue (id uuid PRIMARY KEY, status text NOT NULL, issue_id uuid, originator_user_id uuid);
CREATE TABLE task_token (token_hash text NOT NULL UNIQUE, task_id uuid NOT NULL, workspace_id uuid NOT NULL, expires_at timestamptz NOT NULL);
INSERT INTO "user" VALUES ('00000000-0000-0000-0000-0000000000a1', 'ana@example.com');
INSERT INTO issue VALUES ('00000000-0000-0000-0000-0000000000b1', '00000000-0000-0000-0000-0000000000c1'),
                         ('00000000-0000-0000-0000-0000000000b2', NULL);
`

const (
	ws      = "00000000-0000-0000-0000-0000000000f1"
	ana     = "00000000-0000-0000-0000-0000000000a1"
	issue   = "00000000-0000-0000-0000-0000000000b1"
	project = "00000000-0000-0000-0000-0000000000c1"
	noProj  = "00000000-0000-0000-0000-0000000000b2"
	gone    = "00000000-0000-0000-0000-0000000000a9"
)

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func TestTaskFacts(t *testing.T) {
	url, conn := pgtest.Schema(t)
	if _, err := conn.Exec(t.Context(), standIn); err != nil {
		t.Fatal(err)
	}
	type task struct {
		id, status, issue, originator string
		expiresIn                     string
	}
	add := func(token string, tk task) {
		t.Helper()
		_, err := conn.Exec(t.Context(), `INSERT INTO agent_task_queue VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid)`,
			tk.id, tk.status, tk.issue, tk.originator)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(t.Context(), `INSERT INTO task_token VALUES ($1, $2, $3, now() + $4::interval)`,
			hash(token), tk.id, ws, tk.expiresIn)
		if err != nil {
			t.Fatal(err)
		}
	}
	member := &policy.Member{Email: "ana@example.com"}
	cases := map[string]struct {
		token string
		task  *task
		want  policy.TaskFacts
	}{
		"not a task token":              {token: "sk-ant-123", want: policy.TaskFacts{}},
		"a token Multica does not hold": {token: "mat_00", want: policy.TaskFacts{}},
		"running task on an issue in a project": {
			token: "mat_01", task: &task{"00000000-0000-0000-0000-000000000001", "running", issue, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000001", WorkspaceID: ws, IssueID: issue, ProjectID: project, Member: member},
		},
		"dispatched chat task, no issue": {
			token: "mat_02", task: &task{"00000000-0000-0000-0000-000000000002", "dispatched", "", ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000002", WorkspaceID: ws, Member: member},
		},
		"issue without a project": {
			token: "mat_03", task: &task{"00000000-0000-0000-0000-000000000003", "running", noProj, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000003", WorkspaceID: ws, IssueID: noProj, Member: member},
		},
		"completed task whose token was not revoked": {
			token: "mat_04", task: &task{"00000000-0000-0000-0000-000000000004", "completed", issue, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskEnded, TaskID: "00000000-0000-0000-0000-000000000004", WorkspaceID: ws, IssueID: issue, ProjectID: project, Member: member},
		},
		"running task, token expired": {
			token: "mat_05", task: &task{"00000000-0000-0000-0000-000000000005", "running", issue, ana, "-1 second"},
			want: policy.TaskFacts{State: policy.TaskEnded, TaskID: "00000000-0000-0000-0000-000000000005", WorkspaceID: ws, IssueID: issue, ProjectID: project, Member: member},
		},
		"no originator": {
			token: "mat_06", task: &task{"00000000-0000-0000-0000-000000000006", "running", "", "", "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000006", WorkspaceID: ws},
		},
		"originator no longer a user": {
			token: "mat_07", task: &task{"00000000-0000-0000-0000-000000000007", "running", "", gone, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000007", WorkspaceID: ws},
		},
	}
	for _, tc := range cases {
		if tc.task != nil {
			add(tc.token, *tc.task)
		}
	}
	db, err := multica.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := db.TaskFacts(t.Context(), tc.token)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("TaskFacts = %+v %+v, want %+v %+v", got, got.Member, tc.want, tc.want.Member)
			}
		})
	}
}

// The connection is read-only even when its role may write.
func TestTheConnectionIsReadOnly(t *testing.T) {
	url, _ := pgtest.Schema(t)
	db, err := multica.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = multica.ExecForTest(t.Context(), db, "CREATE TABLE x (id int)")
	if err == nil || !strings.Contains(err.Error(), "read-only transaction") {
		t.Fatalf("CREATE TABLE = %v, want a read-only transaction error", err)
	}
}

// The query runs against a real Multica v0.11 database, when the test is
// given one (read-only use).
func TestTheQueryFitsMulticasSchema(t *testing.T) {
	url := os.Getenv("GATEWAY_TEST_MULTICA_DATABASE_URL")
	if url == "" {
		t.Skip("GATEWAY_TEST_MULTICA_DATABASE_URL is not set")
	}
	db, err := multica.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.TaskFacts(t.Context(), "mat_"+hash("no such token")[:40])
	if err != nil {
		t.Fatal(err)
	}
	if got.State != policy.TaskUnknown {
		t.Errorf("a random token gave %+v", got)
	}
}
