package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"sandbox-manager/internal/manager"
	"sandbox-manager/internal/sandbox"
)

const (
	testWorkspaceA = "aaaaaaaa-2222-4333-8444-555555555555"
	testWorkspaceB = "bbbbbbbb-2222-4333-8444-555555555555"
)

// fakeMultica lists the workspaces of the account whose PAT is "mul_pat_pool".
type fakeMultica struct {
	*httptest.Server
	mu  sync.Mutex
	ids []string
}

func newFakeMultica(t *testing.T, ids ...string) *fakeMultica {
	t.Helper()
	f := &fakeMultica{ids: ids}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer mul_pat_pool" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "11111111-2222-4333-8444-000000000001"})
			return
		}
		if r.URL.Path != "/api/daemon/workspaces" {
			http.NotFound(w, r)
			return
		}
		list := []map[string]any{}
		for _, id := range f.ids {
			list = append(list, map[string]any{"id": id})
		}
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMultica) set(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = ids
}

func TestLoadSettingsReadsTheEnvironment(t *testing.T) {
	env := map[string]string{
		"SANDBOX_POOL_TOKEN":              "mul_pat_pool",
		"MULTICA_SERVER_URL":              "http://multica:8080",
		"SANDBOX_POD_TEMPLATE":            testdata("pod.yaml"),
		"KUBECONFIG":                      testdata("kubeconfig"),
		"SANDBOX_PROVIDERS":               "claude, codex",
		"SANDBOX_POOL_ADMIN_LISTEN":       "127.0.0.1:9000",
		"SANDBOX_POOL_QUOTA":              "6",
		"SANDBOX_POOL_SYNC_INTERVAL":      "45s",
		"SANDBOX_POOL_RUNTIME_VISIBILITY": "private",
		"SANDBOX_DATABASE_URL":            "postgres://manager@db/record",
		"SANDBOX_PAYLOAD_KEY_FILE":        testdata("payload-key"),
	}
	s, err := loadSettings(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	c := s.config
	if c.PAT != "mul_pat_pool" || s.podListen != ":8790" || s.adminListen != "127.0.0.1:9000" ||
		len(c.Providers) != 2 ||
		c.Quota != 6 || c.SyncInterval != 45*time.Second || c.RuntimeVisibility != "private" {
		t.Fatalf("unexpected settings: %+v", s)
	}
	env["SANDBOX_POOL_QUOTA"] = "many"
	if _, err := loadSettings(func(k string) string { return env[k] }); err == nil {
		t.Fatal("a bad quota must be refused")
	}
}

// servedBy starts serveManager for a pool synced once, as runManager does, and
// returns the workspaces the admin listener reports.
func servedBy(t *testing.T, up *fakeMultica, syncInterval time.Duration, hup chan os.Signal) func() []string {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, err := manager.New(manager.Config{
		MulticaURL: up.URL, PAT: "mul_pat_pool", SyncInterval: syncInterval, Kube: testKube(), Store: nopStore{},
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	podLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveManager(ctx, log, pool, nopStore{}, podLn, adminLn, "localhost", hup, 0) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	eventually(t, "the replica to lead", func() bool {
		resp, err := http.Get("http://" + podLn.Addr().String() + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return func() []string {
		t.Helper()
		resp, err := http.Get("http://" + adminLn.Addr().String() + "/v1/inventory")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var inv manager.Inventory
		if err := json.NewDecoder(resp.Body).Decode(&inv); err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, w := range inv.Workspaces {
			ids = append(ids, w.WorkspaceID)
		}
		return ids
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSIGHUPSyncsWorkspacesAtOnce(t *testing.T) {
	up := newFakeMultica(t, testWorkspaceA)
	hup := make(chan os.Signal)
	// An hour between syncs: only the signal can make the change appear.
	served := servedBy(t, up, time.Hour, hup)
	if got := served(); !slices.Equal(got, []string{testWorkspaceA}) {
		t.Fatalf("serving %v", got)
	}

	up.set(testWorkspaceA, testWorkspaceB)
	time.Sleep(100 * time.Millisecond)
	if got := served(); len(got) != 1 {
		t.Fatalf("the change appeared without a signal: %v", got)
	}
	hup <- syscall.SIGHUP
	eventually(t, "the signal to add B", func() bool { return len(served()) == 2 })
}

func TestWorkspacesFollowTheSyncInterval(t *testing.T) {
	up := newFakeMultica(t, testWorkspaceA)
	served := servedBy(t, up, 20*time.Millisecond, make(chan os.Signal))
	up.set(testWorkspaceA, testWorkspaceB)
	eventually(t, "the interval to add B", func() bool { return len(served()) == 2 })
}

// testKube is a sandbox service configuration on a fake Kubernetes API.
func testKube() *sandbox.KubeConfig {
	return &sandbox.KubeConfig{
		Client: fake.NewSimpleClientset(), Namespace: "sandbox-test",
		Template: &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "daemon", Image: "pod:1"}}}},
	}
}

// handedOver is a leadership this replica gets at once and another
// replica, reached at next, leads once this one releases it.
type handedOver struct {
	nopStore
	next string
}

func (h handedOver) Leader(context.Context) (string, map[string]string, error) {
	return "replica-b", map[string]string{manager.ListenerPods: h.next, manager.ListenerAdmin: h.next}, nil
}

// Stopped (SIGTERM), the replica hands the leadership over at once and is
// no longer Ready, but keeps its listeners open for the drain, counted from
// the stop: a Service still sends it connections until its endpoints
// update, and a call sent right after the stop is answered, by the next
// leader. Then it closes them and returns.
func TestAStoppedReplicaServesUntilTheDrainEnds(t *testing.T) {
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "the next leader")
	}))
	t.Cleanup(next.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	up := newFakeMultica(t, testWorkspaceA)
	db := handedOver{next: next.Listener.Addr().String()}
	pool, err := manager.New(manager.Config{MulticaURL: up.URL, PAT: "mul_pat_pool", SyncInterval: time.Hour, Kube: testKube(), Store: db}, log)
	if err != nil {
		t.Fatal(err)
	}
	podLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pods := "http://" + podLn.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const drain = time.Second
	done := make(chan error, 1)
	go func() {
		done <- serveManager(ctx, log, pool, db, podLn, adminLn, "localhost", make(chan os.Signal), drain)
	}()
	eventually(t, "the replica to lead", func() bool {
		resp, err := http.Get(pods + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})

	stopped := time.Now()
	cancel()
	get := func(path string) (int, string, error) {
		resp, err := http.Get(pods + path)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), nil
	}
	if s, b, err := get("/api/issues/i1/comments"); err != nil || s != http.StatusOK || b != "the next leader" {
		t.Fatalf("a call right after the stop = %d %q %v, want the next leader's answer", s, b, err)
	}
	eventually(t, "the replica to be unready", func() bool { s, _, err := get("/readyz"); return err == nil && s == http.StatusServiceUnavailable })
	select {
	case err := <-done:
		t.Fatalf("serveManager returned %v %s after the stop, want it to serve for the %s drain", err, time.Since(stopped), drain)
	case <-time.After(drain / 2):
	}
	if s, b, err := get("/api/daemon/heartbeat"); err != nil || s != http.StatusOK || b != "the next leader" {
		t.Fatalf("a call during the drain = %d %q %v, want the next leader's answer", s, b, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveManager did not return after the drain")
	}
	if took := time.Since(stopped); took < drain {
		t.Fatalf("serveManager returned %s after the stop, want after the %s drain", took, drain)
	}
	if _, _, err := get("/healthz"); err == nil {
		t.Fatal("the pod listener still answers after serveManager returned")
	}
}
