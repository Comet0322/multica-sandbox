#!/usr/bin/env bash
# Scenario locked-live, opt-in: it calls Anthropic's real Haiku
# (claude-haiku-5-5) with the operator's API key, so it costs money. The
# locked sandbox's real agent CLIs, opencode (OpenAI format) and Claude Code
# (Anthropic's /v1/messages, streaming), each get one issue in a project that
# asks for the latest CI pipeline of the project's repository through the
# sandbox gateway's MCP, answered in a comment. The path is the locked one:
# agent -> gateway (task token -> the member's LiteLLM virtual key) ->
# LiteLLM's model claude-haiku-5-5-live -> Anthropic. Every PASS is read from
# outside the pod: Multica, the gateway's audit, LiteLLM's spend log and
# GitLab's API.
#
#   E2E_LIVE_ENV_FILE=<file with a line ANTHROPIC_API_KEY=...> deploy/k8s/e2e/locked-live.sh
#
# The key goes from that file into the secret litellm-anthropic (never into an
# argument, a log or the evidence); LiteLLM restarts to read it. On exit the
# secret is deleted and LiteLLM restarts without it. Needs what locked.sh
# needs (README.md there).
set -euo pipefail
export E2E_SANDBOX_SERVICE_RUNTIME=${E2E_SANDBOX_SERVICE_RUNTIME:-multica-locked}
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"
[ -n "$remote" ] || { echo "locked-live runs only against the sandbox service: set E2E_SANDBOX_SERVICE_URL (README.md)" >&2; exit 2; }
env_file=${E2E_LIVE_ENV_FILE:-$root/.env}
grep -q '^ANTHROPIC_API_KEY=.' "$env_file" 2>/dev/null || { echo "no ANTHROPIC_API_KEY line in $env_file (set E2E_LIVE_ENV_FILE)" >&2; exit 2; }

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
model=claude-haiku-5-5-live
member_email=e2e-member-$run@${E2E_EMAIL_DOMAIN:-dev.test}

lk() { adminctl --context "$admin" -n "$locked_ns" "$@"; }
gl() { curl -fsS -X "$1" "$gitlab_api$2" -H @"$gitlab_state/seed-header" "${@:3}"; }
llm() { curl -fsS -X "$1" "$litellm$2" -H @"$state/litellm-header" -H 'Content-Type: application/json' ${3:+-d "$3"}; }
as_member() {
	curl -fsS -X "$1" "$API$2" -H "Authorization: Bearer $mjwt" -H "X-Workspace-ID: $ws" \
		-H 'Content-Type: application/json' ${3:+-d "$3"}
}
# litellm_has_key: LiteLLM's running pod holds an Anthropic key (tested in
# the pod, never shown).
litellm_has_key() { lk exec deploy/litellm -- sh -c '[ -n "${ANTHROPIC_API_KEY:-}" ]' 2>/dev/null; }
restart_litellm() {
	lk rollout restart deploy/litellm >/dev/null
	lk rollout status deploy/litellm --timeout=300s >/dev/null
}

vkey="" gitlab_uid="" secret_made=""
live_cleanup() {
	set +e
	[ -z "$gitlab_uid" ] || { gl DELETE "/users/$gitlab_uid?hard_delete=true" >/dev/null && echo "deleted GitLab user $gitlab_uid"; }
	if [ -n "$vkey" ]; then
		llm POST /key/delete "$(jq -nc --arg k "$vkey" '{keys: [$k]}')" >/dev/null && echo "deleted the member's LiteLLM key"
		lk exec deploy/gateway -- sandbox-gateway key delete -email "$member_email" 2>&1 | tail -n 1
	fi
	if [ -n "$secret_made" ]; then
		lk delete secret litellm-anthropic --ignore-not-found >/dev/null && echo "deleted the secret litellm-anthropic"
		! litellm_has_key || { restart_litellm && echo "LiteLLM restarted without the Anthropic key"; }
	fi
	rm -f "$state/litellm-header"
	teardown
}

preflight
trap live_cleanup EXIT
trap 'exit 130' INT TERM

step "the locked deployment; LiteLLM with the Anthropic key"
[ -n "$admin" ] || fail "locked-live needs the admin context"
for d in gateway litellm package-mirror; do
	lk rollout status "deployment/$d" --timeout=10s >/dev/null || fail "deployment $d in $locked_ns is not ready: run deploy/locked/up.sh"
done
start=$(date -u +%FT%TZ)
secret_made=1
# The value goes from the file to kubectl through a pipe, never as an argument.
lk create secret generic litellm-anthropic --from-env-file=<(grep '^ANTHROPIC_API_KEY=' "$env_file") --dry-run=client -o yaml | lk apply -f - >/dev/null
restart_litellm
litellm_has_key || fail "LiteLLM did not get the Anthropic key from the secret litellm-anthropic"
(umask 077 && printf 'Authorization: Bearer %s\n' "$(cat "$locked_state/litellm-master-key")" >"$state/litellm-header")
wait_for "LiteLLM at $litellm" 120 llm GET /health/readiness
gl GET "/projects/$repo_enc" >/dev/null || fail "GitLab does not answer with the seed token: run deploy/gitlab/up.sh"
echo "LiteLLM restarted with the secret litellm-anthropic; model $model routes to Anthropic's claude-haiku-5-5"

step "Multica: bot, member (Reporter of $repo_path in GitLab), project, the two agents"
bot_account live
ws=${workspaces[0]}
template "$image" >"$state/pod.yaml"
: >"$state/overrides.yaml"
mjwt=$(login "$member_email")
inv=$(call POST "/api/workspaces/$ws/members" "{\"email\":\"$member_email\",\"role\":\"member\"}" | jq -r .id)
as_member POST "/api/invitations/$inv/accept" >/dev/null || fail "the member could not join the workspace"
# Reporter: the member may read pipelines, not push.
gitlab_uid=$(gl POST /users --data-urlencode "username=${member_email%@*}" --data-urlencode "name=${member_email%@*}" --data-urlencode "email=$member_email" \
	--data-urlencode skip_confirmation=true --data-urlencode "password=$(openssl rand -base64 24)Aa1!" | jq -r .id)
gl POST "/projects/$repo_enc/members" --data-urlencode "user_id=$gitlab_uid" --data-urlencode access_level=20 >/dev/null
start_manager SANDBOX_PROVIDERS=claude,opencode
watch_pods &
watcher=$!
# opencode: the image's config (OPENCODE_CONFIG) lists only the mock model;
# OPENCODE_CONFIG_CONTENT, merged over it, adds the live one and makes it the
# default.
ocfg=$(jq -nc --arg m "$model" '{model: ("llm/" + $m), small_model: ("llm/" + $m), provider: {llm: {models: {($m): {name: "Claude Haiku 5.5 (Anthropic)"}}}}}')
oagent=$(make_agent live-opencode "$(runtime pool opencode)" "$(jq -nc --arg c "$ocfg" '{OPENCODE_CONFIG_CONTENT: $c}')")
# Claude Code through the image's wrapper, with deploy/SANDBOX.md's settings
# for a backend other than Anthropic's own API.
cagent=$(call POST /api/agents "$(jq -nc --arg n "live-claude-$run" --arg r "$(runtime pool)" --arg m "$model" '{name: $n, runtime_id: $r, visibility: "workspace",
	max_concurrent_tasks: 10, model: $m, custom_env: {SANDBOX_FAKE_EXEC: "/usr/local/bin/claude-real", ENABLE_TOOL_SEARCH: "false",
	CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS: "1", ANTHROPIC_DEFAULT_HAIKU_MODEL: $m}}')" | jq -r .id)
echo "$ws $cagent" >>"$state/agents"
project=$(as_member POST /api/projects "{\"title\":\"locked live $run\"}" | jq -r .id)
as_member POST "/api/projects/$project/resources" "$(jq -nc --arg u "$repo_url" '{resource_type: "github_repo", resource_ref: {url: $u}}')" >/dev/null ||
	fail "could not add $repo_url to the project"

step "the member's LLM key: a LiteLLM virtual key for $model only, kept by the gateway"
vkey=$(llm POST /key/generate "$(jq -nc --arg u "$member_email" --arg a "e2e-live-$run" --arg m "$model" '{user_id: $u, key_alias: $a, models: [$m]}')" | jq -r .key)
[ -n "$vkey" ] && [ "$vkey" != null ] || fail "LiteLLM made no key"
vkey_hash=$(printf %s "$vkey" | sha256sum | cut -d' ' -f1)
printf '%s' "$vkey" | lk exec -i deploy/gateway -- sandbox-gateway key set -email "$member_email" -key-file /dev/stdin | tail -n 1

step "one issue each for opencode and Claude Code"
ask="Find the latest CI pipeline on branch main of the GitLab project $repo_path, this issue's project repository. Use the tools of the MCP server named gateway for it, not git, curl or any other network access. Then post one comment on this issue whose first line is exactly: pipeline <id> <status> (the pipeline's id and status as the tool returned them), and stop."
issue() { as_member POST /api/issues "$(jq -nc --arg t "$1" --arg d "$ask" --arg p "$project" --arg a "$2" '{title: $t, description: $d, project_id: $p, assignee_type: "agent", assignee_id: $a}')" | jq -r .id; }
io=$(issue "latest pipeline on main, opencode" "$oagent")
ic=$(issue "latest pipeline on main, Claude Code" "$cagent")
to=$(wait_tasks "$io" 1 completed 900)
tc=$(wait_tasks "$ic" 1 completed 900)

step "evidence from outside the pod"
comments() { call GET "/api/issues/$1/comments" | jq -r '.[]? | .content'; }
comments "$io" >"$state/comment-opencode"
comments "$ic" >"$state/comment-claude"
call GET "/api/tasks/$to/messages" >"$state/opencode-messages.json"
call GET "/api/tasks/$tc/messages" >"$state/claude-messages.json"
gl GET "/projects/$repo_enc/pipelines?ref=main&per_page=1&order_by=id&sort=desc" | jq -c '.[0] | {id, status, ref, sha}' >"$state/gitlab-latest-main.json"
lk logs deploy/gateway --since-time="$start" | grep -E '"msg":"(llm|git|mcp) call"' >"$state/gateway-audit.jsonl" || true
audit() { jq -c --arg t "$1" --arg m "$2" "select(.task == \$t and .msg == \$m)${3:+ | select($3)}" "$state/gateway-audit.jsonl"; }
llm_ok() { audit "$1" "llm call" '.member == "'"$member_email"'" and .path == "'"$2"'" and .model == "'"$model"'" and .status == 200' | grep -c . || true; }
ollm=$(llm_ok "$to" /v1/chat/completions)
cllm=$(llm_ok "$tc" /v1/messages)
cstream=$(audit "$tc" "llm call" '.path == "/v1/messages" and .status == 200 and .content_type == "text/event-stream"' | grep -c . || true)
# rows CALL_TYPE [FIELD]: LiteLLM's rows of the live model and that call type
# on the member's key with tokens both ways; with FIELD, their sum of it.
rows() {
	jq --arg c "$1" --arg m "$model" --arg f "${2:-}" '[.[] | select(.model_group == $m and .call_type == $c and .prompt_tokens > 0 and .completion_tokens > 0)]
		| if $f == "" then length else (map(.[$f]) | add // 0) end' "$state/litellm-spend.json"
}
# LiteLLM writes spend in batches: wait for a row of each call the gateway
# let through.
spend_rows() {
	llm GET "/spend/logs?api_key=$vkey" | jq -c --arg h "$vkey_hash" '[.[] | select(.api_key == $h) | {request_id, call_type, model, model_group, user, prompt_tokens, completion_tokens, total_tokens, spend, startTime}]' >"$state/litellm-spend.json" &&
		llm GET "/key/info?key=$vkey" | jq -c '.info | {key_alias, user_id, spend, models}' >"$state/litellm-key-info.json" &&
		[ "$(rows acompletion)" -ge "$ollm" ] && [ "$(rows anthropic_messages)" -ge "$cllm" ]
}
wait_for "LiteLLM's spend log of the member's key" 120 spend_rows
lk logs deploy/litellm --since-time="$start" >"$state/litellm.log" 2>&1 || true
echo "evidence: $state/{gateway-audit.jsonl,litellm-spend.json,litellm-key-info.json,litellm.log,gitlab-latest-main.json,comment-*,*-messages.json}"

pid=$(jq -r .id "$state/gitlab-latest-main.json")
pstatus=$(jq -r .status "$state/gitlab-latest-main.json")
# tools TASK: the MCP tools the task called through the gateway, "tool result".
tools() { audit "$1" "mcp call" '.method == "tools/call" and .member == "'"$member_email"'"' | jq -r '"\(.tool) \(.result)"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -; }
# check NAME TASK COMMENT_FILE LLM_PATH LLM_CALLS CALL_TYPE: one agent's PASS.
check() {
	local name=$1 task=$2 comment=$3 path=$4 n=$5 ct=$6 t line
	t=$(tools "$task")
	[ "$n" -ge 1 ] || fail "$name: the gateway's audit has no $path call of task $task as $member_email with $model: $(audit "$task" "llm call")"
	audit "$task" "mcp call" '.method == "tools/call" and .result == "ok" and .repo == "'"$repo_path"'"' | grep -q . ||
		fail "$name: the gateway's audit has no MCP tools/call on $repo_path that ran: $(audit "$task" "mcp call")"
	line=$(grep -m1 -oiE "pipeline #?[0-9]+ [a-z_]+" "$comment" || true)
	[ -n "$line" ] || fail "$name: no 'pipeline <id> <status>' in the agent's comment on issue: $(cat "$comment")"
	grep -qiE "pipeline #?$pid $pstatus\b" "$comment" ||
		fail "$name: the comment says '$line', GitLab's latest pipeline on main is $pid $pstatus"
	pass "locked live $name: task $task completed in Multica; its comment says '$line', which GitLab's API confirms (latest pipeline on main: $(cat "$state/gitlab-latest-main.json")); the gateway's audit shows $n LLM calls as $member_email ($path, $model, 200) and the MCP tool calls the model chose: $t; LiteLLM logged $(rows "$ct") $ct rows of $model on the member's key (sha256 ${vkey_hash:0:12}): $(rows "$ct" prompt_tokens) prompt and $(rows "$ct" completion_tokens) completion tokens, spend \$$(rows "$ct" spend)"
}
check opencode "$to" "$state/comment-opencode" /v1/chat/completions "$ollm" acompletion
check claude "$tc" "$state/comment-claude" /v1/messages "$cllm" anthropic_messages

[ "$cstream" -ge 1 ] || fail "no /v1/messages call of Claude Code's task $tc was answered as a stream: $(audit "$tc" "llm call" | jq -c '{path, status, content_type}' | sort | uniq -c | paste -sd' ' -)"
pass "locked live claude stream: $cstream of Claude Code's $cllm /v1/messages calls through the gateway were answered as text/event-stream (the gateway's audit: $(audit "$tc" "llm call" | jq -r '"\(.path) \(.status) \(.content_type // "-")"' | sort | uniq -c | sed 's/^ *//' | paste -sd, -))"

stop_manager
leaks=""
# The Anthropic key (whole, and its first 12 characters) and the virtual key:
# patterns go to grep on stdin, never as arguments.
anthropic_key=$(sed -n 's/^ANTHROPIC_API_KEY=//p' "$env_file" | head -n 1)
for f in "$state"/*; do
	[ -f "$f" ] || continue
	printf '%s\n%s\n%s\n' "$anthropic_key" "${anthropic_key:0:12}" "$vkey" | grep -qF -f - "$f" 2>/dev/null && leaks="$leaks ${f##*/}"
done
anthropic_key=""
[ -z "$leaks" ] || fail "the Anthropic key or the member's virtual key appears in:$leaks"
pass "locked live privacy: neither the Anthropic key nor the member's virtual key is in the evidence (the manager's log, the gateway's audit, LiteLLM's log and spend log, the comments, the task messages)"

step "locked-live passed"
printf '  %s\n' "${passed[@]}"
