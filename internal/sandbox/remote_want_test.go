package sandbox

import (
	"context"
	"testing"
	"time"

	"sandbox-manager/internal/sandbox/sandboxtest"
)

// A burst binds as many sandboxes as the work in sight wants in one
// listing, and the spares it leaves go once free a while, down to the warm
// count.
func TestRemoteBindsWhatIsWantedAndLetsTheSparesGo(t *testing.T) {
	f := sandboxtest.New(t)
	now := time.Now()
	r, err := NewRemote(RemoteConfig{URL: f.URL, ServiceTicket: sandboxtest.Key, Runtime: "multica", TicketKey: []byte("0123456789abcdef0123"),
		WarmPods: 1, MaxPods: 4, StartTimeout: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r.Want(6)
	r.tick(ctx)
	if n := len(f.Sandboxes()); n != 4 {
		t.Fatalf("sandboxes %d, want 4: as many as wanted, within the budget", n)
	}
	for _, sb := range f.Sandboxes() {
		r.Authenticate(sb.Env[PodTicketEnv])
	}
	r.Want(0)
	r.tick(ctx)
	if n := len(f.Sandboxes()); n != 4 {
		t.Fatalf("sandboxes %d, want the spares kept a while", n)
	}
	now = now.Add(2 * time.Minute)
	r.tick(ctx)
	if n := len(f.Sandboxes()); n != 1 {
		t.Fatalf("sandboxes %d, want the warm one left", n)
	}
}

// A spare still in its grace keeps only itself: the older spares past
// theirs go.
func TestRemoteLetsTheOlderSparesGoBesideOneInGrace(t *testing.T) {
	f := sandboxtest.New(t)
	now := time.Now()
	r, err := NewRemote(RemoteConfig{URL: f.URL, ServiceTicket: sandboxtest.Key, Runtime: "multica", TicketKey: []byte("0123456789abcdef0123"),
		WarmPods: 1, MaxPods: 4, StartTimeout: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ready := func() {
		for _, sb := range f.Sandboxes() {
			r.Authenticate(sb.Env[PodTicketEnv])
		}
	}
	r.Want(3)
	r.tick(ctx)
	ready()
	now = now.Add(2 * time.Minute)
	r.Want(4)
	r.tick(ctx)
	ready() // a fourth, ready now
	r.Want(0)
	now = now.Add(time.Second)
	r.tick(ctx)
	if n := len(f.Sandboxes()); n != 1 {
		t.Fatalf("sandboxes %d, want the newest one, in its grace, left", n)
	}
}
