package git_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"sandbox-gateway/git"
	"sandbox-gateway/policy"
)

type tasks map[string]policy.TaskFacts

func (t tasks) TaskFacts(_ context.Context, ticket string) (policy.TaskFacts, error) {
	return t[ticket], nil
}

// targets is what GitLab tells of a repository, by "<email> <path>"; a
// pair it does not list is a Developer's.
type targets map[string]policy.Target

func (t targets) Target(_ context.Context, email, path string) (policy.Target, error) {
	if tg, ok := t[email+" "+path]; ok {
		return tg, nil
	}
	return policy.Target{User: "ana", UserRule: "public email", Access: policy.Developer}, nil
}

const forgeTicket = "glpat-the-gateways-own"

// forge is a real smart-HTTP git server (git http-backend) holding the bare
// repositories group/app-a and group/app-b, which answers only the
// gateway's token.
type forge struct {
	root string
	url  *url.URL
	mu   sync.Mutex
	seen []string // the passwords it was sent
}

func newForge(t *testing.T) *forge {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git is not installed")
	}
	f := &forge{root: t.TempDir()}
	seed := t.TempDir()
	gitIn(t, seed, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(seed, "README"), []byte("seed\n"), 0o644)
	gitIn(t, seed, "add", "README")
	gitIn(t, seed, "commit", "-qm", "seed")
	for _, repo := range []string{"group/app-a.git", "group/app-b.git"} {
		bare := filepath.Join(f.root, repo)
		gitIn(t, f.root, "clone", "-q", "--bare", seed, bare)
		gitIn(t, bare, "config", "http.receivepack", "true")
		// GitLab takes push options (merge_request.create, ci.skip, …).
		gitIn(t, bare, "config", "receive.advertisePushOptions", "true")
	}
	backend := &cgi.Handler{
		Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Root: "/forge",
		Env:  []string{"GIT_PROJECT_ROOT=" + f.root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, _ := r.BasicAuth()
		f.mu.Lock()
		f.seen = append(f.seen, pass)
		f.mu.Unlock()
		if pass != forgeTicket {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.ContentLength < 0 {
			// Go's CGI host refuses a chunked body; a real forge takes it.
			b, _ := io.ReadAll(r.Body)
			r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url, _ = url.Parse(srv.URL + "/forge")
	return f
}

// ref is the object a ref names in a bare repository, or "".
func (f *forge) ref(t *testing.T, repo, ref string) string {
	out, err := exec.Command("git", "-C", filepath.Join(f.root, repo), "rev-parse", "-q", "--verify", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// gitIn runs git in dir, isolated from the user's configuration.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCmd(dir, "", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// gitCmd is git in dir with MULTICA_TOKEN=token and the credential helper
// the README documents.
func gitCmd(dir, ticket string, args ...string) *exec.Cmd {
	helper := []string{"-c", "credential.helper=", "-c", `credential.helper=!f() { echo username=task; echo "password=$MULTICA_TOKEN"; }; f`}
	cmd := exec.Command("git", append(helper, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=agent", "GIT_AUTHOR_EMAIL=agent@example.com",
		"GIT_COMMITTER_NAME=agent", "GIT_COMMITTER_EMAIL=agent@example.com",
		"MULTICA_TOKEN=" + ticket,
	}
	return cmd
}

type gateway struct {
	url   string
	audit *bytes.Buffer
	mu    *sync.Mutex
}

func newGateway(t *testing.T, f *forge, facts tasks, tg targets) gateway {
	var mu sync.Mutex
	audit := &bytes.Buffer{}
	h := git.New(git.Config{
		Tasks:    facts,
		Targets:  tg,
		Forge:    f.url,
		Ticket:   forgeTicket,
		RepoHost: "gitlab.example",
		Audit:    slog.New(slog.NewJSONHandler(lockedWriter{&mu, audit}, nil)),
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return gateway{srv.URL, audit, &mu}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

func (g gateway) auditLines(t *testing.T) []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(g.audit.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("audit line %q: %v", l, err)
		}
		lines = append(lines, m)
	}
	return lines
}

func TestCloneAndPushThroughTheGateway(t *testing.T) {
	f := newForge(t)
	member := &policy.Member{Email: "ana@example.com"}
	live := policy.TaskFacts{State: policy.TaskLive, TaskID: "t1", IssueID: "i1", ProjectID: "p1",
		Repos: []policy.Repo{policy.RepoOf("gitlab.example", "group/app-a")}, Member: member}
	noProject := policy.TaskFacts{State: policy.TaskLive, TaskID: "t2", IssueID: "i2", Member: member}
	ciConfig := live
	ciConfig.TaskID, ciConfig.Repos = "t3", []policy.Repo{policy.RepoOf("gitlab.example", "group/app-b")}
	reporter := live
	reporter.TaskID, reporter.Member = "t4", &policy.Member{Email: "bo@example.com"}
	stranger := live
	stranger.TaskID, stranger.Member = "t5", &policy.Member{Email: "cy@example.com"}
	gw := newGateway(t, f, tasks{"mat_live": live, "mat_noproject": noProject, "mat_ciconfig": ciConfig, "mat_reporter": reporter, "mat_stranger": stranger},
		targets{
			"ana@example.com group/app-b": {User: "ana", UserRule: "public email", Access: policy.Developer, CIConfig: true},
			"bo@example.com group/app-a":  {User: "bo", UserRule: "public email", Access: policy.Reporter},
			"cy@example.com group/app-a":  {User: "cy", UserRule: "public email"},
		})
	repoA, repoB := gw.url+"/git/group/app-a.git", gw.url+"/git/group/App-B.git"
	work := t.TempDir()
	clone := filepath.Join(work, "a")

	run := func(ticket string, args ...string) (string, bool) {
		out, err := gitCmd(work, ticket, args...).CombinedOutput()
		return string(out), err == nil
	}
	inClone := func(ticket string, args ...string) (string, bool) {
		return run(ticket, append([]string{"-C", clone}, args...)...)
	}
	expect := func(what, out string, ok, wantOK bool, wants ...string) {
		t.Helper()
		if ok != wantOK {
			t.Errorf("%s: succeeded %v, want %v\n%s", what, ok, wantOK, out)
		}
		for _, w := range wants {
			if !strings.Contains(out, w) {
				t.Errorf("%s: output lacks %q\n%s", what, w, out)
			}
		}
	}

	out, ok := run("mat_live", "clone", "-q", repoA, clone)
	expect("clone a repo of the project", out, ok, true)
	if b, err := os.ReadFile(filepath.Join(clone, "README")); err != nil || string(b) != "seed\n" {
		t.Fatalf("the clone holds README %q (%v)", b, err)
	}
	main := f.ref(t, "group/app-a.git", "refs/heads/main")

	os.WriteFile(filepath.Join(clone, "work"), []byte("by the agent\n"), 0o644)
	inClone("", "add", "work")
	inClone("", "commit", "-qm", "work")
	out, ok = inClone("mat_live", "push", "origin", "HEAD:agent/x")
	expect("push agent/x", out, ok, true)
	head, _ := inClone("", "rev-parse", "HEAD")
	if got := f.ref(t, "group/app-a.git", "refs/heads/agent/x"); got != strings.TrimSpace(head) {
		t.Errorf("agent/x on the forge is %q, want %q", got, head)
	}

	// A pack larger than http.postBuffer goes chunked, after a probe.
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<14)
	for i := range big {
		big[i] ^= byte(i * 7)
	}
	os.WriteFile(filepath.Join(clone, "big"), big, 0o644)
	inClone("", "add", "big")
	inClone("", "commit", "-qm", "big")
	out, ok = inClone("mat_live", "-c", "http.postBuffer=1024", "push", "origin", "HEAD:agent/big")
	expect("push a large pack to agent/big", out, ok, true)

	out, ok = inClone("mat_live", "push", "origin", "HEAD:main")
	expect("push to main", out, ok, false, "[remote rejected] HEAD -> main (sandbox gateway: only branches under agent/ may be pushed, not refs/heads/main)")
	out, ok = inClone("mat_live", "push", "origin", "HEAD:agent/y", "HEAD:main")
	expect("push agent/y with main", out, ok, false, "HEAD -> agent/y (sandbox gateway: only branches under agent/")
	out, ok = inClone("mat_live", "push", "origin", "--delete", "agent/x")
	expect("delete agent/x", out, ok, false, "(sandbox gateway: deleting refs/heads/agent/x is refused)")
	inClone("", "tag", "v1")
	out, ok = inClone("mat_live", "push", "origin", "v1")
	expect("push a tag", out, ok, false, "(sandbox gateway: only branches under agent/ may be pushed, not refs/tags/v1)")
	// GitLab would open a merge request into any branch, as the gateway's
	// user, and merge it once its pipeline passes.
	out, ok = inClone("mat_live", "push", "-o", "merge_request.create", "-o", "merge_request.target=main",
		"-o", "merge_request.merge_when_pipeline_succeeds", "origin", "HEAD:agent/o")
	expect("push agent/o with push options", out, ok, false,
		`[remote rejected] HEAD -> agent/o (sandbox gateway: push options (git push -o) are refused: "merge_request.create")`)
	if got := f.ref(t, "group/app-a.git", "refs/heads/main"); got != main {
		t.Errorf("main moved to %s", got)
	}
	for _, ref := range []string{"refs/heads/agent/y", "refs/tags/v1", "refs/heads/agent/o"} {
		if f.ref(t, "group/app-a.git", ref) != "" {
			t.Errorf("%s reached the forge", ref)
		}
	}
	if f.ref(t, "group/app-a.git", "refs/heads/agent/x") == "" {
		t.Error("agent/x was deleted")
	}

	out, ok = run("mat_live", "clone", "-q", repoB, filepath.Join(work, "b"))
	expect("clone a repo outside the project", out, ok, false, "remote: sandbox gateway: gitlab.example/group/app-b is not a repository of the task's project")
	out, ok = run("mat_live", "-C", clone, "push", repoB, "HEAD:agent/x")
	expect("push to a repo outside the project", out, ok, false, "gitlab.example/group/app-b is not a repository of the task's project")
	out, ok = run("mat_noproject", "clone", "-q", repoA, filepath.Join(work, "c"))
	expect("clone from a task whose issue is in no project", out, ok, false, policy.ReasonNoProject)
	out, ok = run("mat_ciconfig", "clone", "-q", gw.url+"/git/group/app-b.git", filepath.Join(work, "ci"))
	expect("clone the CI config project", out, ok, true)
	out, ok = run("mat_ciconfig", "-C", clone, "push", repoB, "HEAD:agent/x")
	expect("push to the CI config project", out, ok, false, "remote: sandbox gateway: gitlab.example/group/app-b holds the projects' CI configuration, which no agent may change")
	out, ok = run("mat_reporter", "clone", "-q", repoA, filepath.Join(work, "r"))
	expect("clone by a Reporter", out, ok, true)
	out, ok = run("mat_reporter", "-C", clone, "push", repoA, "HEAD:agent/r")
	expect("push by a Reporter", out, ok, false, "remote: sandbox gateway: bo@example.com (GitLab user bo) has Reporter access to gitlab.example/group/app-a; a push needs Developer or higher")
	out, ok = run("mat_stranger", "clone", "-q", repoA, filepath.Join(work, "s"))
	expect("clone with no access in GitLab", out, ok, false, "remote: sandbox gateway: cy@example.com (GitLab user cy) has no access to gitlab.example/group/app-a; a read needs Reporter or higher")
	if f.ref(t, "group/app-a.git", "refs/heads/agent/r") != "" {
		t.Error("the Reporter's push reached the forge")
	}
	out, ok = run("mat_unknown", "clone", "-q", repoA, filepath.Join(work, "d"))
	expect("clone with an unknown token", out, ok, false, "Authentication failed")
	out, ok = run("", "clone", "-q", repoA, filepath.Join(work, "e"))
	expect("clone with no token", out, ok, false)

	f.mu.Lock()
	for _, pass := range f.seen {
		if pass != forgeTicket {
			t.Errorf("the forge was sent %q", pass)
		}
	}
	f.mu.Unlock()

	lines := gw.auditLines(t)
	var pushes []string
	for _, l := range lines {
		if l["task"] == "t1" && l["op"] == "git-receive-pack" {
			pushes = append(pushes, strings.TrimSpace(strings.Join([]string{toString(l["refs"]), toString(l["status"]), toString(l["reason"])}, " ")))
		}
	}
	want := []string{
		"[refs/heads/agent/x] 200",
		"200", // the probe before the large push: no refs
		"[refs/heads/agent/big] 200",
		"[refs/heads/main] 200 only branches under agent/ may be pushed, not refs/heads/main",
	}
	for i, w := range want {
		if i >= len(pushes) || pushes[i] != w {
			t.Errorf("audit of the pushes = %q, want it to start %q", pushes, want)
			break
		}
	}
	if strings.Contains(gw.audit.String(), "mat_live") || strings.Contains(gw.audit.String(), forgeTicket) {
		t.Error("the audit carries a token")
	}
}

func toString(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		s := make([]string, len(v))
		for i, x := range v {
			s[i] = toString(x)
		}
		return "[" + strings.Join(s, " ") + "]"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func TestBadCalls(t *testing.T) {
	f := newForge(t)
	live := policy.TaskFacts{State: policy.TaskLive, TaskID: "t1", IssueID: "i1", ProjectID: "p1",
		Repos: []policy.Repo{policy.RepoOf("gitlab.example", "group/app-a")}, Member: &policy.Member{Email: "ana@example.com"}}
	gw := newGateway(t, f, tasks{"mat_live": live}, targets{})
	const zero, one = "0000000000000000000000000000000000000000", "1111111111111111111111111111111111111111"
	pkt := func(s string) string { return hex4(len(s)+4) + s }
	for name, tc := range map[string]struct {
		method, path, body string
		header             map[string]string
		status             int
		reason             string
	}{
		"dumb HTTP":               {"GET", "/git/group/app-a.git/info/refs", "", nil, 404, "not a smart-HTTP call"},
		"an object path":          {"GET", "/git/group/app-a.git/objects/info/packs", "", nil, 404, "not a smart-HTTP call"},
		"a dot segment":           {"GET", "/git/group/../app-a.git/info/refs?service=git-upload-pack", "", nil, 404, ""},
		"no group":                {"GET", "/git/app-a.git/info/refs?service=git-upload-pack", "", nil, 404, "not a smart-HTTP call"},
		"GET of receive-pack":     {"GET", "/git/group/app-a.git/git-receive-pack", "", nil, 404, "not a smart-HTTP call"},
		"a truncated command":     {"POST", "/git/group/app-a.git/git-receive-pack", pkt(zero + " " + one), nil, 400, "a malformed command"},
		"a short pkt-line":        {"POST", "/git/group/app-a.git/git-receive-pack", "00", nil, 400, "a pkt-line length"},
		"a bad pkt-line length":   {"POST", "/git/group/app-a.git/git-receive-pack", "zzzz", nil, 400, "a pkt-line length"},
		"no flush":                {"POST", "/git/group/app-a.git/git-receive-pack", pkt(zero + " " + one + " refs/heads/agent/x\x00report-status"), nil, 400, "a pkt-line length"},
		"a signed push":           {"POST", "/git/group/app-a.git/git-receive-pack", pkt("push-cert\x00report-status") + "0000", nil, 400, "signed pushes are not supported"},
		"a compressed push":       {"POST", "/git/group/app-a.git/git-receive-pack", "", map[string]string{"Content-Encoding": "gzip"}, 400, "content encoding"},
		"no report-status asked":  {"POST", "/git/group/app-a.git/git-receive-pack", pkt(zero+" "+one+" refs/heads/main\x00ofs-delta") + "0000", nil, 403, "only branches under agent/"},
		"a ref outside refs/":     {"POST", "/git/group/app-a.git/git-receive-pack", pkt(zero+" "+one+" HEAD\x00report-status") + "0000", nil, 400, "a malformed command"},
		"an upper-case object id": {"POST", "/git/group/app-a.git/git-receive-pack", pkt(zero+" "+strings.ToUpper("abcdef0123456789abcdef0123456789abcdef01")+" refs/heads/agent/x") + "0000", nil, 400, "a malformed command"},
	} {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, gw.url+tc.path, strings.NewReader(tc.body))
			req.SetBasicAuth("task", "mat_live")
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status || !strings.Contains(string(b), tc.reason) {
				t.Errorf("%s %s = %d %q, want %d with %q", tc.method, tc.path, resp.StatusCode, b, tc.status, tc.reason)
			}
		})
	}
}

func hex4(n int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[n>>12&15], digits[n>>8&15], digits[n>>4&15], digits[n&15]})
}
