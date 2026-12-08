package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"sandbox-manager/internal/sandbox/sandboxtest"
)

// heldPod starts a remote service on the fake, has its warm sandbox's
// daemon call, and acquires it.
func heldPod(t *testing.T, f *sandboxtest.Service, lost Notifier) (*RemoteService, PodID, string) {
	t.Helper()
	r := newRemote(t, f.URL, lost)
	ctx := context.Background()
	r.tick(ctx)
	sbs := f.Sandboxes()
	if len(sbs) != 1 {
		t.Fatalf("sandboxes %+v, want one warm", sbs)
	}
	ticket := sbs[0].Env[PodTicketEnv]
	r.Authenticate(ticket)
	id, err := r.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r, id, ticket
}

func stateOf(t *testing.T, r *RemoteService, id PodID) PodState {
	t.Helper()
	info, ok := r.Pod(id)
	if !ok {
		t.Fatalf("pod %s unknown", id)
	}
	return info.State
}

// A held sandbox pauses, takes no room while paused, and resumes under the
// same ID and pod token, the next generation, its expiry renewed.
func TestRemotePausesAndResumes(t *testing.T) {
	f := sandboxtest.New(t)
	f.Lifetime = time.Hour
	lost := &lostRecorder{}
	r, id, ticket := heldPod(t, f, lost)
	ctx := context.Background()
	before, _ := f.Get(string(id))

	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodPaused {
		t.Fatalf("after the pause: %s, want paused", got)
	}
	// A paused sandbox runs no pod: the warm one is made again beside it.
	if n := len(f.Sandboxes()); n != 2 {
		t.Fatalf("sandboxes %d, want the paused one and a new warm one", n)
	}

	time.Sleep(2 * time.Millisecond)
	if err := r.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, r, id); got != PodResuming {
		t.Fatalf("after the resume asked: %s, want resuming", got)
	}
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("after the resume: %s, want held", got)
	}
	after, _ := f.Get(string(id))
	if after.Generation != 2 || !after.ExpiresAt.After(before.ExpiresAt) {
		t.Fatalf("generation %d, expiry %s then %s: want generation 2 and the expiry renewed", after.Generation, before.ExpiresAt, after.ExpiresAt)
	}
	if got, ok := r.Authenticate(ticket); !ok || got != id {
		t.Fatal("the resumed pod does not take its pod token")
	}
	if len(lost.ids) != 0 {
		t.Fatalf("lost %v", lost.ids)
	}
}

// A resume the service gives up on, and a pause it gives up on, each lose
// the pod once and delete its sandbox.
func TestRemoteReportsAFailedResumeOrPauseLost(t *testing.T) {
	for name, fail := range map[string]func(t *testing.T, f *sandboxtest.Service, r *RemoteService, id PodID){
		"resume": func(t *testing.T, f *sandboxtest.Service, r *RemoteService, id PodID) {
			ctx := context.Background()
			if err := r.Pause(ctx, id); err != nil {
				t.Fatal(err)
			}
			r.tick(ctx)
			f.FailNextResume(string(id))
			if err := r.Resume(ctx, id); err != nil {
				t.Fatal(err)
			}
		},
		"pause": func(t *testing.T, f *sandboxtest.Service, r *RemoteService, id PodID) {
			f.FailNextPause(string(id))
			if err := r.Pause(context.Background(), id); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := sandboxtest.New(t)
			lost := &lostRecorder{}
			r, id, _ := heldPod(t, f, lost)
			fail(t, f, r, id)
			r.tick(context.Background())
			r.tick(context.Background())
			if len(lost.ids) != 1 || lost.ids[0] != id {
				t.Fatalf("lost %v, want %s once", lost.ids, id)
			}
			if f.Has(string(id)) {
				t.Fatal("the sandbox was kept")
			}
			// A listing taken before the call landed does not call again,
			// so a resume the service gave up on is not retried.
			asked := 0
			for _, c := range f.Calls() {
				if c == "POST /"+name+" "+string(id) {
					asked++
				}
			}
			if asked != 1 {
				t.Fatalf("%s asked %d times: %v", name, asked, f.Calls())
			}
		})
	}
}

// A paused sandbox the service ends (its paused_ttl) is lost, not failed.
func TestRemoteForgetsAPausedSandboxTheServiceEnded(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, _ := heldPod(t, f, lost)
	ctx := context.Background()
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	failures := len(r.Inventory().Failures)
	f.End(string(id), "PAUSED_TTL")
	r.tick(ctx)
	if len(lost.ids) != 1 || lost.ids[0] != id {
		t.Fatalf("lost %v", lost.ids)
	}
	if n := len(r.Inventory().Failures); n != failures {
		t.Fatalf("failures %d, want %d: a hold that ran out is no pod failure", n, failures)
	}
}

// A resume asked while the pause is still under way waits for it, and the
// incarnation being paused is never taken for the resumed one.
func TestRemoteResumeWaitsForThePause(t *testing.T) {
	f := sandboxtest.New(t)
	r, id, _ := heldPod(t, f, &lostRecorder{})
	ctx := context.Background()
	f.Hold(true, false)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodResuming {
		t.Fatalf("while the pause runs: %s, want resuming", got)
	}
	f.Settle()
	r.tick(ctx) // paused: the resume is asked
	r.tick(ctx) // the next generation runs
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("%s, want held", got)
	}
	if sb, _ := f.Get(string(id)); sb.Generation != 2 {
		t.Fatalf("generation %d, want 2", sb.Generation)
	}
}

// A pause the runtime refuses for good (it keeps no snapshot) is returned,
// so the caller deletes the sandbox.
func TestRemotePauseRefusedIsReturned(t *testing.T) {
	f := sandboxtest.New(t)
	r, id, _ := heldPod(t, f, nil)
	f.SetState(string(id), sandboxtest.Failed, "")
	if err := r.Pause(context.Background(), id); err == nil {
		t.Fatal("a refused pause returned no error")
	}
}

// A restarted manager brings each adopted sandbox to the state its record
// wants: one wanted paused is paused, one wanted running is resumed.
func TestRemoteAdoptConvergesToTheWantedState(t *testing.T) {
	f := sandboxtest.New(t)
	r, toPause, _ := heldPod(t, f, nil)
	ctx := context.Background()
	r.tick(ctx)
	var toResume PodID
	for _, sb := range f.Sandboxes() {
		if PodID(sb.ID) != toPause {
			toResume = PodID(sb.ID)
		}
	}
	if toResume == "" {
		t.Fatal("no second sandbox")
	}
	f.SetState(string(toResume), sandboxtest.Paused, "")

	r2 := newRemote(t, f.URL, nil)
	if err := r2.Adopt(ctx, []Held{{ID: toPause, Paused: true}, {ID: toResume}}); err != nil {
		t.Fatal(err)
	}
	r2.tick(ctx)
	r2.tick(ctx)
	if sb, _ := f.Get(string(toPause)); sb.State != sandboxtest.Paused {
		t.Fatalf("%s is %s, want paused", toPause, sb.State)
	}
	if got := stateOf(t, r2, toPause); got != PodPaused {
		t.Fatalf("%s: %s, want paused", toPause, got)
	}
	if sb, _ := f.Get(string(toResume)); sb.State != sandboxtest.Running {
		t.Fatalf("%s is %s, want running", toResume, sb.State)
	}
	if got := stateOf(t, r2, toResume); got != PodHeld {
		t.Fatalf("%s: %s, want held", toResume, got)
	}
}

// runningSandboxes counts the fake's sandboxes that run a pod.
func runningSandboxes(f *sandboxtest.Service) int {
	n := 0
	for _, sb := range f.Sandboxes() {
		if sb.State != "Paused" {
			n++
		}
	}
	return n
}

// livePods counts the pods the inventory says run: neither lost nor paused.
func livePods(r *RemoteService) int {
	n := 0
	for _, pd := range r.Inventory().Pods {
		if pd.State != PodLost && pd.State != PodPaused {
			n++
		}
	}
	return n
}

// Every pod start keeps to the budget, counted under one lock. A resume
// asked after a listing's top-up took the room a pause left (the two decide
// apart) is refused, the pod left paused, and goes once a pod went.
func TestRemoteRefusesAResumeWithNoRoomInTheBudget(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, _ := heldPod(t, f, lost) // budget 3
	ctx := context.Background()
	r.Want(2)
	r.tick(ctx) // the held pod and two warm ones: the budget is full
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.Want(3)
	r.tick(ctx) // paused: the top-up binds a third warm pod in its room
	if n := livePods(r); n != 3 {
		t.Fatalf("live pods %d, want the budget of 3 filled again", n)
	}
	if err := r.Resume(ctx, id); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("resume with the budget full: %v, want ErrNoRoom", err)
	}
	r.tick(ctx)
	if n, m := livePods(r), runningSandboxes(f); n > 3 || m > 3 {
		t.Fatalf("live pods %d, running sandboxes %d: over the budget of 3", n, m)
	}
	if got := stateOf(t, r, id); got != PodPaused {
		t.Fatalf("after the refusal: %s, want paused", got)
	}
	var spare PodID
	for _, pd := range r.Inventory().Pods {
		if pd.ID != id {
			spare = pd.ID
		}
	}
	if err := r.Delete(ctx, spare, AuditLabel{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, id); err != nil {
		t.Fatalf("resume with room: %v", err)
	}
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("after the resume: %s, want held", got)
	}
	if n, m := livePods(r), runningSandboxes(f); n > 3 || m > 3 {
		t.Fatalf("live pods %d, running sandboxes %d: over the budget of 3", n, m)
	}
	if len(lost.ids) != 0 {
		t.Fatalf("lost %v", lost.ids)
	}
}

// clockedHeldPod is heldPod on a clock the test moves.
func clockedHeldPod(t *testing.T, f *sandboxtest.Service, lost Notifier, now *time.Time) (*RemoteService, PodID) {
	t.Helper()
	r, err := NewRemote(RemoteConfig{URL: f.URL, ServiceTicket: sandboxtest.Key, Runtime: "multica", TicketKey: []byte("0123456789abcdef0123"),
		WarmPods: 1, MaxPods: 3, StartTimeout: time.Minute, Notify: lost, Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r.tick(ctx)
	r.Authenticate(f.Sandboxes()[0].Env[PodTicketEnv])
	id, err := r.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r, id
}

// A resume asked while the pause still runs counts its start timeout from
// its own call to the service, not from when it was asked: a slow snapshot
// does not lose the pod.
func TestRemoteResumeTimesOutFromItsOwnCall(t *testing.T) {
	f := sandboxtest.New(t)
	now := time.Now()
	lost := &lostRecorder{}
	r, id := clockedHeldPod(t, f, lost, &now)
	ctx := context.Background()
	f.Hold(true, true)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(50 * time.Second) // the snapshot is slow
	r.tick(ctx)
	f.Settle()
	f.Hold(false, true)
	r.tick(ctx) // paused: the resume is called
	now = now.Add(20 * time.Second)
	r.tick(ctx) // the restore runs
	if len(lost.ids) != 0 {
		t.Fatalf("lost %v 20s into its resume", lost.ids)
	}
	f.Settle()
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("%s, want held", got)
	}
	// A resume that does not finish within the start timeout of its call
	// is lost.
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.tick(ctx)
	f.Hold(false, true)
	if err := r.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	r.tick(ctx)
	if len(lost.ids) != 1 || lost.ids[0] != id {
		t.Fatalf("lost %v, want %s past its start timeout", lost.ids, id)
	}
}

// A pause asked again, because the service still lists the sandbox running,
// and refused there, loses the pod as a pause the service gave up on does:
// it is not left pausing, counted against the budget, until its hold ends.
func TestRemoteLosesAPodWhosePauseAskedAgainIsRefused(t *testing.T) {
	f := sandboxtest.New(t)
	now := time.Now()
	lost := &lostRecorder{}
	r, id := clockedHeldPod(t, f, lost, &now)
	ctx := context.Background()
	f.Hold(true, false)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The pause never took (the service lost it), and now it is refused.
	f.SetState(string(id), sandboxtest.Running, "")
	f.RefusePauses(true)
	now = now.Add(askAgain + time.Second)
	r.tick(ctx)
	if len(lost.ids) != 1 || lost.ids[0] != id {
		t.Fatalf("lost %v, want %s", lost.ids, id)
	}
	if f.Has(string(id)) {
		t.Fatal("the sandbox was kept")
	}
}

// A listing taken before a pause landed may still show the reason an
// earlier pause, cancelled, left on the running sandbox: only a pause
// failure since the pod last ran loses it.
func TestRemoteAnEarlierFailedPauseDoesNotLoseTheNextOne(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, _ := heldPod(t, f, lost)
	ctx := context.Background()
	// An earlier pause was cancelled: the sandbox ran on, with the reason.
	f.SetState(string(id), sandboxtest.Pausing, "")
	time.Sleep(time.Millisecond)
	f.SetState(string(id), sandboxtest.Running, "PAUSE_CANCELLED")
	r.tick(ctx)
	before, _ := f.Get(string(id))
	f.Hold(true, false)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	pausing, _ := f.Get(string(id))
	f.Rewind(before)
	r.tick(ctx) // a listing taken before the pause landed
	if len(lost.ids) != 0 {
		t.Fatalf("lost %v on a listing older than the pause", lost.ids)
	}
	f.Rewind(pausing)
	f.Settle()
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodPaused {
		t.Fatalf("%s, want paused", got)
	}
}

// The same stale reason does not make a resume asked while pausing take the
// incarnation being paused for one that runs on.
func TestRemoteAnEarlierFailedPauseIsNotTakenForTheResume(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, _ := heldPod(t, f, lost)
	ctx := context.Background()
	f.SetState(string(id), sandboxtest.Pausing, "")
	time.Sleep(time.Millisecond)
	f.SetState(string(id), sandboxtest.Running, "PAUSE_CANCELLED")
	r.tick(ctx)
	before, _ := f.Get(string(id))
	f.Hold(true, false)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	pausing, _ := f.Get(string(id))
	f.Rewind(before)
	r.tick(ctx) // a listing taken before the pause landed
	if got := stateOf(t, r, id); got != PodResuming {
		t.Fatalf("%s on a listing older than the pause, want resuming", got)
	}
	f.Rewind(pausing)
	f.Settle()
	r.tick(ctx) // paused: the resume is called
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("%s, want held", got)
	}
	if sb, _ := f.Get(string(id)); sb.Generation != 2 || len(lost.ids) != 0 {
		t.Fatalf("generation %d, lost %v: want generation 2, none lost", sb.Generation, lost.ids)
	}
}

// With the budget full, a resume takes the room a pod still pausing is about
// to free: it waits for that pause instead of being refused, and the budget
// holds throughout. A second resume finds no pause left to wait for.
// waitingResume fills the budget of 3, pauses one pod (id), and resumes it
// while another (other) is still pausing: the resume waits for that pause.
func waitingResume(t *testing.T, f *sandboxtest.Service, lost Notifier) (r *RemoteService, id, other PodID) {
	t.Helper()
	r, id, _ = heldPod(t, f, lost) // budget 3
	ctx := context.Background()
	r.Want(2)
	r.tick(ctx)
	if err := r.Pause(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.Want(3)
	r.tick(ctx) // id paused; a third warm pod fills its room
	for _, sb := range f.Sandboxes() {
		r.Authenticate(sb.Env[PodTicketEnv])
	}
	other, err := r.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.Want(0)
	f.Hold(true, false)
	if err := r.Pause(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, id); err != nil {
		t.Fatalf("resume with a pause under way: %v, want it to wait for that pause", err)
	}
	return r, id, other
}

func TestRemoteResumeTakesTheRoomOfAPauseUnderWay(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, other := waitingResume(t, f, lost)
	ctx := context.Background()
	r.tick(ctx)
	if got := stateOf(t, r, id); got != PodPaused {
		t.Fatalf("while the other pause runs: %s, want reported paused, as its sandbox is", got)
	}
	if n := livePods(r); n > 3 {
		t.Fatalf("live pods %d: the waiting resume is counted as running", n)
	}
	if n := runningSandboxes(f); n > 3 {
		t.Fatalf("running sandboxes %d: over the budget of 3", n)
	}
	f.Settle()
	// One listing finds the other pod paused, the next asks id's resume
	// (a listing may take id before the other pod), the last sees it run.
	for range 3 {
		r.tick(ctx)
		if n := runningSandboxes(f); n > 3 {
			t.Fatalf("running sandboxes %d: over the budget of 3", n)
		}
	}
	if got := stateOf(t, r, id); got != PodHeld {
		t.Fatalf("after the other pause: %s, want held", got)
	}
	if n, m := livePods(r), runningSandboxes(f); n > 3 || m > 3 {
		t.Fatalf("live pods %d, running sandboxes %d: over the budget of 3", n, m)
	}
	if err := r.Resume(ctx, other); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("a second resume with no pause left: %v, want ErrNoRoom", err)
	}
	if len(lost.ids) != 0 {
		t.Fatalf("lost %v", lost.ids)
	}
}

// A pod whose resume waits for another pause, and whose sandbox ends
// meanwhile, is reported lost, not paused.
func TestRemoteAWaitingResumeWhoseSandboxEndsIsLost(t *testing.T) {
	f := sandboxtest.New(t)
	lost := &lostRecorder{}
	r, id, _ := waitingResume(t, f, lost)
	f.End(string(id), "ended")
	r.tick(context.Background())
	if got := stateOf(t, r, id); got != PodLost {
		t.Fatalf("%s, want lost", got)
	}
}
