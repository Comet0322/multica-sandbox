// Package sandboxtest is a fake of the sandbox service's lifecycle API, the
// part of it the manager uses: create, list, get, delete, pause, resume,
// renew-expiration and the metadata patch. A create runs at once (it binds a
// warm pod), a pause pauses at once and a resume runs at once, the next
// generation, unless a test makes them fail. It keeps no pods: a sandbox's
// pod is its state.
//
// It imports nothing of the manager, so the sandbox package's own tests use
// it too.
package sandboxtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The states of a sandbox, as the service names them.
const (
	Running    = "Running"
	Pausing    = "Pausing"
	Paused     = "Paused"
	Resuming   = "Resuming"
	Failed     = "Failed"
	Terminated = "Terminated"
)

// Key is the API key the fake takes.
const Key = "test-client-key"

// Sandbox is one sandbox as the fake keeps it.
type Sandbox struct {
	ID       string
	Runtime  string
	State    string
	Reason   string
	Message  string
	Metadata map[string]string
	// Env is the create's env, which every incarnation's workload gets.
	Env        map[string]string
	Generation int
	CreatedAt  time.Time
	ExpiresAt  time.Time
	// TransitionAt is when the sandbox last changed state.
	TransitionAt time.Time
}

func (sb *Sandbox) clone() Sandbox {
	out := *sb
	out.Metadata = maps(sb.Metadata)
	out.Env = maps(sb.Env)
	return out
}

func maps(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Service is the fake. Its methods are safe for concurrent use.
type Service struct {
	*httptest.Server
	// Lifetime is a new sandbox's lifetime; zero means 24 hours.
	Lifetime time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	boxes   map[string]*Sandbox
	order   []string
	idem    map[string]string
	n       int
	calls   []string
	creates int
	// createFails, while set, answers every create with HTTP 500;
	// listFails every listing with HTTP 503.
	createFails, listFails bool
	// pauseFails and resumeFails are the sandboxes whose next pause or
	// resume the service gives up on; "*" stands for every sandbox.
	pauseFails, resumeFails map[string]bool
	// holdPause and holdResume keep pauses and resumes in flight
	// (Pausing, Resuming) until Settle.
	holdPause, holdResume bool
	// refusePause, while set, answers every pause of a running sandbox
	// with HTTP 409, as the service does for one it cannot pause.
	refusePause bool
}

// New starts a fake; it stops when the test ends.
func New(t interface{ Cleanup(func()) }) *Service {
	f := &Service{boxes: map[string]*Sandbox{}, idem: map[string]string{}, pauseFails: map[string]bool{}, resumeFails: map[string]bool{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *Service) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

type statusJSON struct {
	State            string `json:"state"`
	Reason           string `json:"reason,omitempty"`
	Message          string `json:"message,omitempty"`
	LastTransitionAt string `json:"lastTransitionAt"`
}

type sandboxJSON struct {
	ID         string            `json:"id"`
	Status     statusJSON        `json:"status"`
	Metadata   map[string]string `json:"metadata"`
	Extensions map[string]string `json:"extensions"`
	CreatedAt  string            `json:"createdAt"`
	ExpiresAt  string            `json:"expiresAt,omitempty"`
}

func (sb *Sandbox) json() sandboxJSON {
	out := sandboxJSON{ID: sb.ID, Status: statusJSON{State: sb.State, Reason: sb.Reason, Message: sb.Message, LastTransitionAt: sb.TransitionAt.UTC().Format(time.RFC3339Nano)},
		Metadata:   maps(sb.Metadata),
		Extensions: map[string]string{"runtime": sb.Runtime, "generation": strconv.Itoa(sb.Generation)},
		CreatedAt:  sb.CreatedAt.UTC().Format(time.RFC3339Nano)}
	if !sb.ExpiresAt.IsZero() {
		out.ExpiresAt = sb.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"code": http.StatusText(code), "message": msg})
}

func (f *Service) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("OPEN-SANDBOX-API-KEY") != Key {
		writeErr(w, http.StatusUnauthorized, "a valid OPEN-SANDBOX-API-KEY is required")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(parts) >= 2 && parts[0] == "sandboxes" {
		f.calls = append(f.calls, r.Method+" "+strings.Join(append([]string{""}, parts[2:]...), "/")+" "+parts[1])
	}
	switch {
	case r.Method == http.MethodPost && path == "/sandboxes":
		f.create(w, r)
	case r.Method == http.MethodGet && path == "/sandboxes":
		f.list(w, r)
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodGet:
		if sb := f.live(parts[1]); sb != nil {
			writeJSON(w, http.StatusOK, sb.json())
			return
		}
		writeErr(w, http.StatusNotFound, "sandbox not found")
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodDelete:
		if sb := f.live(parts[1]); sb != nil {
			f.to(sb, Terminated, "DELETED", "deleted by its client")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeErr(w, http.StatusNotFound, "sandbox not found")
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost:
		sb := f.live(parts[1])
		if sb == nil {
			writeErr(w, http.StatusNotFound, "sandbox not found")
			return
		}
		switch parts[2] {
		case "pause":
			f.pause(w, sb)
		case "resume":
			f.resume(w, sb)
		case "renew-expiration":
			var req struct {
				ExpiresAt time.Time `json:"expiresAt"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeErr(w, http.StatusBadRequest, "expiresAt (RFC 3339) is required")
				return
			}
			sb.ExpiresAt = req.ExpiresAt
			writeJSON(w, http.StatusOK, map[string]string{"expiresAt": req.ExpiresAt.UTC().Format(time.RFC3339Nano)})
		default:
			writeErr(w, http.StatusNotImplemented, "not supported")
		}
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "metadata" && r.Method == http.MethodPatch:
		sb := f.live(parts[1])
		if sb == nil {
			writeErr(w, http.StatusNotFound, "sandbox not found")
			return
		}
		var patch map[string]*string
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, http.StatusBadRequest, "the body is a JSON object of string or null values")
			return
		}
		for k, v := range patch {
			if v == nil {
				delete(sb.Metadata, k)
			} else {
				sb.Metadata[k] = *v
			}
		}
		writeJSON(w, http.StatusOK, sb.json())
	default:
		writeErr(w, http.StatusNotImplemented, r.Method+" "+r.URL.Path+" is not supported")
	}
}

// to puts a sandbox in a state, with a reason and a message; its
// transition time moves when the state changes, as the service's does.
// Callers hold f.mu.
func (f *Service) to(sb *Sandbox, state, reason, message string) {
	if sb.State != state {
		sb.TransitionAt = f.now()
	}
	sb.State, sb.Reason, sb.Message = state, reason, message
}

// live is a sandbox that has not terminated, nil for none. Callers hold f.mu.
func (f *Service) live(id string) *Sandbox {
	sb := f.boxes[id]
	if sb == nil || sb.State == Terminated {
		return nil
	}
	return sb
}

func (f *Service) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Env        map[string]string `json:"env"`
		Metadata   map[string]string `json:"metadata"`
		Extensions map[string]any    `json:"extensions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "the body is not a create request")
		return
	}
	if f.createFails {
		writeErr(w, http.StatusInternalServerError, "record the sandbox failed")
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if id, ok := f.idem[key]; ok {
			writeJSON(w, http.StatusAccepted, f.boxes[id].json())
			return
		}
	}
	f.n++
	f.creates++
	now := f.now()
	life := f.Lifetime
	if life == 0 {
		life = 24 * time.Hour
	}
	rt, _ := req.Extensions["runtime"].(string)
	sb := &Sandbox{ID: fmt.Sprintf("sbx%06d", f.n), Runtime: rt, State: Running, Metadata: maps(req.Metadata), Env: maps(req.Env),
		Generation: 1, CreatedAt: now, ExpiresAt: now.Add(life), TransitionAt: now}
	f.boxes[sb.ID] = sb
	f.order = append(f.order, sb.ID)
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		f.idem[key] = sb.ID
	}
	writeJSON(w, http.StatusAccepted, sb.json())
}

func (f *Service) list(w http.ResponseWriter, r *http.Request) {
	if f.listFails {
		writeErr(w, http.StatusServiceUnavailable, "list sandboxes failed")
		return
	}
	q := r.URL.Query()
	filter, err := url.ParseQuery(q.Get("metadata"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "metadata filter")
		return
	}
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("pageSize"))
	page, size = max(page, 1), min(max(size, 1), 200)
	var items []sandboxJSON
	for _, id := range f.order {
		sb := f.boxes[id]
		if sb.State == Terminated {
			continue
		}
		match := true
		for k, v := range filter {
			match = match && len(v) > 0 && sb.Metadata[k] == v[len(v)-1]
		}
		if match {
			items = append(items, sb.json())
		}
	}
	total := len(items)
	from, to := min((page-1)*size, total), min(page*size, total)
	writeJSON(w, http.StatusOK, map[string]any{"items": append([]sandboxJSON{}, items[from:to]...),
		"pagination": map[string]any{"page": page, "pageSize": size, "totalItems": total, "hasNextPage": to < total}})
}

func (f *Service) pause(w http.ResponseWriter, sb *Sandbox) {
	switch sb.State {
	case Pausing, Paused:
	case Running:
		if f.refusePause {
			writeErr(w, http.StatusConflict, "the runtime keeps no snapshot")
			return
		}
		f.to(sb, Pausing, "", "")
		if !f.holdPause {
			f.finishPause(sb)
		}
	default:
		writeErr(w, http.StatusConflict, "a "+sb.State+" sandbox cannot pause")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (f *Service) finishPause(sb *Sandbox) {
	if f.pauseFails[sb.ID] || f.pauseFails["*"] {
		delete(f.pauseFails, sb.ID)
		f.to(sb, Running, "PAUSE_FAILED", "the snapshot could not be taken")
		return
	}
	f.to(sb, Paused, "", "")
}

func (f *Service) resume(w http.ResponseWriter, sb *Sandbox) {
	switch sb.State {
	case Resuming, Running:
	case Paused:
		f.to(sb, Resuming, "", "")
		if !f.holdResume {
			f.finishResume(sb)
		}
	default:
		writeErr(w, http.StatusConflict, "a "+sb.State+" sandbox cannot resume")
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (f *Service) finishResume(sb *Sandbox) {
	sb.Generation++
	if f.resumeFails[sb.ID] || f.resumeFails["*"] {
		delete(f.resumeFails, sb.ID)
		f.to(sb, Paused, "RESTORE_FAILED", "the snapshot to restore is not available")
		return
	}
	f.to(sb, Running, "", "")
}

// Test controls.

// Sandboxes lists the sandboxes that have not terminated, in creation
// order.
func (f *Service) Sandboxes() []Sandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Sandbox
	for _, id := range f.order {
		if sb := f.boxes[id]; sb.State != Terminated {
			out = append(out, sb.clone())
		}
	}
	return out
}

// Get returns a sandbox, terminated or not; false when it never existed.
func (f *Service) Get(id string) (Sandbox, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sb := f.boxes[id]
	if sb == nil {
		return Sandbox{}, false
	}
	return sb.clone(), true
}

// Has reports whether a sandbox exists and has not terminated.
func (f *Service) Has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live(id) != nil
}

// Creates counts the sandboxes created.
func (f *Service) Creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

// Calls lists the calls on single sandboxes, as "<method> /<action> <id>"
// ("POST /pause sbx000001", "DELETE / sbx000001").
func (f *Service) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// End ends a sandbox as the service does at its expiry or its paused_ttl:
// it terminates, pod and snapshot gone.
func (f *Service) End(id, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb := f.boxes[id]; sb != nil {
		f.to(sb, Terminated, reason, "the sandbox ended")
	}
}

// Fail fails a sandbox as the service does when its pod is lost.
func (f *Service) Fail(id, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb := f.boxes[id]; sb != nil {
		f.to(sb, Failed, "POD_LOST", message)
	}
}

// SetState puts a sandbox in a state, with a reason.
func (f *Service) SetState(id, state, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb := f.boxes[id]; sb != nil {
		f.to(sb, state, reason, sb.Message)
	}
}

// Rewind puts a sandbox's status back as an earlier Get returned it, as a
// listing taken before a call landed shows it.
func (f *Service) Rewind(was Sandbox) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb := f.boxes[was.ID]; sb != nil {
		sb.State, sb.Reason, sb.Message, sb.TransitionAt = was.State, was.Reason, was.Message, was.TransitionAt
	}
}

// FailCreates makes every create fail while on is set.
func (f *Service) FailCreates(on bool) {
	f.mu.Lock()
	f.createFails = on
	f.mu.Unlock()
}

// FailListings makes every listing fail while on is set.
func (f *Service) FailListings(on bool) {
	f.mu.Lock()
	f.listFails = on
	f.mu.Unlock()
}

// FailNextPause makes the service give up the next pause of a sandbox ("*":
// of every sandbox, until Settle with no holds): it goes back to Running
// with PAUSE_FAILED.
func (f *Service) FailNextPause(id string) {
	f.mu.Lock()
	f.pauseFails[id] = true
	f.mu.Unlock()
}

// FailNextResume makes the service give up the next resume of a sandbox
// ("*": of every sandbox): it goes back to Paused with RESTORE_FAILED.
func (f *Service) FailNextResume(id string) {
	f.mu.Lock()
	f.resumeFails[id] = true
	f.mu.Unlock()
}

// RefusePauses makes the service refuse every pause of a running sandbox
// while on is set.
func (f *Service) RefusePauses(on bool) {
	f.mu.Lock()
	f.refusePause = on
	f.mu.Unlock()
}

// Hold keeps pauses and resumes in flight (Pausing, Resuming) until Settle.
func (f *Service) Hold(pause, resume bool) {
	f.mu.Lock()
	f.holdPause, f.holdResume = pause, resume
	f.mu.Unlock()
}

// Settle finishes the pauses and resumes in flight and stops holding them.
func (f *Service) Settle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdPause, f.holdResume = false, false
	for _, id := range f.order {
		switch sb := f.boxes[id]; sb.State {
		case Pausing:
			f.finishPause(sb)
		case Resuming:
			f.finishResume(sb)
		}
	}
}
