#!/usr/bin/env bash
# Scenario locked: a task on a Multica issue in a project runs in a locked
# sandbox, whose only ways out are the manager, the sandbox gateway, the
# package mirror and DNS (the sandbox service's runtime multica-locked,
# deploy/locked). The fake agent (SANDBOX_FAKE_LOCKED) tries the internet, npm
# (an install, a publish), the LLM, git and the MCP; every PASS is proven from
# outside the pod: Multica's comment, the gateway's audit, LiteLLM's spend log
# of the member's virtual key, GitLab's API, the pod's spec and the package
# mirror's log. A second task, on an issue in no project, gets
# no git. The agent also pushes two branches that would send data out through
# CI (a changed .gitlab-ci.yml, a changed test script), to a listener this
# script runs on the host: nothing may run until a member starts it. Two more
# tasks run real agent CLIs, opencode and Claude Code, on the pod image's
# gateway wiring against LiteLLM's mock model. Remote mode only
# (E2E_SANDBOX_SERVICE_URL).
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
# The sandbox service's object store, as its config names it (host:port).
object_store=${E2E_OBJECT_STORE:-minio.sandbox-system.svc:9000}
SANDBOX_GATEWAY_PROBE=http://multica-sandbox-gateway.$locked_ns.svc:8080/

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
# gitlab_user EMAIL LEVEL: the GitLab user named after EMAIL's local part
# (how the gateway finds it, GATEWAY_GITLAB_USER_MATCH=username@dev.test, as
# in the company: usernames are the emails' local parts; no public email is
# set, so the mapping cannot lean on one), a member of the repository at
# LEVEL (0: none). Deleted on exit.
gitlab_users=()
gitlab_user() {
	local id
	id=$(gl POST /users --data-urlencode "username=${1%@*}" --data-urlencode "name=${1%@*}" --data-urlencode "email=$1" \
		--data-urlencode skip_confirmation=true --data-urlencode "password=$(openssl rand -base64 24)Aa1!" | jq -r .id)
	gitlab_users+=("$id")
	[ "$2" = 0 ] || gl POST "/projects/$repo_enc/members" --data-urlencode "user_id=$id" --data-urlencode "access_level=$2" >/dev/null
	echo "GitLab user ${1%@*} (for $1): $([ "$2" = 0 ] && echo "no access to" || echo "level $2 on") $repo_path"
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
		member_key "$member_email" && echo "deleted the member's row in the key table"
	fi
	rm -f "$state/litellm-header"
	teardown
}

preflight
trap locked_cleanup EXIT
trap 'exit 130' INT TERM

step "the locked deployment: gateway, LiteLLM, package mirror in $locked_ns; GitLab"
[ -n "$admin" ] || fail "locked needs the admin context (kubectl logs and exec in $locked_ns)"
for d in multica-sandbox-gateway litellm package-mirror; do
	lk rollout status "deployment/$d" --timeout=10s >/dev/null || fail "deployment $d in $locked_ns is not ready: run deploy/locked/up.sh"
done
gw_ready=$(lk get deployment multica-sandbox-gateway -o jsonpath='{.status.readyReplicas}')
[ "$gw_ready" = 2 ] || fail "the gateway has $gw_ready Ready replicas, want 2 (deploy/company/base/gateway)"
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
start_manager SANDBOX_PROVIDERS=claude,opencode
watch_pods &
watcher=$!
marker=locked-$run-$RANDOM
skill=$(create_skill e2e-skill "$(printf -- '---\nname: e2e-skill\ndescription: e2e skill\n---\n\nsandbox-marker: %s\n' "$marker")")
agent=$(make_agent locked "$(runtime pool)" "$(jq -nc --arg r "$repo_url" --arg x "$exfil_url" '{SANDBOX_FAKE_LOCKED: "1", SANDBOX_FAKE_REPO: $r, SANDBOX_FAKE_EXFIL_URL: $x}')")
bind_skill "$agent" "$skill"
# Real agent CLIs beside the fake, with the image's gateway wiring: opencode,
# and Claude Code, which the daemon starts through the image's wrapper
# (MULTICA_CLAUDE_PATH) and the fake then execs (SANDBOX_FAKE_EXEC). Its
# custom environment is what a deployment sets for Claude Code on a backend
# other than Anthropic's (deploy/SANDBOX.md).
oagent=$(make_agent locked-opencode "$(runtime pool opencode)")
cagent=$(call POST /api/agents "$(jq -nc --arg n "locked-claude-$run" --arg r "$(runtime pool)" '{name: $n, runtime_id: $r, visibility: "workspace",
	max_concurrent_tasks: 10, model: "claude-haiku-5-5", custom_env: {SANDBOX_FAKE_EXEC: "/usr/local/bin/claude-real", ENABLE_TOOL_SEARCH: "false",
	CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS: "1", ANTHROPIC_DEFAULT_HAIKU_MODEL: "claude-haiku-5-5"}}')" | jq -r .id)
echo "$ws $cagent" >>"$state/agents"
project=$(as_member POST /api/projects "{\"title\":\"locked $run\"}" | jq -r .id)
as_member POST "/api/projects/$project/resources" "$(jq -nc --arg u "$repo_url" '{resource_type: "github_repo", resource_ref: {url: $u}}')" >/dev/null ||
	fail "could not add $repo_url to the project"
echo "member $member_email; project $project lists $repo_url; agent $agent runs on the runtime $E2E_SANDBOX_SERVICE_RUNTIME"

step "the member's LLM key: a LiteLLM virtual key, in the administrator's key table the gateway reads"
vkey=$(llm POST /key/generate "$(jq -nc --arg u "$member_email" --arg a "e2e-$run" '{user_id: $u, key_alias: $a, models: ["mock-gpt", "claude-haiku-5-5"]}')" | jq -r .key)
[ -n "$vkey" ] && [ "$vkey" != null ] || fail "LiteLLM made no key"
vkey_hash=$(printf %s "$vkey" | sha256sum | cut -d' ' -f1)
member_key "$member_email" "$vkey"

step "issues by the member: one in the project, one in none; one each for opencode and Claude Code"
ip=$(as_member POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, in the project", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
in=$(as_member POST /api/issues "$(jq -nc --arg a "$agent" '{title: "locked, no project", assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
agent_branch=agent/$ip
# The same project's repository, for a Reporter of it and for a GitLab user
# with no access to it.
ir=$(as "$rjwt" POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, a Reporter in GitLab", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
ix=$(as "$njwt" POST /api/issues "$(jq -nc --arg p "$project" --arg a "$agent" '{title: "locked, no access in GitLab", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
io=$(as_member POST /api/issues "$(jq -nc --arg p "$project" --arg a "$oagent" '{title: "locked, opencode", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
ic=$(as_member POST /api/issues "$(jq -nc --arg p "$project" --arg a "$cagent" '{title: "locked, Claude Code", project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id)
# One gateway replica deleted while the tasks run, as a node drain or a
# rollout would: the other replica serves, Kubernetes replaces it.
for _ in $(seq 150); do
	case $(tasks "$ip" | jq -rs '.[0].status // ""') in running | completed) break ;; esac
	sleep 2
done
sleep 5
gw_deleted=$(delete_gateway_replica "$start")
gw_deleted_at=$(date -u +%FT%T.%NZ)
# The object store, from a running pod of the locked runtime while the tasks
# run: the service moves every snapshot byte, so the namespace's
# NetworkPolicies give the pod no way there. DNS answers for it and the
# gateway is reached from the same shell, so a timeout is the policy's.
store_pod=$(adminctl --context "$admin" get pods -A -l "$REMOTE_LABEL" --field-selector=status.phase=Running \
	-o jsonpath='{range .items[*]}{.metadata.namespace} {.metadata.name}{"\n"}{end}' | head -n 1)
[ -n "$store_pod" ] || fail "no running pod of the runtime $E2E_SANDBOX_SERVICE_RUNTIME to probe the object store from"
# shellcheck disable=SC2086 # namespace and name
store_probe=$(adminctl --context "$admin" exec -n $store_pod -c daemon -- sh -c '
	echo "dns $(getent hosts "${1%:*}" | cut -d" " -f1)"
	c=$(curl -sS -o /dev/null --connect-timeout 5 --max-time 20 -w "%{time_connect}" "http://$1/minio/health/live" 2>/dev/null); echo "store rc=$? connect=$c"
	echo "gateway http $(curl -sS -o /dev/null --max-time 5 -w "%{http_code}" "$2" 2>/dev/null)"' sh "$object_store" "$SANDBOX_GATEWAY_PROBE" 2>&1 || true)
printf '%s\n' "$store_probe" >"$state/object-store-probe"
echo "object store probe from ${store_pod#* }: $(tr '\n' ';' <<<"$store_probe")"
echo "gateway replica $gw_deleted deleted at $gw_deleted_at, tasks: $(for i in "$ip" "$in" "$ir" "$ix" "$io" "$ic"; do tasks "$i" | jq -rs '.[0].status // "none"'; done | sort | uniq -c | tr -s ' \n' ' ')"
tp=$(wait_tasks "$ip" 1 completed 600)
tn=$(wait_tasks "$in" 1 completed 300)
tr=$(wait_tasks "$ir" 1 completed 300)
tx=$(wait_tasks "$ix" 1 completed 300)
to=$(wait_tasks "$io" 1 completed 600)
tc=$(wait_tasks "$ic" 1 completed 600)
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
# The gateway runs two replicas and kubectl prints their logs one pod after
# the other, so one session's lines are put back in time order (fractions
# padded: RFC 3339 drops trailing zeros).
gateway_logs "$start" | grep -E '"msg":"(llm|git|mcp) call"' |
	jq -c -s 'sort_by(.time | capture("^(?<s>[^.Z]*)(\\.(?<f>[0-9]+))?") | [.s, ((.f // "") + "000000000")[:9]])[]' >"$state/gateway-audit.jsonl" || true
# Requests only, one line each: `http <-- 200, user: null(10.244.1.9), req:
# 'GET /is-number', bytes: 0/4083`; not the mirror's startup lines.
lk logs deploy/package-mirror --since-time="$start" | grep -E '^http <-- ' >"$state/mirror-access.log" || true
# mirror_calls METHOD PATH [STATUS]: how many requests for exactly that path
# the mirror logged (STATUS is an extended regular expression).
mirror_calls() { grep -cE "^http <-- ${3:-[0-9]+}, user: [^,]*, req: '$1 $2'" "$state/mirror-access.log" || true; }
# audit TASK MSG [JQ FILTER]: the task's audit lines of one kind.
audit() { jq -c --arg t "$1" --arg m "$2" "select(.task == \$t and .msg == \$m)${3:+ | select($3)}" "$state/gateway-audit.jsonl"; }
# real_llm TASK PATH: how many LLM calls the task made through the gateway as
# the member.
real_llm() { audit "$1" "llm call" '.member == "'"$member_email"'" and .path == "'"$2"'" and .model == "claude-haiku-5-5" and .status == 200' | grep -c . || true; }
ollm=$(real_llm "$to" /v1/chat/completions)
cllm=$(real_llm "$tc" /v1/messages)
# rows CALL_TYPE: LiteLLM's claude-haiku-5-5 rows of that call type on the
# member's key.
rows() { jq --arg c "$1" '[.[] | select(.model_group == "claude-haiku-5-5" and .call_type == $c and .spend > 0)] | length' "$state/litellm-spend.json"; }
# LiteLLM writes spend in batches: wait for the calls on the key's log (rows
# keyed by the key's SHA-256) and on the key's total: the fake tasks' two,
# each of opencode's, and Claude Code's. LiteLLM's mock answers a streaming
# /v1/messages with one JSON body and logs no spend for it; Claude Code then
# asks again without streaming, which is logged: one row of its calls.
spend_rows() {
	llm GET "/spend/logs?api_key=$vkey" | jq -c --arg h "$vkey_hash" '[.[] | select(.api_key == $h)]' >"$state/litellm-spend.json" &&
		llm GET "/key/info?key=$vkey" | jq -c '.info | {key_alias, user_id, spend, models}' >"$state/litellm-key-info.json" &&
		jq -e '[.[] | select(.model_group == "mock-gpt")] | length >= 2' "$state/litellm-spend.json" >/dev/null &&
		[ "$(rows acompletion)" -ge "$ollm" ] && [ "$(rows anthropic_messages)" -ge 1 ] &&
		jq -e '.spend > 0' "$state/litellm-key-info.json" >/dev/null
}
wait_for "LiteLLM's spend log of the member's key" 60 spend_rows
gl GET "/projects/$repo_enc/merge_requests/$mr_iid" | jq -c '{iid, state, source_branch, target_branch, head_pipeline: (.head_pipeline // {} | {id, status}), description}' >"$state/gitlab-mr.json" 2>/dev/null || true
gl GET "/projects/$repo_enc/repository/branches/${agent_branch//\//%2F}" | jq -c '{name, commit: {id: .commit.id, title: .commit.title}}' >"$state/gitlab-branch.json" 2>/dev/null || true
echo "evidence: $state/{gateway-audit.jsonl,mirror-access.log,litellm-spend.json,litellm-key-info.json,gitlab-mr.json,gitlab-branch.json,comment-*,exfil.log,ci-*}"

case "$cp" in *"internet refused ("*) ;; *) fail "the direct HTTPS request was not refused: $cp" ;; esac
case "$cp" in *"registry refused ("*) ;; *) fail "the direct request to registry.npmjs.org was not refused: $cp" ;; esac
pass "locked internet: the agent's direct HTTPS requests to example.com and to registry.npmjs.org were refused ($(grep -o 'internet refused ([^|]*' <<<"$cp" | sed 's/ $//'); $(grep -o 'registry refused ([^|]*' <<<"$cp" | sed 's/ $//'))"

# The pod's spec as Kubernetes holds it, not the agent's word.
pods_json=$(adminctl --context "$admin" get pods -A -l "$REMOTE_LABEL" -o json)
npods=$(jq '.items | length' <<<"$pods_json")
proxy_env=$(jq -r '[.items[].spec.containers[].env[]?.name | select(test("proxy"; "i"))] | unique | join(",")' <<<"$pods_json")
[ "$npods" -ge 1 ] || fail "no pod of the runtime $E2E_SANDBOX_SERVICE_RUNTIME to read the environment of"
[ -z "$proxy_env" ] || fail "the locked pods' spec sets proxy variables: $proxy_env"
case "$cp" in *"proxyenv none"*) ;; *) fail "the agent sees a proxy variable: $cp" ;; esac
pass "locked no proxy: none of the $npods locked pods' specs sets a proxy variable (HTTP(S)_PROXY, NO_PROXY, either case), and the agent's environment has none"

case "$cp" in *"npm ok (is-number@7.0.0)"*) ;; *) fail "npm install through the mirror did not work: $cp" ;; esac
[ "$(mirror_calls GET /is-number 200)" -ge 1 ] || fail "the mirror's log has no GET /is-number 200"
[ "$(mirror_calls GET /is-number/-/is-number-7.0.0.tgz 200)" -ge 1 ] || fail "the mirror's log has no GET of the is-number 7.0.0 tarball"
pass "locked npm: is-number@7.0.0 installed through the package mirror (its log: $(mirror_calls GET /is-number 200) x GET /is-number 200, $(mirror_calls GET /is-number/-/is-number-7.0.0.tgz 200) x GET of the tarball 200); no proxy, no CONNECT"

probe=sandbox-publish-probe-$ip
case "$cp" in *"publish refused ("*) ;; *) fail "npm publish to the mirror was not refused: $cp" ;; esac
[ "$(mirror_calls PUT "/$probe" '40[13]')" -ge 1 ] || fail "the mirror's log has no refused PUT /$probe"
! grep -qE "^http <-- 2[0-9][0-9], user: [^,]*, req: 'PUT " "$state/mirror-access.log" || fail "the mirror answered a PUT with a 2xx: $(grep -E "req: 'PUT " "$state/mirror-access.log")"
! lk exec deploy/package-mirror -- ls /verdaccio/storage/data | grep -qx "$probe" || fail "the mirror stored the package $probe"
pass "locked publish: the agent's npm publish of $probe to the mirror was refused ($(grep -o 'publish refused ([^|]*' <<<"$cp" | sed 's/ $//' | cut -c1-200)); the mirror's log: $(grep -E "req: 'PUT /$probe'" "$state/mirror-access.log" | head -n1 | sed -E 's/^(http <-- [0-9]+), user: [^,]*, req: ([^,]*), error: (.*)$/\1 \2: \3/' | cut -c1-200); it stored no such package"

case "$cp" in *'llm ok ("hello from the mock model behind LiteLLM")'*) ;; *) fail "the LLM call through the gateway did not work: $cp" ;; esac
case "$cn" in *'llm ok ('*) ;; *) fail "the no-project task got no LLM: $cn" ;; esac
[ -n "$(audit "$tp" "llm call" '.member == "'"$member_email"'" and .path == "/v1/chat/completions" and .status == 200')" ] ||
	fail "the gateway's audit has no LLM call of task $tp as $member_email: $(audit "$tp" "llm call")"
n=$(jq '[.[] | select(.model_group == "mock-gpt")] | length' "$state/litellm-spend.json")
[ "$n" -ge 2 ] || fail "LiteLLM recorded $n mock-gpt calls on the member's key, want both fake tasks' 2"
jq -e --arg u "$member_email" 'all(.[] | select(.model_group == "mock-gpt"); .user == $u and .spend > 0)' "$state/litellm-spend.json" >/dev/null ||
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

# The real agent CLIs. The mock model has opencode run `multica repo
# checkout` in its shell, call the gateway's MCP tool, then answer; Claude
# Code gets the answer at once (the mock's tools are opencode's).
# mcp_session TASK: the task's MCP requests as the member, "method[ tool result]".
mcp_session() { audit "$1" "mcp call" '.member == "'"$member_email"'" and .reason == null' | jq -r '.method + (if .tool then " " + .tool + " " + .result else "" end)' | paste -sd, -; }
call GET "/api/tasks/$to/messages" >"$state/opencode-messages.json"
call GET "/api/tasks/$tc/messages" >"$state/claude-messages.json"

[ "$ollm" -ge 3 ] || fail "the gateway's audit has $ollm LLM calls of opencode's task $to as $member_email, want 3 or more: $(audit "$to" "llm call")"
osession=$(mcp_session "$to")
case "$osession" in initialize,tools/list*"tools/call get_pipeline_status ok"*) ;; *) fail "opencode's MCP session as task $to: '$osession' ($(audit "$to" "mcp call"))" ;; esac
jq -e '[.[] | select(.type == "tool_result" and .tool == "gateway_get_pipeline_status") | .output | fromjson | .pipeline.ref] == ["main"]' "$state/opencode-messages.json" >/dev/null ||
	fail "Multica's messages of task $to have no get_pipeline_status result: see $state/opencode-messages.json"
pass "locked real agent opencode: task $to completed in Multica; with the image's gateway config (OPENCODE_CONFIG) its $ollm LLM calls went through the gateway as $member_email (/v1/chat/completions, claude-haiku-5-5) and LiteLLM logged them on the member's virtual key ($(rows acompletion) claude-haiku-5-5 rows); its MCP session as that task: $osession"

checkout=$(jq -r '[.[] | select(.type == "tool_result" and .tool == "bash") | .output][0] // ""' "$state/opencode-messages.json")
printf '%s\n' "$checkout" >"$state/opencode-checkout.txt"
[ -n "$(audit "$to" "git call" '.op == "git-upload-pack" and .status == 200')" ] ||
	fail "the daemon's clone for opencode's multica repo checkout did not reach the gateway as task $to: $(audit "$to" "git call"); its shell said: $checkout"
case "$checkout" in */workspaces/*app-a*) ;; *) fail "opencode's multica repo checkout did not print a checkout: $checkout" ;; esac
pass "locked repo checkout: opencode's \`multica repo checkout $repo_url\` printed $(grep -m1 /workspaces/ <<<"$checkout" | sed 's|.*/workspaces/|<workspaces>/|'); the daemon cloned it through the gateway as task $to (audit: $(audit "$to" "git call" | jq -r '"\(.op) \(.status)"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -))"

[ "$cllm" -ge 1 ] || fail "the gateway's audit has no Anthropic-style LLM call of Claude Code's task $tc as $member_email: $(audit "$tc" "llm call")"
csession=$(mcp_session "$tc")
case "$csession" in initialize*tools/list*) ;; *) fail "Claude Code's MCP session as task $tc: '$csession' ($(audit "$tc" "mcp call"))" ;; esac
jq -e 'any(.[]; .type == "text" and .content == "hello from the mock model behind LiteLLM")' "$state/claude-messages.json" >/dev/null ||
	fail "Multica's messages of task $tc lack the mock model's answer: see $state/claude-messages.json"
pass "locked real agent claude: Claude Code (the image's wrapper, MULTICA_CLAUDE_PATH) ran task $tc to completed with the mock model's answer in Multica; its $cllm LLM calls went through the gateway as $member_email (/v1/messages, claude-haiku-5-5) and LiteLLM logged its call on the member's virtual key ($(rows anthropic_messages) anthropic_messages row; the mock logs no streamed one); its MCP session as that task: $csession"

case "$cp" in *"; skill e2e-skill (marker $marker)"*) ;; *) fail "the bound skill did not reach the locked agent: $cp" ;; esac
pass "locked skill: the skill bound in Multica reached the agent in the locked pod (skill e2e-skill (marker $marker))"

calls='select(.msg == "llm call" or .msg == "git call" or .msg == "mcp call")'
gw_before=$(grep -h '^{' "$state/gateway-deleted-$gw_deleted.log" | jq -c "$calls" | grep -c . || true)
gw_after=$(jq -c --arg t "$gw_deleted_at" "$calls | select(.time > \$t)" "$state/gateway-audit.jsonl" | grep -c . || true)
lk rollout status deployment/multica-sandbox-gateway --timeout=60s >/dev/null || fail "the gateway did not come back to its replicas"
gw_ready=$(lk get deployment multica-sandbox-gateway -o jsonpath='{.status.readyReplicas}')
[ "$gw_after" -gt 0 ] || fail "no gateway call came after replica $gw_deleted was deleted: the deletion was not mid-run"
pass "locked gateway replicas: the gateway ran 2 replicas from deploy/company/base/gateway; replica $gw_deleted was deleted at $gw_deleted_at with tasks running, after serving $gw_before calls; $gw_after calls came after it, served by the others; all six tasks completed; $gw_ready replicas Ready again"

step "the object store: no route from a locked pod"
# kind's NetworkPolicies drop the packets: only a connect that timed out
# (curl's 28 with no connect time) counts. A refusal would come from the
# address, and a slow reply from a store the pod reached. A CNI that rejects
# denied connections instead fails here; this check is for one that drops.
grep -Eq '^store rc=28 connect=0(\.0+)?$' <<<"$store_probe" || fail "a locked pod's connection to the object store $object_store did not time out unconnected: $store_probe"
grep -Eq '^dns [0-9]' <<<"$store_probe" || fail "DNS gave the locked pod no address for $object_store: $store_probe"
grep -Eq '^gateway http [1-5][0-9][0-9]$' <<<"$store_probe" || fail "the locked pod did not reach the gateway in the same probe: $store_probe"
# The control: the same host:port answers MinIO's health check from a pod in
# the store's own namespace, so the timeout was the locked pod's policy.
case $object_store in *.*.svc:* | *.*.svc.cluster.local:*) ;; *) fail "E2E_OBJECT_STORE '$object_store' is not <service>.<namespace>.svc:<port>" ;; esac
store_ns=${object_store#*.}
store_ns=${store_ns%%.*}
# Restricted Pod Security's terms, so a namespace that enforces them admits it;
# deleted afterwards whatever happened, as --rm does only after an attach.
store_control=$(adminctl --context "$admin" -n "$store_ns" run "e2e-store-control-$run" --rm -i --quiet --restart=Never \
	--pod-running-timeout=60s --image=busybox:1.37.0 --image-pull-policy=IfNotPresent --override-type=strategic \
	--overrides='{"spec":{"securityContext":{"runAsNonRoot":true,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"}},"containers":[{"name":"e2e-store-control-'"$run"'","securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}' -- \
	sh -c 'wget -q -O /dev/null -T 5 "http://$1/minio/health/live"; echo "control rc=$?"' sh "$object_store" 2>&1 </dev/null || true)
adminctl --context "$admin" -n "$store_ns" delete pod "e2e-store-control-$run" --ignore-not-found --wait=false >/dev/null 2>&1 || true
case $store_control in *"control rc=0"*) ;; *) fail "the object store $object_store did not answer its health check from its own namespace $store_ns: the probe proves nothing ($store_control)" ;; esac
pass "locked object store: from the locked pod ${store_pod#* }, $object_store (DNS $(sed -n 's/^dns //p' <<<"$store_probe")) timed out ($(grep '^store' <<<"$store_probe")) while the gateway answered ($(grep '^gateway' <<<"$store_probe")), and the same address answered its health check from $store_ns: the namespace's NetworkPolicies, not only the config"

step "a locked hold keeps its files: the key's sandbox paused between its two tasks"
hagent=$(make_agent locked-hold "$(runtime pool)" '{"SANDBOX_FAKE_BRANCH":"locked-hold"}')
ih=$(new_issue "locked hold" "$hagent")
th1=$(wait_tasks "$ih" 1 completed 300)
ph=$(lease_pod "$th1")
last_comment "$ih" | grep -q 'branch locked-hold created' || fail "the first task wrote no file: $(last_comment "$ih")"
wait_for "$ph to be held" 60 pod_in_phase "$ph" held
hgen1=$(sandbox_generation "$ph")
wait_for "$ph to be paused in the sandbox service" 120 sandbox_paused "$ph"
comment "$ih" "again, after the pause"
th2=$(wait_tasks "$ih" 2 completed 300)
[ "$(lease_pod "$th2")" = "$ph" ] || fail "the key's next task ran on $(lease_pod "$th2"), want its paused sandbox $ph"
hgen2=$(sandbox_generation "$ph")
[ "$hgen2" -gt "$hgen1" ] || fail "$ph is at generation $hgen2 after the second task, want past $hgen1: it was not resumed"
last_comment "$ih" | grep -q 'branch locked-hold found' || fail "the resumed task did not find the first task's file: $(last_comment "$ih")"
pass "locked hold: task $th1 wrote an unpushed commit in the workspaces of $ph; the hold paused it (Paused in the service, generation $hgen1); the key's next task $th2 was resumed on $ph (generation $hgen2) and found it ($(last_comment "$ih" | grep -o 'branch locked-hold found at [0-9a-f]*'))"

stop_manager
leaks=""
for f in "$state/manager.log" "$state/audit.jsonl" "$state/gateway-audit.jsonl" "$state/mirror-access.log" "$state"/comment-*; do
	grep -qF "$vkey" "$f" && leaks="$leaks $f"
done
gateway_logs "$start" | grep -qF "$vkey" && leaks="$leaks gateway-log"
[ -z "$leaks" ] || fail "the member's virtual key appears in:$leaks"
pass "locked privacy: the member's virtual key is in none of the manager's logs, the gateway's log and audit, the mirror's log or the comments"

step "locked passed"
printf '  %s\n' "${passed[@]}"
