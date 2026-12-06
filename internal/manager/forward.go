package manager

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

// The listeners a replica serves, by the name its address is recorded under
// with the leadership.
const (
	ListenerPods  = "pods"
	ListenerAdmin = "admin"
)

// A follower serves every request by forwarding it to the leader, as a
// standby of Vault or Consul does, so both replicas are Ready and either may
// stand behind the Service. Forwarding never loops: a request is forwarded
// once at most (headerForwarded), never to this replica's own address, and
// never to the replica the leadership names when that is this one (the
// store reads only the others).
const (
	// headerForwarded marks a request a follower forwarded.
	headerForwarded = "Sandbox-Manager-Forwarded"
	// headerNotLeader marks the answer of a replica that does not lead to a
	// forwarded request, so the follower that forwarded it tries again.
	headerNotLeader = "Sandbox-Manager-Not-Leader"
	// maxReplay is the largest request body a follower keeps, so that it
	// can forward the request again, or serve it itself, when a forward
	// finds no leader; a larger one is forwarded once.
	maxReplay = 1 << 20
	// forwardRetry is how often a follower whose forward found no leader
	// tries again.
	forwardRetry = 250 * time.Millisecond
)

var errNotLeader = errors.New("the replica forwarded to does not lead")

func newForwardTransport() http.RoundTripper {
	return &http.Transport{
		// Straight to the leader, never through an HTTP proxy the
		// environment names.
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
	}
}

// Gate serves a listener's handler h: itself while the replica leads, by
// forwarding to the leader while it follows. /healthz is always this
// replica's own (it is alive), and so is /readyz (see ready).
//
// A request that comes while no replica leads, while this one takes over or
// steps down, or while the leader cannot be reached waits, as it would in the
// listener's backlog of a manager starting, so a pod's daemon that calls
// then is served rather than refused (a refused registration holds a daemon
// back for a minute): up to twice the TTL for a leader, the longest a
// failover takes, and for as long as this replica's own takeover. A
// follower that takes over meanwhile serves the request itself.
func (r *Replica) Gate(listener string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/healthz":
			h.ServeHTTP(w, req)
		case "/readyz":
			r.ready(w, req, h)
		default:
			r.serve(listener, h, w, req)
		}
	})
}

// ready answers /readyz: Ready while the replica can serve, as the leader
// (h answers, ok or degraded), taking over, or following while it reaches
// the database (it forwards, or takes over when nobody leads); not while it
// cannot read the leadership, nor once it is stopped: while it steps down
// and drains.
func (r *Replica) ready(w http.ResponseWriter, req *http.Request, h http.Handler) {
	s := r.state()
	switch {
	case s.role == leading:
		h.ServeHTTP(w, req)
	case s.role == takingOver:
		writeReady(w, http.StatusOK, map[string]any{"status": "taking over"})
	case s.role == following && s.reachable:
		writeReady(w, http.StatusOK, map[string]any{"status": "follower", "leader": s.leader.name, "forwarded": r.forwarded.Load()})
	case s.role == following:
		writeReady(w, http.StatusServiceUnavailable, map[string]any{"status": "follower", "reason": "cannot read the leadership from the database"})
	case s.role == steppingDown:
		writeReady(w, http.StatusServiceUnavailable, map[string]any{"status": "stepping down"})
	default:
		writeReady(w, http.StatusServiceUnavailable, map[string]any{"status": "stopping"})
	}
}

func writeReady(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// serve serves a request that is not a probe: see Gate.
func (r *Replica) serve(listener string, h http.Handler, w http.ResponseWriter, req *http.Request) {
	if r.state().role == leading {
		h.ServeHTTP(w, req)
		return
	}
	rewind, once, ok := keepBody(w, req)
	if !ok {
		return
	}
	forwarded := req.Header.Get(headerForwarded) != ""
	deadline := time.Now().Add(2 * r.l.TTL)
	for {
		s := r.state()
		if s.role == leading {
			rewind()
			h.ServeHTTP(w, req)
			return
		}
		if forwarded && s.role != takingOver {
			// One hop at most: the follower that forwarded it tries again.
			w.Header().Set(headerNotLeader, "1")
			http.Error(w, "this replica of the manager does not lead", http.StatusServiceUnavailable)
			return
		}
		if (s.role == following || s.role == stopped) && s.leader.name != "" {
			to := s.leader.addresses[listener]
			if to == "" || to == r.l.Addresses[listener] {
				http.Error(w, fmt.Sprintf("this replica of the manager follows, and the leader %s's %s listener is not reachable from it: ask the leader", s.leader.name, listener),
					http.StatusServiceUnavailable)
				return
			}
			rewind()
			if r.forward(w, req, to, s.leader.name) {
				return
			}
			if once {
				http.Error(w, "the leader of the manager could not be reached", http.StatusBadGateway)
				return
			}
		}
		if s.role != takingOver && time.Now().After(deadline) {
			http.Error(w, "no replica of the manager leads", http.StatusServiceUnavailable)
			return
		}
		select {
		case <-req.Context().Done():
			return
		case <-s.changed:
		case <-time.After(forwardRetry):
		}
	}
}

// keepBody keeps the request's body in memory, up to maxReplay bytes, and
// returns rewind, which sets it to be read again from the start. A larger
// body is read as it comes, once: once is then true. ok is false when the
// body could not be read; the request is then answered.
func keepBody(w http.ResponseWriter, req *http.Request) (rewind func(), once, ok bool) {
	kept, err := io.ReadAll(io.LimitReader(req.Body, maxReplay+1))
	if err != nil {
		http.Error(w, "read the request: "+err.Error(), http.StatusBadRequest)
		return nil, false, false
	}
	if len(kept) > maxReplay {
		rest := req.Body
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(kept), rest), rest}
		return func() {}, true, true
	}
	return func() { req.Body = io.NopCloser(bytes.NewReader(kept)) }, false, true
}

// forward sends the request to the leader at the given address and relays
// its answer, a websocket included; false when the leader could not be
// reached or answered that it does not lead, and nothing was answered.
func (r *Replica) forward(w http.ResponseWriter, req *http.Request, to, leader string) bool {
	var failed error
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: to})
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Set(headerForwarded, "1")
		},
		Transport:     r.transport,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(r.log.Handler(), slog.LevelWarn),
		ModifyResponse: func(resp *http.Response) error {
			if resp.Header.Get(headerNotLeader) != "" {
				return errNotLeader
			}
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) { failed = err },
	}
	p.ServeHTTP(w, req)
	r.mu.Lock()
	logIt := failed != nil && !r.failing[to]
	if failed == nil {
		delete(r.failing, to)
	} else {
		r.failing[to] = true
	}
	r.mu.Unlock()
	if failed == nil {
		r.forwarded.Add(1)
		return true
	}
	if logIt {
		r.log.Warn("forward to the leader; waiting for it or another", "leader", leader, "address", to, "error", failed)
	}
	return false
}
