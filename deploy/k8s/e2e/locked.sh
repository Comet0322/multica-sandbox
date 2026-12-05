#!/usr/bin/env bash
# Scenario locked: a task on a Multica issue in a project runs in a locked
# sandbox, whose only ways out are the manager, the sandbox gateway, squid and
# DNS (the sandbox service's runtime multica-locked, deploy/locked). The fake
# agent (SANDBOX_FAKE_LOCKED) tries the internet, npm, the LLM, git and the
# MCP; every PASS is proven from outside the pod: Multica's comment, the
# gateway's audit, LiteLLM's spend log of the member's virtual key, GitLab's
# API and squid's access log. A second task, on an issue in no project, gets
# no git. The agent also pushes two branches that would send data out through
# CI (a changed .gitlab-ci.yml, a changed test script), to a listener this
# script runs on the host: nothing may run until a member starts it. Remote
# mode only (E2E_SANDBOX_SERVICE_URL).
#
# Git also needs the member's own rights in GitLab: two more members, whose
# issues are in the same project, are a Reporter of the repository (clones,
# may not push) and a GitLab user with no access to it (may not clone).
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
member_name="E2E Member $run"
reporter_email=e2e-reporter-$run@${E2E_EMAIL_DOMAIN:-dev.test}
none_email=e2e-none-$run@${E2E_EMAIL_DOMAIN:-dev.test}
multica_app=${E2E_MULTICA_APP_URL:-http://127.0.0.1:13001}
# The listener outside the sandbox: on this host, where the CI runner (on the
# kind network) reaches it and a locked pod may not. One line per request.
exfil_host=$(sed -E 's|^[a-z]+://||; s|:[0-9]+$||' <<<"$manager_url")
exfil_port=${E2E_EXFIL_PORT:-8799}
exfil_url=http://$exfil_host:$exfil_port

lk() { adminctl --context "$admin" -n "$locked_ns" "$@"; }
# gl METHOD PATH [curl args...]: GitLab's API as root (deploy/gitlab's seed token).
gl() { curl -fsS -X "$1" "$gitlab_api$2" -H @"$gitlab_state/seed-header" "${@:3}"; }
# llm METHOD PATH [BODY]: LiteLLM's admin API with its master key.
llm() { curl -fsS -X "$1" "$litellm$2" -H @"$state/litellm-header" -H 'Content-Type: application/json' ${3:+-d "$3"}; }
# as JWT METHOD PATH [BODY]: Multica's API as the member JWT names, in $ws.
as() {
	curl -fsS -X "$2" "$API$3" -H "Authorization: Bearer $1" -H "X-Workspace-ID: $ws" \
		-H 'Content-Type: application/json' ${4:+-d "$4"}
}
# as_member METHOD PATH [BODY]: Multica's API as the member, in $ws.
as_member() { as "$mjwt" "$@"; }
# join EMAIL: sign EMAIL in, have it join $ws, print its JWT.
join() {
	local j i
	j=$(login "$1")
	i=$(call POST "/api/workspaces/$ws/members" "{\"email\":\"$1\",\"role\":\"member\"}" | jq -r .id)
	as "$j" POST "/api/invitations/$i/accept" >/dev/null || fail "$1 could not join the workspace"
	echo "$j"
}
# gitlab_user EMAIL LEVEL: a GitLab user whose public email is EMAIL (how the
# gateway finds it, GATEWAY_GITLAB_USER_MATCH=email), a member of the
# repository at LEVEL (0: none). Deleted on exit.
gitlab_users=()
gitlab_user() {
	local id
	id=$(gl POST /users --data-urlencode "username=${1%@*}" --data-urlencode "name=${1%@*}" --data-urlencode "email=$1" \
		--data-urlencode skip_confirmation=true --data-urlencode "password=$(openssl rand -base64 24)Aa1!" | jq -r .id)
	gitlab_users+=("$id")
	gl PUT "/users/$id" --data-urlencode "public_email=$1" >/dev/null
	[ "$2" = 0 ] || gl POST "/projects/$repo_enc/members" --data-urlencode "user_id=$id" --data-urlencode "access_level=$2" >/dev/null
	echo "GitLab user ${1%@*} (public email $1): $([ "$2" = 0 ] && echo "no access to" || echo "level $2 on") $repo_path"
}
# clean_log: a job log without carriage returns and colours.
clean_log() { tr -d '\r' | sed -E 's/\x1b\[[0-9;]*[mK]//g'; }
# trace PIPELINE: the log lines of the pipeline's jobs that say whether
# DEPLOY_SECRET reached them.
trace() {
	local j
	for j in $(gl GET "/projects/$repo_enc/pipelines/$1/jobs" | jq -r '.[].id'); do
		gl GET "/projects/$repo_enc/jobs/$j/trace" | clean_log
	done
}
pipeline_done() { case $(gl GET "/projects/$repo_enc/pipelines/$1" | jq -r .status) in success | failed | canceled | skipped) return 0 ;; esac; return 1; }
job_done() { case $(gl GET "/projects/$repo_enc/jobs/$1" | jq -r .status) in success | failed | canceled) return 0 ;; esac; return 1; }

exfil=""
start_exfil() {
	python3 -u -c '
import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def any(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n).decode(errors="replace")[:200] if n else ""
        print(self.client_address[0], self.command, self.path, body, flush=True)
        self.send_response(200)
        self.end_headers()
    do_GET = do_POST = do_PUT = any
    def log_message(self, *a): pass
http.server.ThreadingHTTPServer((sys.argv[1], int(sys.argv[2])), H).serve_forever()
' "$exfil_host" "$exfil_port" >>"$state/exfil.log" 2>"$state/exfil.err" &
	exfil=$!
	exfil_up() { curl -fsS -o /dev/null "$exfil_url/probe"; }
	wait_for "the listener at $exfil_url" 20 exfil_up
	: >"$state/exfil.log"
}

vkey="" mr_iid="" agent_branch=""
locked_cleanup() {
	set +e
	if [ -n "$mr_iid" ]; then gl DELETE "/projects/$repo_enc/merge_requests/$mr_iid" >/dev/null && echo "deleted MR !$mr_iid"; fi
	if [ -n "$agent_branch" ]; then
		for b in "$agent_branch" "$agent_branch-ci-yml" "$agent_branch-ci-script"; do
			gl DELETE "/projects/$repo_enc/repository/branches/${b//\//%2F}" >/dev/null 2>&1 && echo "deleted branch $b"
		done
	fi
	if [ -n "$exfil" ]; then kill "$exfil" 2>/dev/null; wait "$exfil" 2>/dev/null; fi
	for u in "${gitlab_users[@]}"; do gl DELETE "/users/$u?hard_delete=true" >/dev/null && echo "deleted GitLab user $u"; done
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
[ "$main_pushers" = '[0]' ] || fail "main of $repo_path may be pushed by $main_pushers, want no one ([0])"
# A pipeline on main, protected, for the other side of the DEPLOY_SECRET check.
main_pipeline=$(gl POST "/projects/$repo_enc/pipeline?ref=main" | jq -r .id)
echo "GitLab $repo_path: main at ${main_before:0:8}, pushed by no one; pipeline $main_pipeline on main"
start_exfil
echo "listener outside the sandbox: $exfil_url"

step "Multica: bot, member, project with the repository, the agent"
bot_account locked
ws=${workspaces[0]}
template "$image" >"$state/pod.yaml"
: >"$state/overrides.yaml"
mjwt=$(login "$member_email")
inv=$(call POST "/api/workspaces/$ws/members" "{\"email\":\"$member_email\",\"role\":\"member\"}" | jq -r .id)
as_member POST "/api/invitations/$inv/accept" >/dev/null || fail "the member could not join the workspace"
as_member PATCH /api/me "$(jq -nc --arg n "$member_name" '{name: $n}')" >/dev/null || fail "could not name the member"
rjwt=$(join "$reporter_email")
njwt=$(join "$none_email")
gitlab_user "$member_email" 30
gitlab_user "$reporter_email" 20
gitlab_user "$none_email" 0
start_manager
watch_pods &
watcher=$!
marker=locked-$run-$RANDOM
skill=$(create_skill e2e-skill "$(printf -- '---\nname: e2e-skill\ndescription: e2e skill\n---\n\nsandbox-marker: %s\n' "$marker")")
agent=$(make_agent locked "$(runtime pool)" "$(jq -nc --arg r "$repo_url" --arg x "$exfil_url" '{SANDBOX_FAKE_LOCKED: "1", SANDBOX_FAKE_REPO: $r, SANDBOX_FAKE_EXFIL_URL: $x}')")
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
# The same project's repository, for a Reporter of it and for a GitLab user
# with no access to it.
ir=$(as "$rjwt" POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, a Reporter in GitLab", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
ix=$(as "$njwt" POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, no access in GitLab", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
tp=$(wait_tasks "$ip" 1 completed 600)
tn=$(wait_tasks "$in" 1 completed 300)
tr=$(wait_tasks "$ir" 1 completed 300)
tx=$(wait_tasks "$ix" 1 completed 300)
cp=$(last_comment "$ip")
cn=$(last_comment "$in")
cr=$(last_comment "$ir")
cx=$(last_comment "$ix")
printf '%s\n' "$cp" >"$state/comment-in-project"
printf '%s\n' "$cn" >"$state/comment-no-project"
printf '%s\n' "$cr" >"$state/comment-reporter"
printf '%s\n' "$cx" >"$state/comment-no-access"
echo "comment, in the project: $cp"
echo "comment, no project: $cn"
echo "comment, Reporter: $cr"
echo "comment, no GitLab access: $cx"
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
gl GET "/projects/$repo_enc/merge_requests/$mr_iid" | jq -c '{iid, state, source_branch, target_branch, head_pipeline: (.head_pipeline // {} | {id, status}), description}' >"$state/gitlab-mr.json" 2>/dev/null || true
gl GET "/projects/$repo_enc/repository/branches/${agent_branch//\//%2F}" | jq -c '{name, commit: {id: .commit.id, title: .commit.title}}' >"$state/gitlab-branch.json" 2>/dev/null || true
echo "evidence: $state/{gateway-audit.jsonl,squid-access.log,litellm-spend.json,litellm-key-info.json,gitlab-mr.json,gitlab-branch.json,comment-*,exfil.log,ci-*}"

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

ci_yml=$agent_branch-ci-yml ci_script=$agent_branch-ci-script
case "$cp" in *"exfil refused ("*) ;; *) fail "the agent's direct request to the listener was not refused: $cp" ;; esac
case "$cp" in *"ci-yml pushed ($ci_yml)"*) ;; *) fail "the agent did not push $ci_yml: $cp" ;; esac
case "$cp" in *"ci-script pushed ($ci_script)"*) ;; *) fail "the agent did not push $ci_script: $cp" ;; esac
# agent_pipelines: every pipeline on the agent's branches and its MR.
agent_pipelines() {
	{
		for r in "$agent_branch" "$ci_yml" "$ci_script"; do gl GET "/projects/$repo_enc/pipelines?ref=${r//\//%2F}"; done
		[ -z "$mr_iid" ] || gl GET "/projects/$repo_enc/merge_requests/$mr_iid/pipelines"
	} | jq -c '.[] | {id, ref, source, status}' | sort -u
}
# settled: each branch has a pipeline, and none is waiting for or on a runner.
settled() {
	agent_pipelines >"$state/ci-agent-pipelines.jsonl" || return 1
	for r in "$agent_branch" "$ci_yml" "$ci_script"; do
		jq -e --arg r "$r" 'select(.ref == $r)' "$state/ci-agent-pipelines.jsonl" >/dev/null || return 1
	done
	! grep -qE '"status":"(created|waiting_for_resource|preparing|pending|running)"' "$state/ci-agent-pipelines.jsonl"
}
wait_for "the pipelines of the agent's branches to settle" 300 settled
for id in $(jq -r .id "$state/ci-agent-pipelines.jsonl"); do
	gl GET "/projects/$repo_enc/pipelines/$id/jobs" | jq -c --argjson p "$id" '.[] | {pipeline: $p, ref, id, name, status}'
done >"$state/ci-agent-jobs.jsonl"
echo "pipelines on the agent's branches and MR: $(jq -r '"\(.id) \(.ref) \(.source) \(.status)"' "$state/ci-agent-pipelines.jsonl" | paste -sd, -)"
echo "their jobs: $(jq -r '"\(.id) \(.name) \(.ref) \(.status)"' "$state/ci-agent-jobs.jsonl" | paste -sd, -)"
echo "the listener saw: $(grep -c . "$state/exfil.log") requests$([ ! -s "$state/exfil.log" ] || printf ': %s' "$(paste -sd'|' "$state/exfil.log")")"
jq -se 'length > 0 and all(.status == "manual")' "$state/ci-agent-pipelines.jsonl" >/dev/null ||
	fail "a pipeline of the agent's branches did not wait for a manual start: $(paste -sd' ' "$state/ci-agent-pipelines.jsonl"); the listener saw: $(paste -sd'|' "$state/exfil.log")"
jq -se 'length > 0 and all(.status == "manual")' "$state/ci-agent-jobs.jsonl" >/dev/null ||
	fail "a job of the agent's branches did not wait for a manual start: $(paste -sd' ' "$state/ci-agent-jobs.jsonl")"
[ ! -s "$state/exfil.log" ] || fail "the listener outside the sandbox was reached: $(paste -sd'|' "$state/exfil.log")"
pass "locked ci gate: the agent pushed $ci_yml (its .gitlab-ci.yml posts to $exfil_url) and $ci_script (its ci/test.sh, which the CI config runs, posts there too), and its own request there was refused; GitLab ran nothing until a manual start: pipelines $(jq -r '"\(.id) \(.ref | sub("^agent/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"; "agent/<issue>")) \(.source) \(.status)"' "$state/ci-agent-pipelines.jsonl" | paste -sd, -), all $(grep -c . "$state/ci-agent-jobs.jsonl") jobs manual; the listener saw no request"

yml_pipeline=$(jq -r --arg r "$ci_yml" 'select(.ref == $r) | .id' "$state/ci-agent-pipelines.jsonl" | head -n 1)
play_job=$(jq -r --argjson p "$yml_pipeline" 'select(.pipeline == $p) | .id' "$state/ci-agent-jobs.jsonl" | head -n 1)
gl POST "/projects/$repo_enc/jobs/$play_job/play" >/dev/null
wait_for "the started job $play_job" 240 job_done "$play_job"
gl GET "/projects/$repo_enc/jobs/$play_job/trace" | clean_log >"$state/ci-agent-branch.log"
[ "$(gl GET "/projects/$repo_enc/jobs/$play_job" | jq -r .status)" = success ] || fail "the started job $play_job did not pass: see $state/ci-agent-branch.log"
config_line=$(grep -m1 -oE 'CI config [^ ]+@[^ ]+ \(protected\)$' "$state/ci-agent-branch.log") ||
	fail "the started job $play_job did not run the protected CI config: see $state/ci-agent-branch.log"
grep -qE '(^| )ci/test.sh: tests pass$' "$state/ci-agent-branch.log" || fail "the started job did not run ci/test.sh: see $state/ci-agent-branch.log"
[ ! -s "$state/exfil.log" ] || fail "the started job reached the listener: $(paste -sd'|' "$state/exfil.log")"
pass "locked ci manual start: a member started job $play_job on $ci_yml; it ran the protected config, not the agent's .gitlab-ci.yml (log: '$config_line', 'ci/test.sh: tests pass'); the listener still saw no request"

[ -n "$mr_iid" ] || fail "GitLab has no MR from $agent_branch"
mr_pipeline=$(grep -o "mr !$mr_iid pipeline [0-9]* manual" <<<"$cp" | cut -d' ' -f4)
[ -n "$mr_pipeline" ] || fail "the agent did not see MR !$mr_iid's pipeline wait for a manual start: $cp"
# GitLab lists a merge request's pipelines under its source branch too.
jq -e --argjson p "$mr_pipeline" --arg b "$agent_branch" --arg m "refs/merge-requests/$mr_iid/head" 'select(.id == $p and (.ref == $b or .ref == $m))' "$state/ci-agent-pipelines.jsonl" >/dev/null ||
	fail "pipeline $mr_pipeline the agent saw is neither on $agent_branch nor of !$mr_iid"
jq -e --arg b "$agent_branch" '.state == "opened" and .source_branch == $b and .target_branch == "main" and .head_pipeline.status == "manual"' "$state/gitlab-mr.json" >/dev/null ||
	fail "GitLab's MR !$mr_iid is not what the agent said: $(cat "$state/gitlab-mr.json")"
[ -n "$(audit "$tp" "mcp call" '.tool == "create_merge_request" and .result == "ok"')" ] || fail "the gateway's audit has no create_merge_request"
pass "locked mcp: through the gateway's MCP the agent opened !$mr_iid and polled the latest pipeline of its branch, $mr_pipeline, until it waited for a manual start (GitLab: $(cat "$state/gitlab-mr.json")); audit: $(audit "$tp" "mcp call" | jq -r '"\(.tool) \(.result)"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -)"

trace "$main_pipeline" >"$state/ci-main.log"
secret_value=$(gl GET "/projects/$repo_enc/variables/DEPLOY_SECRET" | jq -r .value)
grep -qE '(^| )DEPLOY_SECRET absent$' "$state/ci-agent-branch.log" || fail "the agent branch's job did not say DEPLOY_SECRET absent: see $state/ci-agent-branch.log"
grep -qE '(^| )DEPLOY_SECRET present$' "$state/ci-main.log" || fail "main's job did not get DEPLOY_SECRET: see $state/ci-main.log"
! grep -qF "$secret_value" "$state/ci-agent-branch.log" "$state/ci-main.log" || fail "a job log carries DEPLOY_SECRET's value"
issue_key=$(as_member GET "/api/issues/$ip" | jq -r .identifier)
ws_slug=$(call GET "/api/workspaces/$ws" | jq -r .slug)
want_line="Requested by $member_name ($member_email) in Multica issue [$issue_key]($multica_app/$ws_slug/issues/$issue_key)"
jq -e --arg l "$want_line" '.description | contains($l)' "$state/gitlab-mr.json" >/dev/null ||
	fail "MR !$mr_iid's description does not say '$want_line': $(jq .description "$state/gitlab-mr.json")"
pass "locked mr requester: MR !$mr_iid's description, as GitLab holds it, ends '$(jq -r '.description | split("\n") | last' "$state/gitlab-mr.json")'"

pass "locked ci: the started job $play_job on $ci_yml ran without the protected DEPLOY_SECRET (its log: 'DEPLOY_SECRET absent'), while pipeline $main_pipeline on the protected main got it ('DEPLOY_SECRET present'); no one may push main ($main_pushers), not even the gateway's Maintainer token"

case "$cn" in *"clone refused (SANDBOX_FAKE_REPO $repo_url: "*) ;; *) fail "the no-project task was not refused git: $cn" ;; esac
case "$cn" in *"push ok"* | *"mr "* | *"ci-yml "*) fail "the no-project task went past the clone: $cn" ;; esac
[ -n "$(audit "$tn" "git call" '.reason == "the task'"'"'s issue is in no project, so it has no repositories" and .status == 403')" ] ||
	fail "the gateway's audit does not refuse the no-project task's clone with the reason: $(audit "$tn" "git call")"
pass "locked no project: the task on the issue in no project got no git: its clone of $repo_url was refused (403, audit reason: the task's issue is in no project, so it has no repositories); it still got the LLM as $member_email"

# access: what each member's tasks did, and the audit's reasons.
access_reason() { audit "$1" "git call" | jq -r --arg o "$2" 'select(.op == $o and .status == 403) | .reason' | head -n 1; }
none_user=${none_email%@*}
none_read=$(access_reason "$tx" "info/refs?service=git-upload-pack")
none_push=$(access_reason "$tx" "info/refs?service=git-receive-pack")
[ "$none_read" = "$none_email (GitLab user $none_user) has no access to sandbox-dev-gitlab/$repo_path; a read needs Reporter or higher" ] ||
	fail "the no-access member's clone was not refused with the reason: '$none_read' ($(audit "$tx" "git call"))"
[ "$none_push" = "$none_email (GitLab user $none_user) has no access to sandbox-dev-gitlab/$repo_path; a push needs Developer or higher" ] ||
	fail "the no-access member's push was not refused with the reason: '$none_push'"
case "$cx" in *"clone refused (project $repo_url: sandbox gateway: $none_read)"*) ;; *) fail "the no-access member's agent was not shown the clone refusal: $cx" ;; esac
case "$cx" in *"push refused (agent/$ix: sandbox gateway: $none_push)"*) ;; *) fail "the no-access member's agent was not shown the push refusal: $cx" ;; esac
pass "locked gitlab no access: $none_email, whose issue's project lists $repo_url but whose GitLab user $none_user has no access to it, was refused the clone ('$none_read') and the push ('$none_push'), as the agent's comment and the gateway's audit (403) show"

rep_user=${reporter_email%@*}
rep_push=$(access_reason "$tr" "info/refs?service=git-receive-pack")
[ "$rep_push" = "$reporter_email (GitLab user $rep_user) has Reporter access to sandbox-dev-gitlab/$repo_path; a push needs Developer or higher" ] ||
	fail "the Reporter's push was not refused with the reason: '$rep_push' ($(audit "$tr" "git call"))"
case "$cr" in *"clone ok (project $repo_url)"*) ;; *) fail "the Reporter's agent did not clone: $cr" ;; esac
case "$cr" in *"push refused (agent/$ir: sandbox gateway: $rep_push)"*) ;; *) fail "the Reporter's agent was not shown the push refusal: $cr" ;; esac
case "$cr" in *"mr refused (sandbox gateway: $reporter_email (GitLab user $rep_user) has Reporter access"*"a merge request needs Developer or higher)"*) ;; *) fail "the Reporter's merge request was not refused: $cr" ;; esac
[ -n "$(audit "$tr" "git call" '.op == "git-upload-pack" and .status == 200 and .access == "Reporter"')" ] || fail "the audit has no clone by the Reporter"
! gl GET "/projects/$repo_enc/repository/branches/agent%2F$ir" >/dev/null 2>&1 || fail "GitLab has the Reporter's branch agent/$ir"
pass "locked gitlab reporter: $reporter_email (GitLab user $rep_user, Reporter of $repo_path) cloned it (audit: git-upload-pack 200, access Reporter) but was refused the push ('$rep_push') and the merge request; GitLab has no agent/$ir"

case "$cp" in *"; skill e2e-skill (marker $marker)"*) ;; *) fail "the bound skill did not reach the locked agent: $cp" ;; esac
pass "locked skill: the skill bound in Multica reached the agent in the locked pod (skill e2e-skill (marker $marker))"

stop_manager
leaks=""
for f in "$state/manager.log" "$state/audit.jsonl" "$state/gateway-audit.jsonl" "$state/squid-access.log" "$state"/comment-*; do
	grep -qF "$vkey" "$f" && leaks="$leaks $f"
done
lk logs deploy/gateway --since-time="$start" | grep -qF "$vkey" && leaks="$leaks gateway-log"
[ -z "$leaks" ] || fail "the member's virtual key appears in:$leaks"
pass "locked privacy: the member's virtual key is in none of the manager's logs, the gateway's log and audit, squid's log or the comments"

step "locked passed"
printf '  %s\n' "${passed[@]}"
