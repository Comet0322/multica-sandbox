package llm_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"sandbox-gateway/llm"
	"sandbox-gateway/policy"
)

type tasks map[string]policy.TaskFacts

func (t tasks) TaskFacts(_ context.Context, token string) (policy.TaskFacts, error) {
	if token == "mat_broken" {
		return policy.TaskFacts{}, errors.New("connection refused")
	}
	f := t[token]
	if f.Member != nil {
		m := *f.Member
		f.Member = &m
	}
	return f, nil
}

type keys map[string]map[policy.Provider]string

func (k keys) Keys(_ context.Context, email string) (map[policy.Provider]string, error) {
	out := map[policy.Provider]string{}
	for p, key := range k[email] {
		out[p] = key
	}
	return out, nil
}

// upstream is a fake provider that records what reached it.
type upstream struct {
	mu   sync.Mutex
	got  []*http.Request
	body []string
	*httptest.Server
}

func newUpstream(t *testing.T, h http.HandlerFunc) *upstream {
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.got = append(u.got, r)
		u.body = append(u.body, string(b))
		u.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1"}`)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.got)
}

const (
	liveToken  = "mat_live"
	endedToken = "mat_ended"
	orphan     = "mat_orphan"
	keyless    = "mat_keyless"
)

// auditLog collects the audit lines. The proxy writes a call's line after
// the response reached the agent, so a reader waits for it.
type auditLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (a *auditLog) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.Write(p)
}

func (a *auditLog) String() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.buf.String()
}

func (a *auditLog) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.buf.Reset()
}

func gateway(t *testing.T, up *upstream) (*httptest.Server, *auditLog) {
	t.Helper()
	ana := &policy.Member{Email: "ana@example.com"}
	bo := &policy.Member{Email: "bo@example.com"}
	base, _ := url.Parse(up.URL + "/base")
	audit := &auditLog{}
	h := llm.New(llm.Config{
		Tasks: tasks{
			liveToken:  {State: policy.TaskLive, TaskID: "task-1", WorkspaceID: "ws-1", Member: ana},
			endedToken: {State: policy.TaskEnded, TaskID: "task-2", WorkspaceID: "ws-1", Member: ana},
			orphan:     {State: policy.TaskLive, TaskID: "task-3", WorkspaceID: "ws-1"},
			keyless:    {State: policy.TaskLive, TaskID: "task-4", WorkspaceID: "ws-1", Member: bo},
		},
		Keys: keys{"ana@example.com": {policy.Anthropic: "sk-ant-ana", policy.OpenAI: "sk-oa-ana"}},
		Upstreams: map[policy.Provider]*url.URL{
			policy.Anthropic: base,
			policy.OpenAI:    base,
		},
		Audit: slog.New(slog.NewJSONHandler(audit, nil)),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	gw := httptest.NewServer(h)
	t.Cleanup(gw.Close)
	return gw, audit
}

func post(t *testing.T, url string, header map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func auditLines(t *testing.T, audit *auditLog) []map[string]any {
	t.Helper()
	for i := 0; audit.String() == "" && i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(audit.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("audit line %q: %v", l, err)
		}
		out = append(out, m)
	}
	return out
}

func TestAnthropicCallGoesUpstreamWithTheMembersKey(t *testing.T) {
	up := newUpstream(t, nil)
	gw, audit := gateway(t, up)
	body := `{"model":"claude-test","messages":[{"role":"user","content":"secret prompt"}]}`
	resp, got := post(t, gw.URL+"/llm/anthropic/v1/messages?beta=true",
		map[string]string{"x-api-key": liveToken, "anthropic-version": "2023-06-01"}, body)
	if resp.StatusCode != 200 || got != `{"id":"msg_1"}` {
		t.Fatalf("status %d body %s", resp.StatusCode, got)
	}
	r := up.got[0]
	if r.URL.Path != "/base/v1/messages" || r.URL.RawQuery != "beta=true" {
		t.Errorf("upstream got %s", r.URL)
	}
	if r.Header.Get("X-Api-Key") != "sk-ant-ana" || r.Header.Get("Authorization") != "" {
		t.Errorf("upstream got x-api-key %q authorization %q", r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"))
	}
	if r.Header.Get("Anthropic-Version") != "2023-06-01" || up.body[0] != body {
		t.Errorf("upstream got version %q body %q", r.Header.Get("Anthropic-Version"), up.body[0])
	}
	lines := auditLines(t, audit)
	if len(lines) != 1 {
		t.Fatalf("audit: %s", audit)
	}
	want := map[string]any{"msg": "llm call", "task": "task-1", "member": "ana@example.com", "provider": "anthropic", "model": "claude-test", "status": float64(200)}
	for k, v := range want {
		if lines[0][k] != v {
			t.Errorf("audit %s = %v, want %v", k, lines[0][k], v)
		}
	}
	if _, ok := lines[0]["duration_ms"]; !ok {
		t.Error("audit has no duration_ms")
	}
	for _, secret := range []string{"sk-ant-ana", liveToken, "secret prompt"} {
		if strings.Contains(audit.String(), secret) {
			t.Errorf("the audit line carries %q", secret)
		}
	}
}

func TestOpenAICallTakesTheTokenAsBearer(t *testing.T) {
	up := newUpstream(t, nil)
	gw, _ := gateway(t, up)
	resp, _ := post(t, gw.URL+"/llm/openai/v1/chat/completions", map[string]string{"Authorization": "Bearer " + liveToken}, `{"model":"gpt-test"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	r := up.got[0]
	if r.Header.Get("Authorization") != "Bearer sk-oa-ana" || r.Header.Get("X-Api-Key") != "" {
		t.Errorf("upstream got authorization %q x-api-key %q", r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"))
	}
}

func TestDenials(t *testing.T) {
	up := newUpstream(t, nil)
	gw, audit := gateway(t, up)
	for name, tc := range map[string]struct {
		token  string
		status int
		reason string
	}{
		"no token":           {"", 401, policy.ReasonUnknownTask},
		"random token":       {"mat_0123456789", 401, policy.ReasonUnknownTask},
		"ended task":         {endedToken, 403, policy.ReasonTaskEnded},
		"no member":          {orphan, 403, policy.ReasonNoMember},
		"member with no key": {keyless, 403, "the gateway holds no anthropic key for bo@example.com"},
		"Multica unreadable": {"mat_broken", 503, "Multica's database cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			audit.Reset()
			resp, body := post(t, gw.URL+"/llm/anthropic/v1/messages", map[string]string{"x-api-key": tc.token}, `{"model":"m"}`)
			var e struct {
				Error struct{ Type, Message string }
			}
			json.Unmarshal([]byte(body), &e)
			if resp.StatusCode != tc.status || e.Error.Message != "sandbox gateway: "+tc.reason {
				t.Errorf("status %d body %s, want %d %q", resp.StatusCode, body, tc.status, tc.reason)
			}
			if l := auditLines(t, audit); len(l) != 1 || l[0]["reason"] != tc.reason || l[0]["status"] != float64(tc.status) {
				t.Errorf("audit: %s", audit)
			}
		})
	}
	if n := up.calls(); n != 0 {
		t.Errorf("the upstream got %d calls", n)
	}
}

// An event the upstream flushed reaches the agent while the upstream still
// holds the response open.
func TestServerSentEventsStreamUnbuffered(t *testing.T) {
	release := make(chan struct{})
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	})
	defer close(release)
	gw, _ := gateway(t, up)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/llm/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	req.Header.Set("x-api-key", liveToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "event: message_start\n" {
			t.Errorf("first line %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first event did not arrive while the upstream held the stream")
	}
}

func TestAnUnreachableUpstreamIsABadGateway(t *testing.T) {
	up := newUpstream(t, nil)
	gw, audit := gateway(t, up)
	up.Close()
	resp, _ := post(t, gw.URL+"/llm/anthropic/v1/messages", map[string]string{"x-api-key": liveToken}, `{}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status %d", resp.StatusCode)
	}
	if l := auditLines(t, audit); l[0]["status"] != float64(502) {
		t.Errorf("audit: %s", audit)
	}
}
