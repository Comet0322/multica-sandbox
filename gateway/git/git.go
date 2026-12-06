// Package git is the gateway's git smart-HTTP proxy. An agent clones and
// pushes http://<gateway>/git/<project path>.git with its Multica task token
// as the HTTP password (the user name is ignored); the proxy asks the policy
// and forwards to the forge with the gateway's own token. A push's ref
// updates and push options, the pkt-lines at the start of its body, are read
// and decided before any of it is forwarded; the pack behind them then
// streams through.
package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sandbox-gateway/policy"
)

// Tasks tells the facts of the task a token names.
type Tasks interface {
	TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error)
}

// Targets tells what the policy needs of a repository for a member's
// request (forge.GitLab).
type Targets interface {
	Target(ctx context.Context, email, path string) (policy.Target, error)
}

// Config is what New needs.
type Config struct {
	Tasks   Tasks
	Targets Targets
	// Forge is the forge's base URL; Token is the gateway's token for it,
	// sent as the HTTP password.
	Forge  *url.URL
	Ticket string
	// RepoHost is the host name Multica's repository URLs give the forge:
	// a request for <path> is a request for the repository RepoHost/<path>.
	RepoHost string
	// Transport carries the calls to the forge. Nil means
	// http.DefaultTransport.
	Transport http.RoundTripper
	// Audit gets one line per call. Log gets the errors.
	Audit, Log *slog.Logger
}

// New returns the handler of /git/.
func New(cfg Config) http.Handler { return &proxy{cfg: cfg} }

type proxy struct{ cfg Config }

// The three smart-HTTP endpoints of a repository. A path segment may not
// start with a dot, so "." and ".." never reach the forge.
var route = regexp.MustCompile(`^/git/((?:[A-Za-z0-9_][A-Za-z0-9_.-]*/)+[A-Za-z0-9_][A-Za-z0-9_.-]*)\.git/(info/refs|git-upload-pack|git-receive-pack)$`)

// endpoint is one smart-HTTP call: info/refs?service=S, or a POST to S.
type endpoint struct {
	path    string // the project path, as asked
	service string // git-upload-pack or git-receive-pack
	refs    bool   // info/refs, the advertisement
}

func (e endpoint) String() string {
	if e.refs {
		return "info/refs?service=" + e.service
	}
	return e.service
}

var kinds = map[string]policy.Kind{"git-upload-pack": policy.RepoRead, "git-receive-pack": policy.Push}

func parse(r *http.Request) (endpoint, bool) {
	m := route.FindStringSubmatch(r.URL.Path)
	if m == nil {
		return endpoint{}, false
	}
	e := endpoint{path: m[1], service: m[2], refs: m[2] == "info/refs"}
	if e.refs {
		e.service = r.URL.Query().Get("service")
		return e, r.Method == http.MethodGet && kinds[e.service] != 0
	}
	return e, r.Method == http.MethodPost
}

// call is what the audit line tells of one call.
type call struct {
	start  time.Time
	facts  policy.TaskFacts
	repo   string
	op     string
	refs   []string
	reason string
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := call{start: time.Now()}
	rec := &recorder{ResponseWriter: w}
	defer func() { p.audit(c, rec.status) }()

	e, ok := parse(r)
	if !ok {
		c.reason = "not a smart-HTTP call of a repository"
		refuse(rec, http.StatusNotFound, c.reason)
		return
	}
	req := policy.Request{Kind: kinds[e.service], Repo: policy.RepoOf(p.cfg.RepoHost, e.path)}
	c.repo, c.op = req.Repo.Path, e.String()

	_, ticket, _ := r.BasicAuth()
	if ticket == "" {
		c.reason = "no task token"
		challenge(rec, c.reason)
		return
	}
	facts, err := p.cfg.Tasks.TaskFacts(r.Context(), ticket)
	if err != nil {
		p.cfg.Log.Error("read the task of a token", "error", err)
		c.reason = "Multica's database cannot be read"
		refuse(rec, http.StatusServiceUnavailable, c.reason)
		return
	}
	if facts.State == policy.TaskLive && facts.Member != nil {
		if facts.Target, err = p.cfg.Targets.Target(r.Context(), facts.Member.Email, req.Repo.Path); err != nil {
			p.cfg.Log.Error("read the repository's facts", "repo", req.Repo.Path, "error", err)
			c.facts, c.reason = facts, "GitLab cannot be read"
			refuse(rec, http.StatusServiceUnavailable, c.reason)
			return
		}
	}
	c.facts = facts

	var caps map[string]bool
	if req.Kind == policy.Push && !e.refs {
		var cmds commands
		cmds, err = p.readCommands(r)
		if err != nil {
			c.reason = "the push's ref updates cannot be read: " + err.Error()
			refuse(rec, http.StatusBadRequest, c.reason)
			return
		}
		req.Updates, req.PushOptions, caps = cmds.updates, cmds.options, cmds.caps
		for _, u := range cmds.updates {
			if u.Delete {
				c.refs = append(c.refs, "delete "+u.Ref)
			} else {
				c.refs = append(c.refs, u.Ref)
			}
		}
	}

	d := policy.Decide(facts, req)
	if !d.Allow {
		c.reason = d.Reason
		switch {
		case d.Reason == policy.ReasonUnknownTask:
			challenge(rec, d.Reason)
		case len(req.Updates) > 0 && (caps["report-status"] || caps["report-status-v2"]):
			// The client shows "[remote rejected] <ref> (<reason>)" for each
			// ref; it reads the report only once it has sent its pack.
			io.Copy(io.Discard, io.LimitReader(r.Body, MaxDrain))
			reject(rec, caps, req.Updates, d.Reason)
		default:
			refuse(rec, http.StatusForbidden, d.Reason)
		}
		return
	}
	p.forward(rec, r, e, &c)
}

// MaxDrain is how much of a refused push's pack is read, so its client
// gets to read the refusal.
const MaxDrain = 256 << 20

// readCommands reads the ref updates at the start of a receive-pack body and
// puts back a body that gives the forge the very same bytes. git compresses
// only fetch requests, so a compressed push is refused.
func (p *proxy) readCommands(r *http.Request) (commands, error) {
	if ce := r.Header.Get("Content-Encoding"); ce != "" && ce != "identity" {
		return commands{}, fmt.Errorf("a push body in content encoding %q", ce)
	}
	br := bufio.NewReader(r.Body)
	cmds, err := readCommands(br)
	if err != nil {
		return commands{}, err
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(cmds.raw), br), r.Body}
	return cmds, nil
}

func (p *proxy) forward(w http.ResponseWriter, r *http.Request, e endpoint, c *call) {
	target := *p.cfg.Forge
	target.Path = strings.TrimSuffix(target.Path, "/") + "/" + e.path + ".git/"
	target.RawPath, target.RawQuery = "", ""
	if e.refs {
		target.Path += "info/refs"
		target.RawQuery = "service=" + e.service
	} else {
		target.Path += e.service
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &target
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			pr.Out.SetBasicAuth("sandbox-gateway", p.cfg.Ticket)
		},
		Transport:     p.cfg.Transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Www-Authenticate")
			if resp.StatusCode == http.StatusUnauthorized {
				return errTokenRefused
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			c.reason = "the forge cannot be reached"
			if errors.Is(err, errTokenRefused) {
				c.reason = "the forge refused the gateway's token"
			}
			p.cfg.Log.Error("call the forge", "repo", e.path, "error", err)
			refuse(w, http.StatusBadGateway, c.reason)
		},
	}
	rp.ServeHTTP(w, r)
}

var errTokenRefused = errors.New("the forge answered 401 to the gateway's token")

func (p *proxy) audit(c call, status int) {
	member := ""
	if c.facts.Member != nil {
		member = c.facts.Member.Email
	}
	attrs := []any{
		"task", c.facts.TaskID,
		"member", member,
		"repo", c.repo,
		"op", c.op,
		"status", status,
		"duration_ms", time.Since(c.start).Milliseconds(),
	}
	if t := c.facts.Target; t.UserRule != "" {
		attrs = append(attrs, "gitlab_user", t.User, "access", t.Access.String())
	}
	if c.refs != nil {
		attrs = append(attrs, "refs", c.refs)
	}
	if c.reason != "" {
		attrs = append(attrs, "reason", c.reason)
	}
	p.cfg.Audit.Info("git call", attrs...)
}

// refuse answers with a reason git shows as "remote: sandbox gateway: …".
func refuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	io.Copy(w, strings.NewReader("sandbox gateway: "+reason+"\n"))
}

// challenge asks for the task token: git then asks its credential helper.
func challenge(w http.ResponseWriter, reason string) {
	w.Header().Set("WWW-Authenticate", `Basic realm="sandbox gateway: the task token (MULTICA_TOKEN) is the password"`)
	refuse(w, http.StatusUnauthorized, reason)
}

// reject answers a push with receive-pack's own report: every ref refused
// with the reason.
func reject(w http.ResponseWriter, caps map[string]bool, updates []policy.RefUpdate, reason string) {
	var report bytes.Buffer
	report.Write(pkt("unpack ok\n"))
	for _, u := range updates {
		report.Write(pkt("ng " + u.Ref + " sandbox gateway: " + reason + "\n"))
	}
	report.WriteString("0000")
	body := report.Bytes()
	if size := sideBand(caps); size > 0 {
		var banded bytes.Buffer
		for len(body) > 0 {
			n := min(size, len(body))
			banded.Write(pkt("\x01" + string(body[:n])))
			body = body[n:]
		}
		banded.WriteString("0000")
		body = banded.Bytes()
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	io.Copy(w, bytes.NewReader(body))
}

// sideBand is the data size of one side-band packet the client takes, or 0
// when it asked for no side band.
func sideBand(caps map[string]bool) int {
	switch {
	case caps["side-band-64k"]:
		return maxPkt - 5
	case caps["side-band"]:
		return 1000 - 5
	}
	return 0
}

// pkt frames s as a pkt-line.
func pkt(s string) []byte { return []byte(fmt.Sprintf("%04x%s", len(s)+4, s)) }

// maxPkt is the largest pkt-line, its 4-byte length included.
const maxPkt = 65520

// maxCommandBytes bounds the command list of one push.
const maxCommandBytes = 1 << 20

// commands is the command list at the start of a receive-pack request, and
// the push options after it.
type commands struct {
	raw     []byte // the bytes read, to forward unchanged
	updates []policy.RefUpdate
	caps    map[string]bool
	options []string
}

// readCommands reads pkt-lines up to the flush that ends the command list:
//
//	*shallow (old SP new SP ref NUL caps) *(old SP new SP ref) flush
//
// then, when the client announced push-options, the options up to the next
// flush. A signed push (push-cert) is refused. A lone flush is git's probe
// before a large push: no updates.
func readCommands(r io.Reader) (commands, error) {
	c := commands{caps: map[string]bool{}}
	for {
		line, err := c.readPkt(r)
		if err != nil {
			return c, err
		}
		if line == nil {
			break
		}
		s := strings.TrimSuffix(string(line), "\n")
		if strings.HasPrefix(s, "shallow ") && len(c.updates) == 0 {
			continue
		}
		if len(c.updates) == 0 {
			var capList string
			s, capList, _ = strings.Cut(s, "\x00")
			for _, cp := range strings.Fields(capList) {
				name, _, _ := strings.Cut(cp, "=")
				c.caps[name] = true
			}
		}
		if strings.HasPrefix(s, "push-cert") {
			return c, errors.New("signed pushes are not supported")
		}
		f := strings.Split(s, " ")
		if len(f) != 3 || !isOID(f[0]) || !isOID(f[1]) || !strings.HasPrefix(f[2], "refs/") {
			return c, fmt.Errorf("a malformed command %q", s)
		}
		c.updates = append(c.updates, policy.RefUpdate{Ref: f[2], Delete: strings.Trim(f[1], "0") == ""})
	}
	for c.caps["push-options"] {
		line, err := c.readPkt(r)
		if err != nil || line == nil {
			return c, err
		}
		c.options = append(c.options, strings.TrimSuffix(string(line), "\n"))
	}
	return c, nil
}

// readPkt reads one pkt-line, keeping its bytes in c.raw, and returns its
// data: nil for a flush.
func (c *commands) readPkt(r io.Reader) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, fmt.Errorf("a pkt-line length: %w", err)
	}
	c.raw = append(c.raw, head[:]...)
	n, err := strconv.ParseUint(string(head[:]), 16, 16)
	if err != nil {
		return nil, fmt.Errorf("a pkt-line length %q", head[:])
	}
	if n == 0 {
		return nil, nil
	}
	if n <= 4 || n > maxPkt || len(c.raw)+int(n) > maxCommandBytes {
		return nil, fmt.Errorf("a pkt-line of length %d", n)
	}
	line := make([]byte, n-4)
	if _, err := io.ReadFull(r, line); err != nil {
		return nil, fmt.Errorf("a pkt-line: %w", err)
	}
	c.raw = append(c.raw, line...)
	return line, nil
}

// isOID: a SHA-1 or SHA-256 object name in hex.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, ch := range s {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			return false
		}
	}
	return true
}

// recorder keeps the status of the response. Unwrap lets the reverse proxy
// flush through it.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 && code >= 200 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
