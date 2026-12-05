// Package policy decides what an agent may do through the gateway. It is a
// pure function over the facts about the agent's task: no database, no HTTP.
package policy

import "fmt"

// TaskState is what the gateway knows of the task a token names.
type TaskState int

const (
	// TaskUnknown: the token names no task (absent, malformed, or revoked).
	TaskUnknown TaskState = iota
	// TaskLive: the task is dispatched or running and its token unexpired.
	TaskLive
	// TaskEnded: the task finished, failed or was cancelled, or its token
	// expired.
	TaskEnded
)

// Provider is an LLM provider the gateway forwards to.
type Provider string

const (
	Anthropic Provider = "anthropic"
	OpenAI    Provider = "openai"
)

// Providers lists every provider the gateway knows.
var Providers = []Provider{Anthropic, OpenAI}

// Member is the person behind a task.
type Member struct {
	Email string
	// LLMKeys lists the providers the gateway holds a key of this member's
	// for.
	LLMKeys []Provider
}

func (m *Member) hasKey(p Provider) bool {
	for _, k := range m.LLMKeys {
		if k == p {
			return true
		}
	}
	return false
}

// TaskFacts is what the gateway knows of the task behind a request. With
// State TaskUnknown every other field is empty.
type TaskFacts struct {
	State       TaskState
	TaskID      string
	WorkspaceID string
	// IssueID and ProjectID are empty when the task has no issue, or its
	// issue no project.
	IssueID   string
	ProjectID string
	// Member is nil when Multica names no member behind the task.
	Member *Member
}

// Kind is what a request asks the gateway for.
type Kind int

const (
	// LLM is a call to an LLM provider's API.
	LLM Kind = iota + 1
)

// Request is what an agent asks for.
type Request struct {
	Kind Kind
	// Provider is the LLM provider, for Kind LLM.
	Provider Provider
}

// Decision is the answer to a request. A denial carries a reason a person
// can read.
type Decision struct {
	Allow  bool
	Reason string
}

// The reasons of the denials that do not depend on the request.
const (
	ReasonUnknownTask = "the token names no task"
	ReasonTaskEnded   = "the task has ended"
	ReasonNoMember    = "Multica names no member behind the task"
)

// rules are checked in order; the first that returns a reason denies.
var rules = []func(TaskFacts, Request) string{
	func(f TaskFacts, _ Request) string {
		if f.State == TaskUnknown {
			return ReasonUnknownTask
		}
		return ""
	},
	func(f TaskFacts, _ Request) string {
		if f.State != TaskLive {
			return ReasonTaskEnded
		}
		return ""
	},
	func(f TaskFacts, _ Request) string {
		if f.Member == nil {
			return ReasonNoMember
		}
		return ""
	},
	func(f TaskFacts, r Request) string {
		if r.Kind != LLM {
			return fmt.Sprintf("unknown request kind %d", r.Kind)
		}
		if !f.Member.hasKey(r.Provider) {
			return fmt.Sprintf("the gateway holds no %s key for %s", r.Provider, f.Member.Email)
		}
		return ""
	},
}

// Decide answers req for the task f describes.
func Decide(f TaskFacts, req Request) Decision {
	for _, rule := range rules {
		if reason := rule(f, req); reason != "" {
			return Decision{Reason: reason}
		}
	}
	return Decision{Allow: true}
}
