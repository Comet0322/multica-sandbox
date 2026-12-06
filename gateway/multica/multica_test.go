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
CREATE TABLE "user" (id uuid PRIMARY KEY, email text NOT NULL, name text NOT NULL);
CREATE TABLE workspace (id uuid PRIMARY KEY, slug text NOT NULL, issue_prefix text NOT NULL);
CREATE TABLE issue (id uuid PRIMARY KEY, project_id uuid, number int NOT NULL);
CREATE TABLE agent_task_queue (id uuid PRIMARY KEY, status text NOT NULL, issue_id uuid, originator_user_id uuid);
CREATE TABLE task_token (token_hash text NOT NULL UNIQUE, task_id uuid NOT NULL, workspace_id uuid NOT NULL, expires_at timestamptz NOT NULL);
INSERT INTO "user" VALUES ('00000000-0000-0000-0000-0000000000a1', 'ana@example.com', 'Ana Lima');
INSERT INTO workspace VALUES ('00000000-0000-0000-0000-0000000000f1', 'acme', 'ENG');
INSERT INTO issue VALUES ('00000000-0000-0000-0000-0000000000b1', '00000000-0000-0000-0000-0000000000c1', 12),
                         ('00000000-0000-0000-0000-0000000000b2', NULL, 13);
CREATE TABLE project_resource (project_id uuid NOT NULL, workspace_id uuid NOT NULL, resource_type text NOT NULL, resource_ref jsonb NOT NULL, position int NOT NULL DEFAULT 0);
INSERT INTO project_resource VALUES
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000f1', 'github_repo', '{"url": "git@gitlab.example:group/app-c.git"}', 2),
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000f1', 'github_repo', '{"url": "http://gitlab.example:8080/Group/App-A.git", "ref": "main"}', 1),
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000f1', 'github_repo', '{"url": "not a url"}', 3),
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000f1', 'local_directory', '{"local_path": "/src/app", "daemon_id": "d1"}', 0),
  ('00000000-0000-0000-0000-0000000000c1', '00000000-0000-0000-0000-0000000000f9', 'github_repo', '{"url": "http://gitlab.example/other/workspace.git"}', 0),
  ('00000000-0000-0000-0000-0000000000c2', '00000000-0000-0000-0000-0000000000f1', 'github_repo', '{"url": "http://gitlab.example/group/app-b.git"}', 0);
`

// repos are what project c1 lists, in its order.
var repos = []policy.Repo{{Host: "gitlab.example", Path: "group/app-a"}, {Host: "gitlab.example", Path: "group/app-c"}}

const (
	ws      = "00000000-0000-0000-0000-0000000000f1"
	ana     = "00000000-0000-0000-0000-0000000000a1"
	issue   = "00000000-0000-0000-0000-0000000000b1"
	project = "00000000-0000-0000-0000-0000000000c1"
	noProj  = "00000000-0000-0000-0000-0000000000b2"
	gone    = "00000000-0000-0000-0000-0000000000a9"
)

func hash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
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
	add := func(ticket string, tk task) {
		t.Helper()
		_, err := conn.Exec(t.Context(), `INSERT INTO agent_task_queue VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid)`,
			tk.id, tk.status, tk.issue, tk.originator)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(t.Context(), `INSERT INTO task_token VALUES ($1, $2, $3, now() + $4::interval)`,
			hash(ticket), tk.id, ws, tk.expiresIn)
		if err != nil {
			t.Fatal(err)
		}
	}
	member := &policy.Member{Email: "ana@example.com", Name: "Ana Lima"}
	cases := map[string]struct {
		ticket string
		task   *task
		want   policy.TaskFacts
	}{
		"not a task token":              {ticket: "sk-ant-123", want: policy.TaskFacts{}},
		"a token Multica does not hold": {ticket: "mat_00", want: policy.TaskFacts{}},
		"running task on an issue in a project": {
			ticket: "mat_01", task: &task{"00000000-0000-0000-0000-000000000001", "running", issue, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000001", WorkspaceID: ws, IssueID: issue, IssueKey: "ENG-12", WorkspaceSlug: "acme", ProjectID: project, Repos: repos, Member: member},
		},
		"dispatched chat task, no issue": {
			ticket: "mat_02", task: &task{"00000000-0000-0000-0000-000000000002", "dispatched", "", ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000002", WorkspaceID: ws, Member: member},
		},
		"issue without a project": {
			ticket: "mat_03", task: &task{"00000000-0000-0000-0000-000000000003", "running", noProj, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000003", WorkspaceID: ws, IssueID: noProj, IssueKey: "ENG-13", WorkspaceSlug: "acme", Member: member},
		},
		"completed task whose token was not revoked": {
			ticket: "mat_04", task: &task{"00000000-0000-0000-0000-000000000004", "completed", issue, ana, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskEnded, TaskID: "00000000-0000-0000-0000-000000000004", WorkspaceID: ws, IssueID: issue, IssueKey: "ENG-12", WorkspaceSlug: "acme", ProjectID: project, Repos: repos, Member: member},
		},
		"running task, token expired": {
			ticket: "mat_05", task: &task{"00000000-0000-0000-0000-000000000005", "running", issue, ana, "-1 second"},
			want: policy.TaskFacts{State: policy.TaskEnded, TaskID: "00000000-0000-0000-0000-000000000005", WorkspaceID: ws, IssueID: issue, IssueKey: "ENG-12", WorkspaceSlug: "acme", ProjectID: project, Repos: repos, Member: member},
		},
		"no originator": {
			ticket: "mat_06", task: &task{"00000000-0000-0000-0000-000000000006", "running", "", "", "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000006", WorkspaceID: ws},
		},
		"originator no longer a user": {
			ticket: "mat_07", task: &task{"00000000-0000-0000-0000-000000000007", "running", "", gone, "1 hour"},
			want: policy.TaskFacts{State: policy.TaskLive, TaskID: "00000000-0000-0000-0000-000000000007", WorkspaceID: ws},
		},
	}
	for _, tc := range cases {
		if tc.task != nil {
			add(tc.ticket, *tc.task)
		}
	}
	db, err := multica.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := db.TaskFacts(t.Context(), tc.ticket)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("TaskFacts = %+v %+v, want %+v %+v", got, got.Member, tc.want, tc.want.Member)
			}
		})
	}
}

// The URL forms Multica's API accepts for a repository.
func TestParseRepoURL(t *testing.T) {
	app := policy.Repo{Host: "gitlab.example", Path: "group/sub/app"}
	for in, want := range map[string]policy.Repo{
		"http://gitlab.example/group/sub/app.git":         app,
		"https://GitLab.example:8443/Group/Sub/App":       app,
		"ssh://git@gitlab.example:2222/group/sub/app.git": app,
		"git://gitlab.example/group/sub/app.git":          app,
		"git@gitlab.example:group/sub/app.git":            app,
		"gitlab.example:group/sub/app":                    app,
		" http://gitlab.example/group/sub/app/ ":          app,
	} {
		if got, ok := multica.ParseRepoURL(in); !ok || got != want {
			t.Errorf("ParseRepoURL(%q) = %+v %v, want %+v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "not a url", "file:///srv/app.git", "http:///app.git", "http://gitlab.example/", "http://gitlab.example/app?x=1", "a/b:c"} {
		if got, ok := multica.ParseRepoURL(in); ok {
			t.Errorf("ParseRepoURL(%q) = %+v, want false", in, got)
		}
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
