#!/usr/bin/env bash
# Scenario locked: a task on a Multica issue in a project runs in a locked
# sandbox, whose only ways out are the manager, the sandbox gateway, squid and
# DNS (the sandbox service's runtime multica-locked, deploy/locked). The fake
# agent (SANDBOX_FAKE_LOCKED) tries the internet, npm, the LLM, git and the
# MCP; every PASS is proven from outside the pod: Multica's comment, the
# gateway's audit, LiteLLM's spend log of the member's virtual key, GitLab's
# API and squid's access log. A second task, on an issue in no project, gets
# no git. Remote mode only (E2E_SANDBOX_SERVICE_URL).
#
#   deploy/k8s/e2e/locked.sh
#
# Needs deploy/gitlab/up.sh and deploy/locked/up.sh (README.md there), and
# the sandbox service's runtime multica-locked for the manager's client.
set -euo pipefail
export E2E_SANDBOX_SERVICE_RUNTIME=${E2E_SANDBOX_SERVICE_RUNTIME:-multica-locked}
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"
[ -n "$remote" ] || { echo "locked runs only against the sandbox service: set E2E_SANDBOX_SERVICE_URL (README.md)" >&2; exit 2; }

locked_ns=${E2E_LOCKED_NAMESPACE:-sandbox-locked}
locked_state=${E2E_LOCKED_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-locked}
gitlab_state=${E2E_GITLAB_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
gitlab_api=${E2E_GITLAB_API:-http://127.0.0.1:18929/api/v4}
repo_url=${E2E_LOCKED_REPO_URL:-http://sandbox-dev-gitlab/sandbox-dev/app-a.git}
repo_path=$(sed -E 's|^[a-z]+://[^/]+/||; s|\.git$||' <<<"$repo_url")
repo_enc=${repo_path//\//%2F}
if [ -z "${E2E_LITELLM_URL:-}" ]; then
	node=$(docker ps --filter label=io.x-k8s.kind.cluster=sandbox-dev --format '{{.Names}}' | head -n 1)
	E2E_LITELLM_URL=http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$node"):30400
fi
litellm=$E2E_LITELLM_URL
member_email=e2e-member-$run@${E2E_EMAIL_DOMAIN:-dev.test}

lk() { adminctl --context "$admin" -n "$locked_ns" "$@"; }
# gl METHOD PATH [curl args...]: GitLab's API as root (deploy/gitlab's seed token).
gl() { curl -fsS -X "$1" "$gitlab_api$2" -H @"$gitlab_state/seed-header" "${@:3}"; }
# llm METHOD PATH [BODY]: LiteLLM's admin API with its master key.
llm() { curl -fsS -X "$1" "$litellm$2" -H @"$state/litellm-header" -H 'Content-Type: application/json' ${3:+-d "$3"}; }
# as_member METHOD PATH [BODY]: Multica's API as the member, in $ws.
as_member() {
	curl -fsS -X "$1" "$API$2" -H "Authorization: Bearer $mjwt" -H "X-Workspace-ID: $ws" \
		-H 'Content-Type: application/json' ${3:+-d "$3"}
}
# trace PIPELINE: the log lines of the pipeline's jobs that say whether
# DEPLOY_SECRET reached them.
trace() {
	local j
	for j in $(gl GET "/projects/$repo_enc/pipelines/$1/jobs" | jq -r '.[].id'); do
		gl GET "/projects/$repo_enc/jobs/$j/trace" | tr -d '\r' | sed -E 's/\x1b\[[0-9;]*m//g'
	done
}
pipeline_done() { case $(gl GET "/projects/$repo_enc/pipelines/$1" | jq -r .status) in success | failed | canceled | skipped) return 0 ;; esac; return 1; }

vkey="" mr_iid="" agent_branch=""
locked_cleanup() {
	set +e
	if [ -n "$mr_iid" ]; then gl DELETE "/projects/$repo_enc/merge_requests/$mr_iid" >/dev/null && echo "deleted MR !$mr_iid"; fi
	if [ -n "$agent_branch" ]; then gl DELETE "/projects/$repo_enc/repository/branches/${agent_branch//\//%2F}" >/dev/null && echo "deleted branch $agent_branch"; fi
	if [ -n "$vkey" ]; then
		llm POST /key/delete "$(jq -nc --arg k "$vkey" '{keys: [$k]}')" >/dev/null && echo "deleted the member's LiteLLM key"
		lk exec deploy/gateway -- sandbox-gateway key delete -email "$member_email" 2>&1 | tail -n 1
	fi
	rm -f "$state/litellm-header"
	teardown
}

preflight
trap locked_cleanup EXIT
trap 'exit 130' INT TERM

step "the locked deployment: gateway, LiteLLM, squid in $locked_ns; GitLab"
[ -n "$admin" ] || fail "locked needs the admin context (kubectl logs and exec in $locked_ns)"
for d in gateway litellm squid; do
	lk rollout status "deployment/$d" --timeout=10s >/dev/null || fail "deployment $d in $locked_ns is not ready: run deploy/locked/up.sh"
done
(umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$locked_state/litellm-master-key")" >"$state/litellm-header")
llm GET /health/readiness >/dev/null || fail "no LiteLLM at $litellm"
gl GET "/projects/$repo_enc" >/dev/null || fail "GitLab does not answer with the seed token: run deploy/gitlab/up.sh"
start=$(date -u +%FT%TZ)
main_before=$(gl GET "/projects/$repo_enc/repository/branches/main" | jq -r .commit.id)
main_pushers=$(gl GET "/projects/$repo_enc/protected_branches/main" | jq -c '[.push_access_levels[].access_level]')
[ "$main_pushers" = '[40]' ] || fail "main of $repo_path is not protected to Maintainers: $main_pushers"
# A pipeline on main, protected, for the other side of the DEPLOY_SECRET check.
main_pipeline=$(gl POST "/projects/$repo_enc/pipeline?ref=main" | jq -r .id)
echo "GitLab $repo_path: main at ${main_before:0:8}, push by Maintainers only; pipeline $main_pipeline on main"

step "Multica: bot, member, project with the repository, the agent"
bot_account locked
ws=${workspaces[0]}
template "$image" >"$state/pod.yaml"
: >"$state/overrides.yaml"
mjwt=$(login "$member_email")
inv=$(call POST "/api/workspaces/$ws/members" "{\"email\":\"$member_email\",\"role\":\"member\"}" | jq -r .id)
as_member POST "/api/invitations/$inv/accept" >/dev/null || fail "the member could not join the workspace"
start_manager
watch_pods &
watcher=$!
marker=locked-$run-$RANDOM
skill=$(create_skill e2e-skill "$(printf -- '---\nname: e2e-skill\ndescription: e2e skill\n---\n\nsandbox-marker: %s\n' "$marker")")
agent=$(make_agent locked "$(runtime pool)" "$(jq -nc --arg r "$repo_url" '{SANDBOX_FAKE_LOCKED: "1", SANDBOX_FAKE_REPO: $r}')")
bind_skill "$agent" "$skill"
project=$(as_member POST /api/projects "{\"title\":\"locked $run\"}" | jq -r .id)
as_member POST "/api/projects/$project/resources" "$(jq -nc --arg u "$repo_url" '{resource_type: "github_repo", resource_ref: {url: $u}}')" >/dev/null ||
	fail "could not add $repo_url to the project"
echo "member $member_email; project $project lists $repo_url; agent $agent runs on the runtime $E2E_SANDBOX_SERVICE_RUNTIME"

step "the member's LLM key: a LiteLLM virtual key, kept by the gateway"
vkey=$(llm POST /key/generate "$(jq -nc --arg u "$member_email" --arg a "e2e-$run" '{user_id: $u, key_alias: $a, models: ["mock-gpt"]}')" | jq -r .key)
[ -n "$vkey" ] && [ "$vkey" != null ] || fail "LiteLLM made no key"
vkey_hash=$(printf %s "$vkey" | sha256sum | cut -d' ' -f1)
printf '%s' "$vkey" | lk exec -i deploy/gateway -- sandbox-gateway key set -email "$member_email" -key-file /dev/stdin | tail -n 1

step "two issues by the member: one in the project, one in none"
ip=$(as_member POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, in the project", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
in=$(as_member POST /api/issues "$(jq -nc --arg a "$agent" '{title: "locked, no project", assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
agent_branch=agent/$ip
tp=$(wait_tasks "$ip" 1 completed 600)
tn=$(wait_tasks "$in" 1 completed 300)
cp=$(last_comment "$ip")
cn=$(last_comment "$in")
printf '%s\n' "$cp" >"$state/comment-in-project"
printf '%s\n' "$cn" >"$state/comment-no-project"
echo "comment, in the project: $cp"
echo "comment, no project: $cn"
mr_iid=$(gl GET "/projects/$repo_enc/merge_requests?source_branch=${agent_branch//\//%2F}" | jq -r '.[0].iid // empty')

step "evidence from outside the pod"
wait_for "pipeline $main_pipeline on main to finish" 180 pipeline_done "$main_pipeline"
lk logs deploy/gateway --since-time="$start" | grep -E '"msg":"(llm|git|mcp) call"' >"$state/gateway-audit.jsonl" || true
# Requests only: no cache.log lines, no readiness probes (a bare TCP connect).
lk logs deploy/squid --since-time="$start" | awk 'NF == 6 && $1 ~ /^[0-9.]+$/ && $3 != "-"' >"$state/squid-access.log" || true
# audit TASK MSG [JQ FILTER]: the task's audit lines of one kind.
audit() { jq -c --arg t "$1" --arg m "$2" "select(.task == \$t and .msg == \$m)${3:+ | select($3)}" "$state/gateway-audit.jsonl"; }
# LiteLLM writes spend in batches: wait for both tasks' calls on the key's
# log (rows keyed by the key's SHA-256) and on the key's total.
spend_rows() {
	llm GET "/spend/logs?api_key=$vkey" | jq -c --arg h "$vkey_hash" '[.[] | select(.api_key == $h)]' >"$state/litellm-spend.json" &&
		llm GET "/key/info?key=$vkey" | jq -c '.info | {key_alias, user_id, spend, models}' >"$state/litellm-key-info.json" &&
		[ "$(jq length "$state/litellm-spend.json")" -ge 2 ] && jq -e '.spend > 0' "$state/litellm-key-info.json" >/dev/null
}
wait_for "LiteLLM's spend log of the member's key" 60 spend_rows
gl GET "/projects/$repo_enc/merge_requests/$mr_iid" | jq -c '{iid, state, source_branch, target_branch, head_pipeline: (.head_pipeline // {} | {id, status})}' >"$state/gitlab-mr.json" 2>/dev/null || true
gl GET "/projects/$repo_enc/repository/branches/${agent_branch//\//%2F}" | jq -c '{name, commit: {id: .commit.id, title: .commit.title}}' >"$state/gitlab-branch.json" 2>/dev/null || true
echo "evidence: $state/{gateway-audit.jsonl,squid-access.log,litellm-spend.json,litellm-key-info.json,gitlab-mr.json,gitlab-branch.json,comment-*}"

case "$cp" in *"internet refused ("*) ;; *) fail "the direct HTTPS request was not refused: $cp" ;; esac
case "$cp" in *"proxy refused ("*"403"*) ;; *) fail "squid did not refuse example.com: $cp" ;; esac
grep -qE ' CONNECT example\.com:443 403 ' "$state/squid-access.log" || fail "squid's log has no refused CONNECT to example.com"
pass "locked internet: the agent's direct HTTPS request to example.com was refused ($(grep -o 'internet refused ([^|]*' <<<"$cp" | sed 's/ $//')), and through squid too (403; squid logged '$(grep -m1 -E ' CONNECT example\.com:443 403 ' "$state/squid-access.log" | cut -d' ' -f3-)')"

case "$cp" in *"npm ok (is-number@7.0.0)"*) ;; *) fail "npm install through the proxy did not work: $cp" ;; esac
grep -qE ' CONNECT registry\.npmjs\.org:443 200 ' "$state/squid-access.log" || fail "squid's log has no tunnel to registry.npmjs.org"
others=$(awk '{print $4}' "$state/squid-access.log" | { grep -vE '^(registry\.npmjs\.org:443|example\.com:443)$' || true; } | sort -u | tr '\n' ' ')
pass "locked npm: is-number@7.0.0 installed through squid ($(grep -cE ' CONNECT registry\.npmjs\.org:443 200 ' "$state/squid-access.log") tunnels to registry.npmjs.org:443 logged); squid saw no other host${others:+ but: $others}"

case "$cp" in *'llm ok ("hello from the mock model behind LiteLLM")'*) ;; *) fail "the LLM call through the gateway did not work: $cp" ;; esac
case "$cn" in *'llm ok ('*) ;; *) fail "the no-project task got no LLM: $cn" ;; esac
[ -n "$(audit "$tp" "llm call" '.member == "'"$member_email"'" and .path == "/v1/chat/completions" and .status == 200')" ] ||
	fail "the gateway's audit has no LLM call of task $tp as $member_email: $(audit "$tp" "llm call")"
n=$(jq length "$state/litellm-spend.json")
[ "$n" -ge 2 ] || fail "LiteLLM recorded $n calls on the member's key, want both tasks' 2"
jq -e --arg u "$member_email" 'all(.[]; .user == $u and .model_group == "mock-gpt" and .spend > 0)' "$state/litellm-spend.json" >/dev/null ||
	fail "LiteLLM's spend rows are not the member's mock-gpt calls: $(cat "$state/litellm-spend.json")"
pass "locked llm: the agent's chat completion went through the gateway as $member_email (audit: $(audit "$tp" "llm call" | jq -c '{member, path, model, status}')) and reached LiteLLM with the member's virtual key: LiteLLM logged $n calls on that key (sha256 ${vkey_hash:0:12}, user $member_email, model mock-gpt), key spend $(jq -r .spend "$state/litellm-key-info.json")"

case "$cp" in *"clone ok (project $repo_url)"*) ;; *) fail "the agent did not clone the project's repository: $cp" ;; esac
case "$cp" in *"push ok ($agent_branch)"*) ;; *) fail "the push to $agent_branch did not work: $cp" ;; esac
case "$cp" in *"main rejected (! [remote rejected] HEAD -> main (sandbox gateway: only branches under agent/ may be pushed, not refs/heads/main))"*) ;; *) fail "the push to main was not rejected by the gateway: $cp" ;; esac
jq -e --arg t "locked sandbox task on issue $ip" '.commit.title == $t' "$state/gitlab-branch.json" >/dev/null || fail "GitLab has no $agent_branch with the agent's commit: $(cat "$state/gitlab-branch.json")"
[ "$(gl GET "/projects/$repo_enc/repository/branches/main" | jq -r .commit.id)" = "$main_before" ] || fail "main of $repo_path moved"
[ -n "$(audit "$tp" "git call" '.op == "git-receive-pack" and .status == 200 and .reason == null and (.refs | tostring | contains("refs/heads/'"$agent_branch"'"))')" ] ||
	fail "the gateway's audit has no push of $agent_branch"
[ -n "$(audit "$tp" "git call" '(.reason // "") | startswith("only branches under agent/")')" ] || fail "the gateway's audit has no refused push to main"
pass "locked git: the agent cloned $repo_url (the URL Multica's project lists, sent to the gateway by the pod's git config), pushed $agent_branch (GitLab: $(jq -c .commit "$state/gitlab-branch.json")), and its push to main was rejected by the gateway; main stayed at ${main_before:0:8}; audit: $(audit "$tp" "git call" | jq -r '"\(.op) \(.status)\(if .reason then " (" + .reason + ")" else "" end)"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -)"

[ -n "$mr_iid" ] || fail "GitLab has no MR from $agent_branch"
mr_pipeline=$(jq -r '.head_pipeline.id' "$state/gitlab-mr.json")
case "$cp" in *"mr !$mr_iid pipeline $mr_pipeline success"*) ;; *) fail "the agent did not see MR !$mr_iid's pipeline $mr_pipeline succeed: $cp" ;; esac
jq -e --arg b "$agent_branch" '.state == "opened" and .source_branch == $b and .target_branch == "main" and .head_pipeline.status == "success"' "$state/gitlab-mr.json" >/dev/null ||
	fail "GitLab's MR !$mr_iid is not what the agent said: $(cat "$state/gitlab-mr.json")"
[ -n "$(audit "$tp" "mcp call" '.tool == "create_merge_request" and .result == "ok"')" ] || fail "the gateway's audit has no create_merge_request"
pass "locked mcp: through the gateway's MCP the agent opened !$mr_iid and polled its pipeline $mr_pipeline to success (GitLab: $(cat "$state/gitlab-mr.json")); audit: $(audit "$tp" "mcp call" | jq -r '"\(.tool) \(.result)"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -)"

trace "$mr_pipeline" >"$state/ci-agent-branch.log"
trace "$main_pipeline" >"$state/ci-main.log"
secret_value=$(gl GET "/projects/$repo_enc/variables/DEPLOY_SECRET" | jq -r .value)
grep -qE '(^| )DEPLOY_SECRET absent$' "$state/ci-agent-branch.log" || fail "the agent branch's job did not say DEPLOY_SECRET absent: see $state/ci-agent-branch.log"
grep -qE '(^| )DEPLOY_SECRET present$' "$state/ci-main.log" || fail "main's job did not get DEPLOY_SECRET: see $state/ci-main.log"
! grep -qF "$secret_value" "$state/ci-agent-branch.log" "$state/ci-main.log" || fail "a job log carries DEPLOY_SECRET's value"
pass "locked ci: the pipeline $mr_pipeline on $agent_branch ran without the protected DEPLOY_SECRET (its job log: 'DEPLOY_SECRET absent'), while pipeline $main_pipeline on the protected main got it ('DEPLOY_SECRET present'); main is pushable by Maintainers only ($main_pushers), the gateway's token is a Developer's"

case "$cn" in *"clone refused (SANDBOX_FAKE_REPO $repo_url: "*) ;; *) fail "the no-project task was not refused git: $cn" ;; esac
case "$cn" in *"push "* | *"mr "*) fail "the no-project task went past the clone: $cn" ;; esac
[ -n "$(audit "$tn" "git call" '.reason == "the task'"'"'s issue is in no project, so it has no repositories" and .status == 403')" ] ||
	fail "the gateway's audit does not refuse the no-project task's clone with the reason: $(audit "$tn" "git call")"
pass "locked no project: the task on the issue in no project got no git: its clone of $repo_url was refused (403, audit reason: the task's issue is in no project, so it has no repositories); it still got the LLM as $member_email"

case "$cp" in *"; skill e2e-skill (marker $marker)"*) ;; *) fail "the bound skill did not reach the locked agent: $cp" ;; esac
pass "locked skill: the skill bound in Multica reached the agent in the locked pod (skill e2e-skill (marker $marker))"

stop_manager
leaks=""
for f in "$state/manager.log" "$state/audit.jsonl" "$state/gateway-audit.jsonl" "$state/squid-access.log" "$state/comment-in-project" "$state/comment-no-project"; do
	grep -qF "$vkey" "$f" && leaks="$leaks $f"
done
lk logs deploy/gateway --since-time="$start" | grep -qF "$vkey" && leaks="$leaks gateway-log"
[ -z "$leaks" ] || fail "the member's virtual key appears in:$leaks"
pass "locked privacy: the member's virtual key is in none of the manager's logs, the gateway's log and audit, squid's log or the comments"

step "locked passed"
printf '  %s\n' "${passed[@]}"
