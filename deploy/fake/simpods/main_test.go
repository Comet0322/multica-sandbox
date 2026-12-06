package main

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeManager answers the daemon protocol for one workspace and hands out
// the tasks queued in it, recording the reports.
type fakeManager struct {
	mu      sync.Mutex
	queue   []string
	reports []string
	busy    int // the first busy start reports answer 503, as during a failover
}

func (m *fakeManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "unknown pod", http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch p := r.URL.Path; {
	case p == "/api/daemon/workspaces":
		writeJSON(w, 200, []map[string]string{{"id": "ws1", "name": "one"}})
	case p == "/api/daemon/register":
		writeJSON(w, 200, map[string]any{"runtimes": []map[string]string{{"id": "rt1"}}})
	case p == "/api/daemon/ws":
		http.NotFound(w, r)
	case p == "/api/daemon/tasks/claim":
		tasks := []any{}
		if len(m.queue) > 0 {
			tasks = append(tasks, map[string]any{"id": m.queue[0], "runtime_id": "rt1", "workspace_id": "ws1",
				"agent": map[string]any{"custom_env": map[string]string{"SIMPODS_DURATION": "fixed:0.05"}}})
			m.queue = m.queue[1:]
		}
		writeJSON(w, 200, map[string]any{"tasks": tasks})
	case strings.HasPrefix(p, "/api/daemon/tasks/"):
		parts := strings.Split(p, "/")
		action := parts[len(parts)-1]
		if action == "start" && m.busy > 0 {
			m.busy--
			http.Error(w, "no leader", http.StatusServiceUnavailable)
			return
		}
		m.reports = append(m.reports, parts[len(parts)-2]+" "+action)
		writeJSON(w, 200, map[string]string{"status": "ok"})
	default:
		http.NotFound(w, r)
	}
}

func TestSimulatedPodRunsEachTaskOnceThroughABusyManager(t *testing.T) {
	m := &fakeManager{queue: []string{"t1", "t2"}, busy: 1}
	mgr := httptest.NewServer(m)
	defer mgr.Close()
	var events bytes.Buffer
	var evMu sync.Mutex
	s := newService(config{Key: "k", Manager: mgr.URL, Start: 10 * time.Millisecond, Poll: 20 * time.Millisecond,
		Events: lockedWriter{&evMu, &events}})
	api := httptest.NewServer(s)
	defer api.Close()

	body := `{"env":{"SANDBOX_POD_TOKEN":"tok"},"metadata":{"sandbox-manager/instance":"x","sandbox-manager/nonce":"n"}}`
	for range 2 { // the same Idempotency-Key twice makes one sandbox
		req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/sandboxes", strings.NewReader(body))
		req.Header.Set("OPEN-SANDBOX-API-KEY", "k")
		req.Header.Set("Idempotency-Key", "n")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("create: %v %v", err, resp)
		}
		resp.Body.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		m.mu.Lock()
		n := len(m.reports)
		m.mu.Unlock()
		if n == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reports %v, want each task started and completed", m.reports)
		}
		time.Sleep(10 * time.Millisecond)
	}
	want := "t1 start,t1 complete,t2 start,t2 complete"
	if got := strings.Join(m.reports, ","); got != want {
		t.Errorf("reports %s, want %s", got, want)
	}

	req, _ := http.NewRequest(http.MethodGet, api.URL+"/v1/sandboxes?metadata=sandbox-manager%252Finstance%3Dx", nil)
	req.Header.Set("OPEN-SANDBOX-API-KEY", "k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []sandbox `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) != 1 || list.Items[0].Status.State != "Running" {
		t.Fatalf("listing %+v, want one running sandbox", list.Items)
	}
	req, _ = http.NewRequest(http.MethodDelete, api.URL+"/v1/sandboxes/"+list.Items[0].ID, nil)
	req.Header.Set("OPEN-SANDBOX-API-KEY", "k")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %v %v", err, resp)
	}
	if st := s.stats(); st.Created != 1 || st.Deleted != 1 || st.MaxLive != 1 || st.Live != 0 {
		t.Errorf("stats %+v", st)
	}
	evMu.Lock()
	starts := strings.Count(events.String(), `"ev":"start"`)
	evMu.Unlock()
	if starts != 2 {
		t.Errorf("%d start events, want 2:\n%s", starts, events.String())
	}
}

func TestRefusesAnotherClientKey(t *testing.T) {
	api := httptest.NewServer(newService(config{Key: "k", Events: &bytes.Buffer{}}))
	defer api.Close()
	resp, err := http.Get(api.URL + "/v1/sandboxes")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", resp.StatusCode)
	}
}

func TestDrawDuration(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var below int
	for range 4000 {
		d, err := drawDuration("lognormal:60:150", rng)
		if err != nil {
			t.Fatal(err)
		}
		if d < 150*time.Second {
			below++
		}
	}
	if below < 3700 || below > 3900 { // 95% of 4000 is 3800
		t.Errorf("%d of 4000 draws under the p95, want about 3800", below)
	}
	if d, _ := drawDuration("fixed:12", rng); d != 12*time.Second {
		t.Errorf("fixed: %v", d)
	}
	for _, bad := range []string{"uniform:9:3", "lognormal:0:5", "nope:1", "fixed:x"} {
		if _, err := drawDuration(bad, rng); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
