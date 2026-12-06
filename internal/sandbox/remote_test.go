package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeService is a stand-in for the sandbox service's lifecycle API.
type fakeService struct {
	mu      sync.Mutex
	boxes   map[string]map[string]any
	env     map[string]map[string]string
	deleted []string
	n       int
	// listFails makes the listing answer 503.
	listFails bool
}

func newFakeService(t *testing.T) (*fakeService, *httptest.Server) {
	f := &fakeService{boxes: map[string]map[string]any{}, env: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("OPEN-SANDBOX-API-KEY") != "key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			var req struct {
				Env      map[string]string `json:"env"`
				Metadata map[string]string `json:"metadata"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.n++
			id := "sbx" + strings.Repeat("0", 3) + string(rune('a'+f.n))
			f.boxes[id] = map[string]any{"id": id, "status": map[string]string{"state": "Running"}, "metadata": req.Metadata,
				"createdAt": time.Now().UTC().Format(time.RFC3339)}
			f.env[id] = req.Env
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(f.boxes[id])
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes" && f.listFails:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes":
			items := []any{}
			for _, b := range f.boxes {
				items = append(items, b)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "pagination": map[string]any{"hasNextPage": false}})
		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/v1/sandboxes/")
			delete(f.boxes, id)
			f.deleted = append(f.deleted, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

type lostRecorder struct {
	mu  sync.Mutex
	ids []PodID
}

func (l *lostRecorder) Lost(id PodID, _ string) {
	l.mu.Lock()
	l.ids = append(l.ids, id)
	l.mu.Unlock()
}

func newRemote(t *testing.T, url string, notify Notifier) *RemoteService {
	r, err := NewRemote(RemoteConfig{URL: url, ServiceTicket: "key", Runtime: "multica", TicketKey: []byte("0123456789abcdef0123"),
		WarmPods: 1, MaxPods: 3, StartTimeout: time.Minute, Notify: notify})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRemoteLifecycle(t *testing.T) {
	f, srv := newFakeService(t)
	lost := &lostRecorder{}
	r := newRemote(t, srv.URL, lost)
	ctx := context.Background()
	r.tick(ctx)
	if _, err := r.Create(ctx); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a pod whose daemon has not called was handed out: %v", err)
	}
	// The daemon calls with the token the create's env carried.
	f.mu.Lock()
	var id string
	var ticket string
	var slots string
	for k, e := range f.env {
		id, ticket, slots = k, e[PodTicketEnv], e[MaxTasksEnv]
	}
	f.mu.Unlock()
	if slots != "1" {
		t.Fatalf("the daemon's task slots = %q, want 1 (a daemon with a free slot runs a task handed again twice)", slots)
	}
	if !strings.HasPrefix(ticket, podTicketPrefix) {
		t.Fatalf("pod token %q", ticket)
	}
	if got, ok := r.Authenticate(ticket); !ok || string(got) != id {
		t.Fatalf("authenticate: %v %v", got, ok)
	}
	if _, ok := r.Authenticate("mpt_wrong"); ok {
		t.Fatal("a wrong token authenticated")
	}
	got, err := r.Create(ctx)
	if err != nil || string(got) != id {
		t.Fatalf("create: %v %v", got, err)
	}
	// A restarted manager derives the same token from the sandbox's nonce.
	r2 := newRemote(t, srv.URL, lost)
	if err := r2.Adopt(ctx, []PodID{got}); err != nil {
		t.Fatal(err)
	}
	if again, ok := r2.Authenticate(ticket); !ok || again != got {
		t.Fatal("the adopted pod does not take its token")
	}
	// The sandbox disappears: the held pod is lost.
	f.mu.Lock()
	delete(f.boxes, id)
	f.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	r.pods[got].createdAt = time.Now().Add(-time.Minute)
	r.tick(ctx)
	if len(lost.ids) != 1 || lost.ids[0] != got {
		t.Fatalf("lost %v", lost.ids)
	}
	if err := r.Delete(ctx, got, AuditLabel{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
}

// A listing that failed is the service's problem only until one succeeds.
func TestRemoteForgetsAListingThatFailed(t *testing.T) {
	f, srv := newFakeService(t)
	r := newRemote(t, srv.URL, nil)
	ctx := context.Background()
	r.tick(ctx)
	for _, e := range f.env {
		r.Authenticate(e[PodTicketEnv])
	}
	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	r.tick(ctx)
	if p := r.Inventory().Problem; p == "" {
		t.Fatal("no problem shown while the listing fails")
	}
	f.mu.Lock()
	f.listFails = false
	f.mu.Unlock()
	r.tick(ctx)
	if p := r.Inventory().Problem; p != "" {
		t.Fatalf("problem %q once the listing works again, want none", p)
	}
}

func TestRemoteDelete(t *testing.T) {
	f, srv := newFakeService(t)
	r := newRemote(t, srv.URL, nil)
	ctx := context.Background()
	r.tick(ctx)
	var ticket string
	for _, e := range f.env {
		ticket = e[PodTicketEnv]
	}
	id, _ := r.Authenticate(ticket)
	if _, err := r.Create(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, id, AuditLabel{Reason: "task ended"}); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != string(id) {
		t.Fatalf("deleted %v", f.deleted)
	}
	if _, ok := r.Authenticate(ticket); ok {
		t.Fatal("a deleted pod's token still authenticates")
	}
}
