package multica

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ClaimedTask is the part of a claimed task the manager reads: which task it
// is, where it comes from and who started it. Raw is the task as Multica
// handed it out, which the pod's daemon gets unchanged.
type ClaimedTask struct {
	ID             string `json:"id"`
	AgentID        string `json:"agent_id"`
	RuntimeID      string `json:"runtime_id"`
	WorkspaceID    string `json:"workspace_id"`
	IssueID        string `json:"issue_id"`
	ChatSessionID  string `json:"chat_session_id"`
	AutopilotRunID string `json:"autopilot_run_id"`
	InitiatorEmail string `json:"initiator_email"`
	Attribution    struct {
		Originator *struct {
			ID string `json:"id"`
		} `json:"originator"`
	} `json:"attribution"`

	Raw json.RawMessage `json:"-"`
}

// ParseClaimed reads a task a claim returned. A task without an ID cannot be
// placed or reported on; the server reclaims it once it is not started.
func ParseClaimed(raw json.RawMessage) (ClaimedTask, error) {
	var t ClaimedTask
	if err := json.Unmarshal(raw, &t); err != nil {
		return ClaimedTask{}, err
	}
	if t.ID == "" {
		return ClaimedTask{}, errors.New("claimed task has no ID")
	}
	t.Raw = raw
	return t, nil
}

// Person is the user ID of the human who authorized the task
// (attribution.originator.id). Empty when no human did, as for autopilot
// runs.
func (t ClaimedTask) Person() string {
	if o := t.Attribution.Originator; o != nil {
		return strings.ToLower(strings.TrimSpace(o.ID))
	}
	return ""
}

// Email is the email of the human the task runs on behalf of, for the audit
// trail. Empty means the task has no human initiator (schedules,
// agent-triggered tasks).
func (t ClaimedTask) Email() string {
	return strings.ToLower(strings.TrimSpace(t.InitiatorEmail))
}

// PendingTask is a task on a runtime's pending list.
type PendingTask struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Priority  int    `json:"priority"`
	CreatedAt string `json:"created_at"`
}

// Created is when the task was created, zero when the server's time cannot
// be read.
func (t PendingTask) Created() time.Time {
	created, _ := time.Parse(time.RFC3339Nano, t.CreatedAt)
	return created
}

// TerminalTaskStatus lists the task states the stock daemon treats as over.
func TerminalTaskStatus(status string) bool {
	switch status {
	case "completed", "failed", "cancelled":
		return true
	}
	return false
}

// StartAction reports whether a pod's task report says the daemon started the
// task.
func StartAction(action string) bool { return action == "start" }

// TerminalAction reports whether a pod's task report ends the task: a result,
// or the acknowledgement that it stopped after a cancellation (the stock daemon
// sends only cancel-ack, never complete or fail, for a task cancelled or ended
// by the server while it ran).
func TerminalAction(action string) bool {
	return action == "complete" || action == "fail" || action == "cancel-ack"
}

// pluginTicketField is the claim field the stock daemon presents as the
// bearer of its plugin MCP credential and plugin hook calls.
const pluginTicketField = "remote_mcp_daemon_token"

// WithPodPluginTicket returns the task as the pod's daemon is handed it, with
// podTicket as its remote_mcp_daemon_token when the task has plugin MCP
// connections or plugin hook tools, else without the field. Multica puts a
// daemon token for the whole workspace there, which the pod must not hold; the
// daemon presents what the field holds as the bearer of its plugin calls, so
// they reach the manager as the pod's own and are relayed like any report on
// the task. Every other field is kept as it came; a payload that is not a JSON
// object is returned as it is.
func WithPodPluginTicket(task json.RawMessage, podTicket string) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(task, &fields) != nil || fields == nil {
		return task
	}
	_, had := fields[pluginTicketField]
	switch {
	case hasEntries(fields["remote_mcp_connections"]) || hasEntries(fields["plugin_hook_tools"]):
		fields[pluginTicketField], _ = json.Marshal(podTicket)
	case had:
		delete(fields, pluginTicketField)
	default:
		return task
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if enc.Encode(fields) != nil {
		return task
	}
	return bytes.TrimRight(out.Bytes(), "\n")
}

// hasEntries reports whether raw holds anything: a value other than null, an
// empty array or an empty object. A shape the daemon may read differently
// still gets the ticket rather than losing its plugin calls.
func hasEntries(raw json.RawMessage) bool {
	switch string(bytes.Join(bytes.Fields(raw), nil)) {
	case "", "null", "[]", "{}":
		return false
	}
	return true
}
