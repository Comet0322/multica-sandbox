package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The driver's files in the state directory. load.sh writes jwt (0600),
// workspaces.json and pids; the driver writes the rest.
const (
	fileRun        = "run.json"
	fileArrivals   = "arrivals.jsonl"
	fileSamples    = "samples.jsonl"
	fileTasks      = "multica-tasks.jsonl"
	fileIssues     = "issues.jsonl"
	fileT0         = "t0"
	fileJoined     = "workspaces-joined"
	fileAgents     = "agents"
	fileWorkspaces = "workspaces.json"
	filePids       = "pids"
)

// RunInfo is what the driver records about the run.
type RunInfo struct {
	Profile string `json:"profile"`
	Mode    string `json:"mode"`
	Run     string `json:"run"`
	// T0 is the run's start, Unix seconds; offsets count from it.
	T0  float64 `json:"t0"`
	End float64 `json:"end"`
	// Workspaces maps each workspace's name to its ID in Multica.
	Workspaces map[string]string `json:"workspaces"`
	Drained    bool              `json:"drained"`
	DrainNote  string            `json:"drain_note,omitempty"`
}

// ArrivalLog is one arrival as sent: its plan, when it was sent and how
// Multica answered.
type ArrivalLog struct {
	Arrival
	// Sent is when the request was sent, Unix seconds; Lag how late that was
	// against the plan.
	Sent  float64 `json:"sent"`
	Lag   float64 `json:"lag"`
	LatMS float64 `json:"lat_ms"`
	ID    string  `json:"id,omitempty"`
	Err   string  `json:"err,omitempty"`
}

// Sample is one reading of the leader's inventory, the managers' processes
// and the simulated pods.
type Sample struct {
	T     float64            `json:"t"`
	OK    bool               `json:"ok"`
	LatMS float64            `json:"lat_ms"`
	Max   int                `json:"max"`
	Live  int                `json:"live"`
	Warm  int                `json:"warm"`
	Start int                `json:"starting"`
	Run   int                `json:"running"`
	Held  int                `json:"held"`
	Idle  int                `json:"idle"`
	WS    map[string]WSample `json:"ws,omitempty"`
	// Timings are the leader's dispatch timings (cumulative since it
	// started).
	Timings *Timings        `json:"timings,omitempty"`
	Procs   map[string]Proc `json:"procs,omitempty"`
	SimLive *int            `json:"sim_live,omitempty"`
}

// WSample is one workspace in a sample.
type WSample struct {
	Occ    int `json:"occ"`
	Run    int `json:"run"`
	Held   int `json:"held"`
	Idle   int `json:"idle"`
	Queued int `json:"queued"`
	Target int `json:"target"`
	GEff   int `json:"geff"`
	Leased int `json:"leased"`
}

// Timing and Timings mirror the inventory's timings.
type Timing struct {
	Count        int64   `json:"count"`
	SecondsTotal float64 `json:"seconds_total"`
	SecondsMax   float64 `json:"seconds_max"`
}

type Timings struct {
	DispatchTick Timing `json:"dispatch_tick"`
	PendingRead  Timing `json:"pending_read"`
	Claim        Timing `json:"claim"`
	RecordWrite  Timing `json:"record_write"`
}

// Proc is a manager process: CPU seconds so far and resident memory.
type Proc struct {
	PID    int     `json:"pid"`
	CPU    float64 `json:"cpu_s"`
	RSSMiB float64 `json:"rss_mib"`
}

// MulticaTask is a task run as Multica reports it after the run.
type MulticaTask struct {
	ID          string  `json:"id"`
	Issue       string  `json:"issue"`
	WS          string  `json:"ws"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"created_at"`
	Dispatched  *string `json:"dispatched_at"`
	StartedAt   *string `json:"started_at"`
	CompletedAt *string `json:"completed_at"`
	Attempt     int     `json:"attempt"`
	Error       *string `json:"error"`
}

// IssueLog is an issue after the run: its priority and, on real pods, how
// many runs the fake agent commented.
type IssueLog struct {
	ID       string `json:"id"`
	WS       string `json:"ws"`
	Priority string `json:"priority"`
	Comments int    `json:"agent_comments"`
}

type driver struct {
	p      *Profile
	state  string
	api    string
	admin  string
	sim    string
	run    string
	jwt    string
	http   *http.Client
	t0     time.Time
	ws     map[string]Workspace
	wsMu   sync.Mutex
	ids    map[string]string // workspace name -> ID
	names  map[string]string // ID -> name
	agents map[string]string // workspace name -> agent ID
	// issues are the created issues' IDs by issue number; ready is closed
	// once the issue's create returned.
	issueMu sync.Mutex
	issues  map[int]*issueRef

	sampleMu sync.Mutex
	last     Sample
}

type issueRef struct {
	id    string
	ws    string
	pri   string
	ready chan struct{}
}

func drive(args []string) error {
	fs := newFlags("drive")
	profile := fs.String("profile", "", "profile file")
	state := fs.String("state", "", "the run's state directory")
	api := fs.String("api", "http://127.0.0.1:18080", "Multica backend")
	admin := fs.String("admin", "http://127.0.0.1:8797", "the manager's admin API (through the Service's stand-in)")
	sim := fs.String("simpods", "", "simpods' address, for its pod count (simulated mode)")
	run := fs.String("run", "", "the run's name (slugs are e2e-RUN-NAME)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p, err := LoadProfile(*profile)
	if err != nil {
		return err
	}
	jwt, err := os.ReadFile(filepath.Join(*state, "jwt"))
	if err != nil {
		return fmt.Errorf("the bot's session: %w", err)
	}
	var initial map[string]string
	if err := readJSON(filepath.Join(*state, fileWorkspaces), &initial); err != nil {
		return err
	}
	d := &driver{p: p, state: *state, api: strings.TrimRight(*api, "/"), admin: strings.TrimRight(*admin, "/"),
		sim: *sim, run: *run, jwt: strings.TrimSpace(string(jwt)), http: &http.Client{Timeout: 30 * time.Second},
		ws: map[string]Workspace{}, ids: map[string]string{}, names: map[string]string{}, agents: map[string]string{},
		issues: map[int]*issueRef{}}
	for _, w := range p.Expanded() {
		d.ws[w.Name] = w
	}
	for name, id := range initial {
		d.ids[name], d.names[id] = id, name
	}
	return d.drive()
}

func (d *driver) drive() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	samples, err := os.Create(filepath.Join(d.state, fileSamples))
	if err != nil {
		return err
	}
	defer samples.Close()
	sampled := make(chan struct{})
	go func() { defer close(sampled); d.sampleLoop(ctx, samples) }()

	log.Printf("agents in %d workspaces", len(d.ids))
	for _, w := range d.p.Expanded() {
		if w.JoinStep < 0 {
			if err := d.setupWorkspace(ctx, w); err != nil {
				return err
			}
		}
	}
	d.t0 = time.Now().Add(time.Second).Truncate(time.Second)
	if err := os.WriteFile(filepath.Join(d.state, fileT0), []byte(strconv.FormatInt(d.t0.Unix(), 10)), 0o600); err != nil {
		return err
	}
	plan := Schedule(d.p)
	log.Printf("run starts at %s: %d arrivals planned over %.0fs", d.t0.Format(time.TimeOnly), len(plan), d.p.LastArrival())

	go d.joinLoop(ctx)
	arrivals, err := os.Create(filepath.Join(d.state, fileArrivals))
	if err != nil {
		return err
	}
	d.sendAll(ctx, plan, arrivals)
	arrivals.Close()

	info := RunInfo{Profile: d.p.Name, Mode: d.p.Mode, Run: d.run, T0: float64(d.t0.Unix())}
	info.Drained, info.DrainNote = d.drain(ctx, plan)
	log.Printf("drain: %v %s", info.Drained, info.DrainNote)
	if err := d.fetchTasks(ctx); err != nil {
		return err
	}
	cancel()
	<-sampled
	info.End = float64(time.Now().UnixMicro()) / 1e6
	d.wsMu.Lock()
	info.Workspaces = d.ids
	d.wsMu.Unlock()
	return writeJSON(filepath.Join(d.state, fileRun), info)
}

// call sends one request to Multica as the bot, in workspace ws.
func (d *driver) call(ctx context.Context, method, path, ws string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.api+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+d.jwt)
	req.Header.Set("Content-Type", "application/json")
	if ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// setupWorkspace waits for the manager's pool runtime in the workspace and
// creates its agent, recorded for the teardown.
func (d *driver) setupWorkspace(ctx context.Context, w Workspace) error {
	d.wsMu.Lock()
	id := d.ids[w.Name]
	d.wsMu.Unlock()
	var rt string
	for deadline := time.Now().Add(2 * time.Minute); rt == ""; {
		var list []struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
			DaemonID string `json:"daemon_id"`
		}
		if err := d.call(ctx, http.MethodGet, "/api/runtimes", id, nil, &list); err == nil {
			for _, r := range list {
				if r.Provider == "claude" && !strings.HasSuffix(r.DaemonID, "-clean") {
					rt = r.ID
				}
			}
		}
		if rt != "" {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no runtime of the manager's in workspace %s after 2 minutes", w.Name)
		}
		time.Sleep(time.Second)
	}
	env := map[string]string{
		"SIMPODS_DURATION":   w.Task.Spec(),
		"SIMPODS_FAIL_RATE":  strconv.FormatFloat(w.FailRate, 'f', -1, 64),
		"SANDBOX_FAKE_SLEEP": strconv.Itoa(int(math.Round(w.Task.Median()))),
	}
	var agent struct {
		ID string `json:"id"`
	}
	err := d.call(ctx, http.MethodPost, "/api/agents", id, map[string]any{
		"name": "load-" + w.Name + "-" + d.run, "runtime_id": rt, "visibility": "workspace",
		"max_concurrent_tasks": d.p.Pods.AgentConcurrency, "custom_env": env,
	}, &agent)
	if err != nil {
		return fmt.Errorf("agent in %s: %w", w.Name, err)
	}
	if err := appendLine(filepath.Join(d.state, fileAgents), id+" "+agent.ID); err != nil {
		return err
	}
	d.wsMu.Lock()
	d.agents[w.Name] = agent.ID
	d.wsMu.Unlock()
	return nil
}

// joinLoop creates the workspaces that join by step, half a minute before
// their step, so that each has its runtime and agent when its arrivals
// begin.
func (d *driver) joinLoop(ctx context.Context) {
	for _, w := range d.p.Expanded() {
		if w.JoinStep < 0 {
			continue
		}
		at := d.t0.Add(time.Duration((d.p.StepStart(w.JoinStep) - 30) * float64(time.Second)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(at)):
		}
		var created struct {
			ID string `json:"id"`
		}
		slug := "e2e-" + d.run + "-" + w.Name
		if err := d.call(ctx, http.MethodPost, "/api/workspaces", "", map[string]string{"name": "e2e " + d.run + " " + w.Name, "slug": slug}, &created); err != nil {
			log.Printf("join %s: %v", w.Name, err)
			continue
		}
		_ = appendLine(filepath.Join(d.state, fileJoined), created.ID)
		d.wsMu.Lock()
		d.ids[w.Name], d.names[created.ID] = created.ID, w.Name
		d.wsMu.Unlock()
		go func() {
			if err := d.setupWorkspace(ctx, w); err != nil {
				log.Printf("join %s: %v", w.Name, err)
			}
		}()
	}
}

// sendAll sends each arrival at its time, each in its own goroutine so a
// slow answer delays no other, and logs it.
func (d *driver) sendAll(ctx context.Context, plan []Arrival, out io.Writer) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	enc := json.NewEncoder(out)
	for _, a := range plan {
		if a.FollowUp == 0 {
			d.issueMu.Lock()
			d.issues[a.Issue] = &issueRef{ws: a.WS, pri: a.Priority, ready: make(chan struct{})}
			d.issueMu.Unlock()
		}
	}
	for _, a := range plan {
		at := d.t0.Add(time.Duration(a.At * float64(time.Second)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(at)):
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := d.send(ctx, a, at)
			mu.Lock()
			_ = enc.Encode(l)
			mu.Unlock()
		}()
	}
	wg.Wait()
}

func (d *driver) send(ctx context.Context, a Arrival, at time.Time) ArrivalLog {
	d.issueMu.Lock()
	ref := d.issues[a.Issue]
	d.issueMu.Unlock()
	l := ArrivalLog{Arrival: a}
	d.wsMu.Lock()
	ws, agent := d.ids[a.WS], d.agents[a.WS]
	d.wsMu.Unlock()
	if a.FollowUp > 0 {
		select {
		case <-ref.ready:
		case <-ctx.Done():
		}
	}
	if a.FollowUp == 0 {
		// Its follow-ups wait for this, whatever the outcome.
		defer close(ref.ready)
	}
	start := time.Now()
	l.Sent, l.Lag = unix(start), start.Sub(at).Seconds()
	var err error
	switch {
	case agent == "":
		err = fmt.Errorf("workspace %s has no agent yet", a.WS)
	case a.FollowUp == 0:
		var issue struct {
			ID string `json:"id"`
		}
		err = d.call(ctx, http.MethodPost, "/api/issues", ws, map[string]string{
			"title": fmt.Sprintf("load %s #%d", a.WS, a.Issue), "assignee_type": "agent", "assignee_id": agent,
			"priority": a.Priority,
		}, &issue)
		ref.id = issue.ID
		l.ID = issue.ID
	case ref.id == "":
		err = fmt.Errorf("issue %d was not created", a.Issue)
	default:
		l.ID = ref.id
		err = d.call(ctx, http.MethodPost, "/api/issues/"+ref.id+"/comments", ws,
			map[string]string{"content": fmt.Sprintf("load follow-up %d", a.FollowUp)}, nil)
	}
	l.LatMS = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		l.Err = err.Error()
	}
	return l
}

// drain waits after the last arrival until nothing is queued or leased for
// ten seconds, at most the profile's drain time.
func (d *driver) drain(ctx context.Context, plan []Arrival) (bool, string) {
	deadline := time.Now().Add(d.p.Drain.D())
	quiet := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, "interrupted"
		case <-time.After(time.Second):
		}
		d.sampleMu.Lock()
		s := d.last
		d.sampleMu.Unlock()
		busy := !s.OK || s.Run > 0
		for _, w := range s.WS {
			busy = busy || w.Queued > 0 || w.Leased > 0
		}
		if busy {
			quiet = 0
			continue
		}
		if quiet++; quiet >= 10 {
			return true, ""
		}
	}
	return false, fmt.Sprintf("tasks still queued or running %s after the last arrival", d.p.Drain.D())
}

// fetchTasks reads every issue's task runs from Multica (and, on real pods,
// the fake agent's comments), waiting a minute at most for the last to end.
func (d *driver) fetchTasks(ctx context.Context) error {
	d.issueMu.Lock()
	refs := make([]*issueRef, 0, len(d.issues))
	for _, r := range d.issues {
		if r.id != "" {
			refs = append(refs, r)
		}
	}
	d.issueMu.Unlock()
	type result struct {
		tasks []MulticaTask
		issue IssueLog
	}
	fetch := func(r *issueRef) (result, bool) {
		d.wsMu.Lock()
		ws := d.ids[r.ws]
		d.wsMu.Unlock()
		var runs []MulticaTask
		if err := d.call(ctx, http.MethodGet, "/api/issues/"+r.id+"/task-runs", ws, nil, &runs); err != nil {
			return result{}, false
		}
		done := true
		for i := range runs {
			runs[i].Issue, runs[i].WS = r.id, r.ws
			switch runs[i].Status {
			case "completed", "failed", "cancelled":
			default:
				done = false
			}
		}
		res := result{tasks: runs, issue: IssueLog{ID: r.id, WS: r.ws, Priority: r.pri}}
		if d.p.Mode == "real" {
			var comments []struct {
				Content string `json:"content"`
			}
			if d.call(ctx, http.MethodGet, "/api/issues/"+r.id+"/comments", ws, nil, &comments) == nil {
				for _, c := range comments {
					if strings.HasPrefix(c.Content, "sandbox-fake: agent ran") {
						res.issue.Comments++
					}
				}
			}
		}
		return res, done && len(runs) > 0
	}
	results := make([]result, len(refs))
	pending := make([]int, len(refs))
	for i := range refs {
		pending[i] = i
	}
	for try := 0; len(pending) > 0 && try < 12; try++ {
		if try > 0 {
			time.Sleep(5 * time.Second)
		}
		var next []int
		var mu sync.Mutex
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for _, i := range pending {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				res, done := fetch(refs[i])
				mu.Lock()
				defer mu.Unlock()
				results[i] = res
				if !done {
					next = append(next, i)
				}
			}()
		}
		wg.Wait()
		pending = next
	}
	tf, err := os.Create(filepath.Join(d.state, fileTasks))
	if err != nil {
		return err
	}
	defer tf.Close()
	inf, err := os.Create(filepath.Join(d.state, fileIssues))
	if err != nil {
		return err
	}
	defer inf.Close()
	te, ie := json.NewEncoder(tf), json.NewEncoder(inf)
	for i, res := range results {
		if res.issue.ID == "" {
			res.issue = IssueLog{ID: refs[i].id, WS: refs[i].ws, Priority: refs[i].pri}
		}
		_ = ie.Encode(res.issue)
		for _, t := range res.tasks {
			_ = te.Encode(t)
		}
	}
	return nil
}

// sampleLoop reads the inventory every sample interval until ctx ends.
func (d *driver) sampleLoop(ctx context.Context, out io.Writer) {
	enc := json.NewEncoder(out)
	t := time.NewTicker(d.p.Sample.D())
	defer t.Stop()
	for {
		s := d.sample(ctx)
		d.sampleMu.Lock()
		d.last = s
		d.sampleMu.Unlock()
		_ = enc.Encode(s)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type inventory struct {
	MaxPods    int `json:"max_pods"`
	LivePods   int `json:"live_pods"`
	Warm       int `json:"warm"`
	Starting   int `json:"starting"`
	Running    int `json:"running"`
	Held       int `json:"held"`
	Idle       int `json:"idle"`
	Workspaces []struct {
		ID       string `json:"workspace_id"`
		Leased   int    `json:"leased"`
		GEff     int    `json:"guarantee_in_effect"`
		Occupied int    `json:"occupied_pods"`
		Holding  int    `json:"holding_pods"`
		IdlePods int    `json:"idle_pods"`
		Target   int    `json:"target_pods"`
		Queued   int    `json:"queued"`
	} `json:"workspaces"`
	Pods []struct {
		Phase       string `json:"phase"`
		WorkspaceID string `json:"workspace_id"`
	} `json:"pods"`
	Timings *Timings `json:"timings"`
}

func (d *driver) sample(ctx context.Context) Sample {
	start := time.Now()
	s := Sample{T: unix(start)}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var inv inventory
	req, _ := http.NewRequestWithContext(rctx, http.MethodGet, d.admin+"/v1/inventory", nil)
	if resp, err := d.http.Do(req); err == nil {
		if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&inv) == nil {
			s.OK = true
		}
		resp.Body.Close()
	}
	s.LatMS = float64(time.Since(start).Microseconds()) / 1000
	if s.OK {
		s.Max, s.Live, s.Warm, s.Start, s.Run, s.Held, s.Idle = inv.MaxPods, inv.LivePods, inv.Warm, inv.Starting, inv.Running, inv.Held, inv.Idle
		s.Timings = inv.Timings
		s.WS = map[string]WSample{}
		running := map[string]int{}
		for _, p := range inv.Pods {
			if p.Phase == "running" {
				running[p.WorkspaceID]++
			}
		}
		d.wsMu.Lock()
		for _, w := range inv.Workspaces {
			name := d.names[w.ID]
			if name == "" {
				continue
			}
			s.WS[name] = WSample{Occ: w.Occupied, Run: running[w.ID], Held: w.Holding, Idle: w.IdlePods,
				Queued: w.Queued, Target: w.Target, GEff: w.GEff, Leased: w.Leased}
		}
		d.wsMu.Unlock()
	}
	s.Procs = readProcs(filepath.Join(d.state, filePids))
	if d.sim != "" {
		var st struct {
			Live int `json:"live"`
		}
		req, _ := http.NewRequestWithContext(rctx, http.MethodGet, d.sim+"/stats", nil)
		if resp, err := d.http.Do(req); err == nil {
			if json.NewDecoder(resp.Body).Decode(&st) == nil {
				s.SimLive = &st.Live
			}
			resp.Body.Close()
		}
	}
	return s
}

// readProcs reads the CPU time and resident memory of each process the pids
// file names ("NAME PID" lines).
func readProcs(path string) map[string]Proc {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	out := map[string]Proc{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, pidS, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		pid, err := strconv.Atoi(pidS)
		if !ok || err != nil {
			continue
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		// Fields after the command's closing parenthesis: utime and stime
		// are the 12th and 13th, in clock ticks (100 a second on Linux).
		_, rest, _ := strings.Cut(string(stat), ") ")
		fields := strings.Fields(rest)
		if len(fields) < 13 {
			continue
		}
		ut, _ := strconv.ParseFloat(fields[11], 64)
		st, _ := strconv.ParseFloat(fields[12], 64)
		p := Proc{PID: pid, CPU: (ut + st) / 100}
		if status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
			for _, line := range strings.Split(string(status), "\n") {
				if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
					kb, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 64)
					p.RSSMiB = kb / 1024
				}
			}
		}
		out[name] = p
	}
	return out
}

func unix(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, line)
	return err
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}
