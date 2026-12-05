package policy_test

import (
	"testing"

	"sandbox-gateway/policy"
)

func TestDecide(t *testing.T) {
	member := &policy.Member{Email: "ana@example.com", LLMKeys: []policy.Provider{policy.Anthropic}}
	live := policy.TaskFacts{State: policy.TaskLive, TaskID: "t1", WorkspaceID: "w1", Member: member}
	withIssue := live
	withIssue.IssueID, withIssue.ProjectID = "i1", "p1"
	ended := live
	ended.State = policy.TaskEnded
	noMember := live
	noMember.Member = nil
	anthropic := policy.Request{Kind: policy.LLM, Provider: policy.Anthropic}
	openai := policy.Request{Kind: policy.LLM, Provider: policy.OpenAI}

	for name, tc := range map[string]struct {
		facts  policy.TaskFacts
		req    policy.Request
		allow  bool
		reason string
	}{
		"live task, member with a key":           {live, anthropic, true, ""},
		"live task on an issue in a project":     {withIssue, anthropic, true, ""},
		"unknown token":                          {policy.TaskFacts{}, anthropic, false, policy.ReasonUnknownTask},
		"ended task":                             {ended, anthropic, false, policy.ReasonTaskEnded},
		"ended task without a member":            {policy.TaskFacts{State: policy.TaskEnded}, anthropic, false, policy.ReasonTaskEnded},
		"no member found":                        {noMember, anthropic, false, policy.ReasonNoMember},
		"member without a key for that provider": {live, openai, false, "the gateway holds no openai key for ana@example.com"},
		"member without any key":                 {policy.TaskFacts{State: policy.TaskLive, Member: &policy.Member{Email: "bo@example.com"}}, anthropic, false, "the gateway holds no anthropic key for bo@example.com"},
		"a request of no kind":                   {live, policy.Request{}, false, "unknown request kind 0"},
	} {
		t.Run(name, func(t *testing.T) {
			got := policy.Decide(tc.facts, tc.req)
			if got.Allow != tc.allow || got.Reason != tc.reason {
				t.Errorf("Decide = %+v, want allow %v reason %q", got, tc.allow, tc.reason)
			}
		})
	}
}
