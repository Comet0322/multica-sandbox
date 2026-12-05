package policy_test

import (
	"testing"

	"sandbox-gateway/policy"
)

func TestDecide(t *testing.T) {
	member := &policy.Member{Email: "ana@example.com", HasLLMKey: true}
	live := policy.TaskFacts{State: policy.TaskLive, TaskID: "t1", WorkspaceID: "w1", Member: member}
	repoA := policy.RepoOf("gitlab.example", "group/app-a")
	repoB := policy.RepoOf("gitlab.example", "group/app-b")
	withIssue := live
	withIssue.IssueID, withIssue.ProjectID = "i1", "p1"
	inProject := withIssue
	inProject.Repos = []policy.Repo{repoA}
	issueNoProject := live
	issueNoProject.IssueID = "i2"
	ended := inProject
	ended.State = policy.TaskEnded
	noMember := inProject
	noMember.Member = nil
	llm := policy.Request{Kind: policy.LLM}
	read := func(r policy.Repo) policy.Request { return policy.Request{Kind: policy.RepoRead, Repo: r} }
	push := func(r policy.Repo, u ...policy.RefUpdate) policy.Request {
		return policy.Request{Kind: policy.Push, Repo: r, Updates: u}
	}
	mr := func(r policy.Repo, branch string) policy.Request {
		return policy.Request{Kind: policy.OpenMergeRequest, Repo: r, Branch: branch}
	}
	agentX := policy.RefUpdate{Ref: "refs/heads/agent/x"}
	ciConfig := inProject
	ciConfig.Target.CIConfig = true
	ciConfigReason := "gitlab.example/group/app-a holds the projects' CI configuration, which no agent may change"
	notInProject := "gitlab.example/group/app-b is not a repository of the task's project"

	for name, tc := range map[string]struct {
		facts  policy.TaskFacts
		req    policy.Request
		allow  bool
		reason string
	}{
		// Identity, for every kind of request.
		"live task, member with a key":       {live, llm, true, ""},
		"live task on an issue in a project": {withIssue, llm, true, ""},
		"unknown token":                      {policy.TaskFacts{}, llm, false, policy.ReasonUnknownTask},
		"unknown token, git":                 {policy.TaskFacts{}, read(repoA), false, policy.ReasonUnknownTask},
		"ended task":                         {ended, llm, false, policy.ReasonTaskEnded},
		"ended task, git":                    {ended, read(repoA), false, policy.ReasonTaskEnded},
		"ended task without a member":        {policy.TaskFacts{State: policy.TaskEnded}, llm, false, policy.ReasonTaskEnded},
		"no member found":                    {noMember, llm, false, policy.ReasonNoMember},
		"no member found, git":               {noMember, read(repoA), false, policy.ReasonNoMember},
		"a request of no kind":               {live, policy.Request{}, false, "unknown request kind 0"},

		// LLM.
		"member without a key": {policy.TaskFacts{State: policy.TaskLive, Member: &policy.Member{Email: "bo@example.com"}}, llm, false, "the gateway holds no LLM key for bo@example.com"},

		// Reading a repository: only one the issue's project lists.
		"clone a repo of the project":              {inProject, read(repoA), true, ""},
		"clone a repo outside the project":         {inProject, read(repoB), false, notInProject},
		"clone with no issue (chat, autopilot)":    {live, read(repoA), false, policy.ReasonNoIssue},
		"clone, issue in no project":               {issueNoProject, read(repoA), false, policy.ReasonNoProject},
		"clone, project lists no repo":             {withIssue, read(repoA), false, "gitlab.example/group/app-a is not a repository of the task's project"},
		"clone the project's path on another host": {inProject, read(policy.RepoOf("github.com", "group/app-a")), false, "github.com/group/app-a is not a repository of the task's project"},
		"git needs no LLM key":                     {func() policy.TaskFacts { f := inProject; f.Member = &policy.Member{Email: "bo@example.com"}; return f }(), read(repoA), true, ""},

		// Pushing: the same repo rule, and every ref a branch under agent/.
		"push an agent branch":               {inProject, push(repoA, agentX), true, ""},
		"push two agent branches":            {inProject, push(repoA, agentX, policy.RefUpdate{Ref: "refs/heads/agent/y/z"}), true, ""},
		"advertisement before a push":        {inProject, push(repoA), true, ""},
		"push to main":                       {inProject, push(repoA, policy.RefUpdate{Ref: "refs/heads/main"}), false, "only branches under agent/ may be pushed, not refs/heads/main"},
		"push agent/x and main":              {inProject, push(repoA, agentX, policy.RefUpdate{Ref: "refs/heads/main"}), false, "only branches under agent/ may be pushed, not refs/heads/main"},
		"push a branch named agent":          {inProject, push(repoA, policy.RefUpdate{Ref: "refs/heads/agent"}), false, "only branches under agent/ may be pushed, not refs/heads/agent"},
		"push a branch agentx":               {inProject, push(repoA, policy.RefUpdate{Ref: "refs/heads/agentx/y"}), false, "only branches under agent/ may be pushed, not refs/heads/agentx/y"},
		"push a tag":                         {inProject, push(repoA, policy.RefUpdate{Ref: "refs/tags/agent/v1"}), false, "only branches under agent/ may be pushed, not refs/tags/agent/v1"},
		"push another ref namespace":         {inProject, push(repoA, policy.RefUpdate{Ref: "refs/merge-requests/1/head"}), false, "only branches under agent/ may be pushed, not refs/merge-requests/1/head"},
		"delete an agent branch":             {inProject, push(repoA, policy.RefUpdate{Ref: "refs/heads/agent/x", Delete: true}), false, "deleting refs/heads/agent/x is refused"},
		"delete main":                        {inProject, push(repoA, policy.RefUpdate{Ref: "refs/heads/main", Delete: true}), false, "only branches under agent/ may be pushed, not refs/heads/main"},
		"push to a repo outside the project": {inProject, push(repoB, agentX), false, notInProject},
		"push with no issue":                 {live, push(repoA, agentX), false, policy.ReasonNoIssue},
		"push, issue in no project":          {issueNoProject, push(repoA, agentX), false, policy.ReasonNoProject},
		"push from an ended task":            {ended, push(repoA, agentX), false, policy.ReasonTaskEnded},

		// The project that holds the CI configuration: read, never changed.
		"clone the CI config project":           {ciConfig, read(repoA), true, ""},
		"push an agent branch to it":            {ciConfig, push(repoA, agentX), false, ciConfigReason},
		"advertisement before a push to it":     {ciConfig, push(repoA), false, ciConfigReason},
		"open an MR in it":                      {ciConfig, mr(repoA, "agent/x"), false, ciConfigReason},
		"a repo outside the project, CI or not": {ciConfig, push(repoB, agentX), false, notInProject},

		// Merge requests: the same repo rule, from an agent branch.
		"open an MR from an agent branch": {inProject, mr(repoA, "agent/x"), true, ""},
		"open an MR from main":            {inProject, mr(repoA, "main"), false, `a merge request's source branch must be under agent/, not "main"`},
		"open an MR from a branch agentx": {inProject, mr(repoA, "agentx"), false, `a merge request's source branch must be under agent/, not "agentx"`},
		"open an MR on a repo outside":    {inProject, mr(repoB, "agent/x"), false, notInProject},
		"open an MR with no project":      {issueNoProject, mr(repoA, "agent/x"), false, policy.ReasonNoProject},
		"read an MR or pipeline outside":  {inProject, read(repoB), false, notInProject},
	} {
		t.Run(name, func(t *testing.T) {
			got := policy.Decide(tc.facts, tc.req)
			if got.Allow != tc.allow || got.Reason != tc.reason {
				t.Errorf("Decide = %+v, want allow %v reason %q", got, tc.allow, tc.reason)
			}
		})
	}
}

func TestRepoOf(t *testing.T) {
	want := policy.Repo{Host: "gitlab.example", Path: "group/sub/app"}
	for _, path := range []string{"group/sub/app", "/group/sub/app.git", "Group/Sub/App.git/", "group/sub/app/"} {
		if got := policy.RepoOf("GitLab.Example", path); got != want {
			t.Errorf("RepoOf(%q) = %+v, want %+v", path, got, want)
		}
	}
}
