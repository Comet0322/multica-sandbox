// Package policy decides what an agent may do through the gateway. It is a
// pure function over the facts about the agent's task: no database, no HTTP.
package policy

import (
	"fmt"
	"strings"
)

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

// Member is the person behind a task.
type Member struct {
	Email string
	// Name is the member's name in Multica.
	Name string
	// HasLLMKey: the gateway holds this member's LLM key.
	HasLLMKey bool
}

// Repo is a repository on the forge: the host name its URLs use (no port)
// and its project path, both lower case, as the forge's paths are
// case-insensitive. Make one with RepoOf.
type Repo struct {
	Host, Path string
}

// RepoOf names the repository at path on the host named hostname. The path
// may carry slashes around it and a ".git" suffix.
func RepoOf(hostname, path string) Repo {
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	return Repo{Host: strings.ToLower(hostname), Path: strings.ToLower(strings.Trim(path, "/"))}
}

func (r Repo) String() string { return r.Host + "/" + r.Path }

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
	// IssueKey is the issue's identifier in its workspace (ENG-12), and
	// WorkspaceSlug the workspace's slug: with them a person finds the
	// issue in Multica. Empty without an issue.
	IssueKey, WorkspaceSlug string
	// Repos lists the repositories of the issue's project.
	Repos []Repo
	// Member is nil when Multica names no member behind the task.
	Member *Member
	// Target is what the gateway learned of the repository the request
	// names; empty for an LLM call.
	Target Target
}

// Target is what the gateway learns, for each request, of the repository
// it names, from GitLab and its own settings (forge.Target). Nothing of it
// is cached.
type Target struct {
	// User is the GitLab user the member's email maps to by UserRule; ""
	// when none does.
	User string
	// UserRule says how an email maps to a GitLab user
	// (GATEWAY_GITLAB_USER_MATCH), for a denial's reason.
	UserRule string
	// Access is User's role on the repository, inherited ones included.
	Access Access
	// CIConfig: the repository holds the CI configuration of the agents'
	// projects (GATEWAY_GITLAB_CI_CONFIG_PROJECTS), which no agent may
	// change.
	CIConfig bool
}

// Access is a GitLab access level: a user's role on a project.
type Access int

// GitLab's access levels.
const (
	NoAccess   Access = 0
	Guest      Access = 10
	Planner    Access = 15
	Reporter   Access = 20
	Developer  Access = 30
	Maintainer Access = 40
	Owner      Access = 50
)

func (a Access) String() string {
	switch {
	case a >= Owner:
		return "Owner"
	case a >= Maintainer:
		return "Maintainer"
	case a >= Developer:
		return "Developer"
	case a >= Reporter:
		return "Reporter"
	case a >= Planner:
		return "Planner"
	case a >= Guest:
		return "Guest"
	}
	return "no"
}

// Kind is what a request asks the gateway for.
type Kind int

const (
	// LLM is a call to the LLM upstream.
	LLM Kind = iota + 1
	// RepoRead reads a repository: a clone or fetch, or one of its merge
	// requests or pipelines.
	RepoRead
	// Push changes the refs Updates lists in a repository.
	Push
	// OpenMergeRequest opens a merge request from Branch into the
	// repository's default branch.
	OpenMergeRequest
)

// RefUpdate is one ref a push changes.
type RefUpdate struct {
	// Ref is the full name, such as refs/heads/agent/x.
	Ref    string
	Delete bool
}

// AgentBranches is where an agent may push: the branches under agent/.
const AgentBranches = "refs/heads/agent/"

// Request is what an agent asks for.
type Request struct {
	Kind Kind
	// Repo is the repository, for every kind but LLM.
	Repo Repo
	// Updates lists the refs a Push changes. The advertisement before a
	// push, and git's probe before a large one, change none.
	Updates []RefUpdate
	// PushOptions are the options a Push sends the forge (git push -o),
	// such as GitLab's merge_request.create.
	PushOptions []string
	// Branch is the source branch of an OpenMergeRequest, without
	// refs/heads/.
	Branch string
}

// Decision is the answer to a request. A denial carries a reason a person
// can read.
type Decision struct {
	Allow  bool
	Reason string
}

// The reasons of the denials that do not depend on the request, and those
// that refuse every repository.
const (
	ReasonUnknownTask = "the token names no task"
	ReasonTaskEnded   = "the task has ended"
	ReasonNoMember    = "Multica names no member behind the task"
	ReasonNoIssue     = "the task is not on an issue, so it has no project's repositories"
	ReasonNoProject   = "the task's issue is in no project, so it has no repositories"
)

// A rule returns the reason it denies a request, or "".
type rule func(TaskFacts, Request) string

// identity is checked first for every request.
var identity = []rule{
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
}

// inTheProject: the repository is one the project of the task's issue
// lists.
func inTheProject(f TaskFacts, r Request) string {
	switch {
	case f.IssueID == "":
		return ReasonNoIssue
	case f.ProjectID == "":
		return ReasonNoProject
	}
	for _, repo := range f.Repos {
		if repo == r.Repo {
			return ""
		}
	}
	return fmt.Sprintf("%s is not a repository of the task's project", r.Repo)
}

// notCIConfig: the repository is not one that holds the projects' CI
// configuration.
func notCIConfig(f TaskFacts, r Request) string {
	if f.Target.CIConfig {
		return fmt.Sprintf("%s holds the projects' CI configuration, which no agent may change", r.Repo)
	}
	return ""
}

// atLeast: the member's GitLab user has at least role want on the
// repository; what names the request in the reason.
func atLeast(want Access, what string) rule {
	return func(f TaskFacts, r Request) string {
		t := f.Target
		if t.User == "" {
			return fmt.Sprintf("no GitLab user matches %s (%s), so %s of %s is refused", f.Member.Email, t.UserRule, what, r.Repo)
		}
		if t.Access < want {
			return fmt.Sprintf("%s (GitLab user %s) has %s access to %s; %s needs %s or higher", f.Member.Email, t.User, t.Access, r.Repo, what, want)
		}
		return ""
	}
}

// byKind holds each kind's rules, checked after identity.
var byKind = map[Kind][]rule{
	LLM: {func(f TaskFacts, _ Request) string {
		if !f.Member.HasLLMKey {
			return fmt.Sprintf("the gateway holds no LLM key for %s", f.Member.Email)
		}
		return ""
	}},
	RepoRead: {inTheProject, atLeast(Reporter, "a read")},
	Push: {inTheProject, notCIConfig, atLeast(Developer, "a push"), func(_ TaskFacts, r Request) string {
		for _, u := range r.Updates {
			if !strings.HasPrefix(u.Ref, AgentBranches) {
				return fmt.Sprintf("only branches under agent/ may be pushed, not %s", u.Ref)
			}
			if u.Delete {
				return fmt.Sprintf("deleting %s is refused", u.Ref)
			}
		}
		return ""
	}, func(_ TaskFacts, r Request) string {
		// The forge acts on them as the gateway's user: GitLab's
		// merge_request.* would open a merge request into any branch and
		// merge it, ci.* would steer the pipeline. Merge requests go through
		// the MCP.
		if len(r.PushOptions) > 0 {
			return fmt.Sprintf("push options (git push -o) are refused: %q", r.PushOptions[0])
		}
		return ""
	}},
	OpenMergeRequest: {inTheProject, notCIConfig, atLeast(Developer, "a merge request"), func(_ TaskFacts, r Request) string {
		if !strings.HasPrefix("refs/heads/"+r.Branch, AgentBranches) {
			return fmt.Sprintf("a merge request's source branch must be under agent/, not %q", r.Branch)
		}
		return ""
	}},
}

// Decide answers req for the task f describes: the first rule that gives a
// reason denies.
func Decide(f TaskFacts, req Request) Decision {
	kindRules, ok := byKind[req.Kind]
	if !ok {
		kindRules = []rule{func(TaskFacts, Request) string { return fmt.Sprintf("unknown request kind %d", req.Kind) }}
	}
	for _, rules := range [][]rule{identity, kindRules} {
		for _, rule := range rules {
			if reason := rule(f, req); reason != "" {
				return Decision{Reason: reason}
			}
		}
	}
	return Decision{Allow: true}
}
