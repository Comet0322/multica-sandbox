package sandbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-manager/internal/sandbox/sandboxtest"
)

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
	r, err := NewRemote(RemoteConfig{URL: url, ServiceTicket: sandboxtest.Key, Runtime: "multica", TicketKey: []byte("0123456789abcdef0123"),
		WarmPods: 1, MaxPods: 3, StartTimeout: time.Minute, Notify: notify})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRemoteLifecycle(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r := newRemote(t, f.URL, lost)
	ctx := context.Background()
	r.tick(ctx)
	if _, err := r.Create(ctx); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a pod whose daemon has not called was handed out: %v", err)
	}
	// The daemon calls with the token the create's env carried.
	var id, ticket, slots string
	for _, sb := range f.Sandboxes() {
		id, ticket, slots = sb.ID, sb.Env[PodTicketEnv], sb.Env[MaxTasksEnv]
	}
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
	r2 := newRemote(t, f.URL, lost)
	if err := r2.Adopt(ctx, []Held{{ID: got}}); err != nil {
		t.Fatal(err)
	}
	if again, ok := r2.Authenticate(ticket); !ok || again != got {
		t.Fatal("the adopted pod does not take its token")
	}
	// The sandbox disappears: the held pod is lost.
	f.End(id, "EXPIRED")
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
	f := sandboxtest.New(t)
	r := newRemote(t, f.URL, nil)
	ctx := context.Background()
	r.tick(ctx)
	for _, sb := range f.Sandboxes() {
		r.Authenticate(sb.Env[PodTicketEnv])
	}
	f.FailListings(true)
	r.tick(ctx)
	if p := r.Inventory().Problem; p == "" {
		t.Fatal("no problem shown while the listing fails")
	}
	f.FailListings(false)
	r.tick(ctx)
	if p := r.Inventory().Problem; p != "" {
		t.Fatalf("problem %q once the listing works again, want none", p)
	}
}

func TestRemoteDelete(t *testing.T) {
	f := sandboxtest.New(t)
	r := newRemote(t, f.URL, nil)
	ctx := context.Background()
	r.tick(ctx)
	var ticket string
	for _, sb := range f.Sandboxes() {
		ticket = sb.Env[PodTicketEnv]
	}
	id, _ := r.Authenticate(ticket)
	if _, err := r.Create(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, id, AuditLabel{Reason: "task ended"}); err != nil {
		t.Fatal(err)
	}
	if f.Has(string(id)) {
		t.Fatalf("sandbox %s not deleted: %v", id, f.Calls())
	}
	if _, ok := r.Authenticate(ticket); ok {
		t.Fatal("a deleted pod's token still authenticates")
	}
}
