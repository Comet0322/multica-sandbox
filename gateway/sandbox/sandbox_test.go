package sandbox_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"sandbox-gateway/policy"
	"sandbox-gateway/sandbox"
)

// fakeResolve answers GET /v1/resolve for the sandboxes it is given, by
// namespace and address.
func fakeResolve(t *testing.T, sandboxes map[[2]string]map[string]any) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/resolve" || r.Header.Get("OPEN-SANDBOX-API-KEY") != "resolver-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		sb, ok := sandboxes[[2]string{r.URL.Query().Get("namespace"), r.URL.Query().Get("ip")}]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(sb)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type tasks map[string]policy.TaskFacts

func (ts tasks) TaskFacts(_ context.Context, ticket string) (policy.TaskFacts, error) {
	return ts[ticket], nil
}

// A token is good only from the sandbox running its task: the manager's
// running sandbox whose metadata names the task.
func TestATokenIsGoodOnlyFromTheSandboxRunningItsTask(t *testing.T) {
	srv := fakeResolve(t, map[[2]string]map[string]any{
		{"sbx-b", "10.0.0.1"}: {"client": "manager", "state": "Running", "metadata": map[string]string{sandbox.TaskKey: "t1"}},
		{"sbx-a", "10.0.0.2"}: {"client": "manager", "state": "Running", "metadata": map[string]string{sandbox.TaskKey: "t2"}},
		{"sbx-a", "10.0.0.3"}: {"client": "oma", "state": "Running", "metadata": map[string]string{sandbox.TaskKey: "t1"}},
	})
	r := &sandbox.Resolver{URL: srv.URL, Key: "resolver-key", Client: "manager", Namespaces: []string{"sbx-a", "sbx-b"}, HTTP: srv.Client()}
	b := sandbox.Bound{Tasks: tasks{"mat_1": {State: policy.TaskLive, TaskID: "t1"}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var got policy.TaskFacts
	h := r.Bind(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var err error
		got, err = b.TaskFacts(req.Context(), "mat_1")
		if err != nil {
			t.Fatal(err)
		}
	}))
	for addr, want := range map[string]policy.TaskState{
		"10.0.0.1:4000": policy.TaskLive,    // its task's sandbox
		"10.0.0.2:4000": policy.TaskUnknown, // another task's sandbox
		"10.0.0.3:4000": policy.TaskUnknown, // a sandbox of another client
		"10.0.0.9:4000": policy.TaskUnknown, // no sandbox
	} {
		req := httptest.NewRequest(http.MethodGet, "/llm/v1/models", nil)
		req.RemoteAddr = addr
		h.ServeHTTP(httptest.NewRecorder(), req)
		if got.State != want {
			t.Errorf("from %s: %v, want %v", addr, got.State, want)
		}
	}
}

// A request the service cannot place is refused: the check fails closed.
func TestAnUnresolvableRequestIsRefused(t *testing.T) {
	r := &sandbox.Resolver{URL: "http://127.0.0.1:1", Key: "resolver-key", Client: "manager", Namespaces: []string{"sbx-a"}, HTTP: http.DefaultClient}
	b := sandbox.Bound{Tasks: tasks{"mat_1": {State: policy.TaskLive, TaskID: "t1"}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var got policy.TaskFacts
	h := r.Bind(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { got, _ = b.TaskFacts(req.Context(), "mat_1") }))
	req := httptest.NewRequest(http.MethodGet, "/llm/v1/models", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got.State != policy.TaskUnknown {
		t.Fatalf("%v, want unknown", got.State)
	}
}
