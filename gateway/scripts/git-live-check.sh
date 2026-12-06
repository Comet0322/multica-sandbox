#!/usr/bin/env bash
# Live check of git and the MCP through the gateway, on the host, against the
# kind namespace's Multica and the dev GitLab (deploy/gitlab/up.sh first).
#
#   gateway/scripts/git-live-check.sh
#
# It starts a manager (deploy/k8s/dev/manager.sh: the namespace must have no
# managed pods and ports 8792/8793 free, see doctor.sh), and as a member who
# is not the runtime's owner (gw-member@dev.test): a project listing
# sandbox-dev/app-a, an issue in it and an issue in no project, both
# assigned to an agent that sleeps 900 s. With each live task's token, read
# from its pod, it clones, pushes and calls the MCP through a gateway on
# 127.0.0.1:8898, and prints what git and the MCP answered and the audit.
# Everything it started is stopped at the end; the MR and the agent/ branch
# stay in GitLab.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
root=$(cd "$here/.." && pwd)
state=${STATE:-$("$root/deploy/k8s/dev/state-dir.sh")}
gitlab_state=${GITLAB_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
api=http://127.0.0.1:18080
ns=multica-sandbox
gw=127.0.0.1:8898
run=$(date +%H%M%S)
work=$(mktemp -d)
schema=gateway_live_$(openssl rand -hex 4)
repo_url=http://sandbox-dev-gitlab/sandbox-dev/app-a.git
member_email=gw-member@dev.test
code=$(sed -n 's/^MULTICA_DEV_VERIFICATION_CODE=//p' "$state/backend.env")
ws=$(cat "$state/workspace")
[ -s "$gitlab_state/env" ] || { echo "run deploy/gitlab/up.sh first" >&2; exit 1; }

k() { kubectl --context kind-sandbox-dev -n "$ns" "$@"; }
mpsql() { k exec -i multica-pg-0 -- psql -U sandbox_manager -d sandbox_manager -qAtc "$1"; }
psql_ro() { k exec -i multica-pg-0 -- psql -U multica -d multica -qAt -c "SET default_transaction_read_only = on" -c "$1"; }
login() {
	curl -fsS -X POST "$api/auth/send-code" -H 'Content-Type: application/json' -d "{\"email\":\"$1\"}" >/dev/null
	curl -fsS -X POST "$api/auth/verify-code" -H 'Content-Type: application/json' -d "{\"email\":\"$1\",\"code\":\"$code\"}" | jq -j .token
}
# as JWT METHOD PATH [BODY]
as() { curl -fsS -X "$2" "$api$3" -H "Authorization: Bearer $1" -H "X-Workspace-ID: $ws" -H 'Content-Type: application/json' ${4:+-d "$4"}; }

cleanup() {
	set +e
	kill "${gwpid:-}" 2>/dev/null
	[ -n "${agent:-}" ] && as "$owner" POST "/api/agents/$agent/cancel-tasks" >/dev/null && as "$owner" POST "/api/agents/$agent/archive" >/dev/null && echo "cancelled the tasks, archived agent $agent"
	kill "${mgrpid:-}" 2>/dev/null
	wait 2>/dev/null
	k delete pods -l app.kubernetes.io/managed-by=sandbox-manager --wait=true --timeout=120s 2>&1 | tail -n 1
	mpsql "DROP SCHEMA $schema CASCADE" >/dev/null && echo "dropped schema $schema"
	rm -rf "$work"
}
trap cleanup EXIT

echo "== manager"
PODS=3 WARM=1 STATE=$state "$root/deploy/k8s/dev/manager.sh" >"$work/manager.log" 2>&1 &
mgrpid=$!
owner=$(login pool-bot@dev.test)
member=$(login "$member_email")
if inv=$(as "$owner" POST "/api/workspaces/$ws/members" "{\"email\":\"$member_email\",\"role\":\"member\"}" 2>/dev/null | jq -r .id); then
	as "$member" POST "/api/invitations/$inv/accept" >/dev/null
fi
rt=""
for _ in $(seq 60); do
	rt=$(as "$owner" GET /api/runtimes | jq -r '[.[] | select(.provider == "claude" and .status == "online" and (.daemon_id | endswith("-clean") | not))][0].id // empty')
	[ -n "$rt" ] && break
	sleep 2
done
[ -n "$rt" ] || { echo "no runtime came online"; tail "$work/manager.log"; exit 1; }
agent=$(as "$owner" POST /api/agents "{\"name\":\"gw-git-$run\",\"runtime_id\":\"$rt\",\"visibility\":\"workspace\",\"max_concurrent_tasks\":4,\"custom_env\":{\"SANDBOX_FAKE_SLEEP\":\"900\"}}" | jq -r .id)
project=$(as "$member" POST /api/projects "{\"title\":\"gw-git $run\"}" | jq -r .id)
as "$member" POST "/api/projects/$project/resources" "{\"resource_type\":\"github_repo\",\"resource_ref\":{\"url\":\"$repo_url\"}}" |
	jq -c '{resource_type, resource_ref}'
issue_p=$(as "$member" POST /api/issues "{\"title\":\"git in project $run\",\"project_id\":\"$project\",\"assignee_type\":\"agent\",\"assignee_id\":\"$agent\"}" | jq -r .id)
issue_n=$(as "$member" POST /api/issues "{\"title\":\"git without project $run\",\"assignee_type\":\"agent\",\"assignee_id\":\"$agent\"}" | jq -r .id)

echo "waiting for the two tasks to run"
for _ in $(seq 90); do
	n=$(psql_ro "SELECT count(*) FROM agent_task_queue WHERE agent_id = '$agent' AND status = 'running'")
	[ "$n" -ge 2 ] && break
	sleep 2
done
: >"$work/tokens"
for pod in $(k get pods -l app.kubernetes.io/managed-by=sandbox-manager -o name); do
	k exec "$pod" -- sh -c '
		for e in /proc/[0-9]*/environ; do
			t=$(tr "\0" "\n" <"$e" 2>/dev/null | sed -n "s/^MULTICA_TOKEN=//p")
			i=$(tr "\0" "\n" <"$e" 2>/dev/null | sed -n "s/^MULTICA_TASK_ID=//p")
			[ -n "$t" ] && [ -n "$i" ] && echo "$i $t"
		done' 2>/dev/null || true
done | sort -u >"$work/tokens"
token_of() {
	local task
	task=$(psql_ro "SELECT id FROM agent_task_queue WHERE issue_id = '$1' AND status = 'running' LIMIT 1")
	awk -v t="$task" '$1 == t {print $2}' "$work/tokens"
}
tok_p=$(token_of "$issue_p")
tok_n=$(token_of "$issue_n")
[ -n "$tok_p" ] && [ -n "$tok_n" ] || { echo "no live token for both tasks"; exit 1; }
echo "live tokens: in project ${tok_p:0:8}…, no project ${tok_n:0:8}…"

echo "== gateway"
(cd "$here" && go build -o "$work/" ./cmd/sandbox-gateway)
umask 077
node=$(sed -E 's|.*@([^/]*)/.*|\1|' "$state/manager-db-url")
sed -n 's/^DATABASE_URL=//p' "$state/backend.env" | sed "s|@multica-pg:5432|@$node|" >"$work/multica-url"
mpsql "CREATE SCHEMA $schema"
echo "$(cat "$state/manager-db-url")&search_path=$schema" >"$work/db-url"
mpsql "CREATE TABLE $schema.llm_key (email text NOT NULL, key text NOT NULL)"
set -a
# shellcheck disable=SC1091
. "$gitlab_state/env"
set +a
GATEWAY_KEYS_DATABASE_URL_FILE=$work/db-url GATEWAY_MULTICA_DATABASE_URL_FILE=$work/multica-url \
	GATEWAY_LISTEN=$gw "$work/sandbox-gateway" >"$work/audit.jsonl" 2>"$work/gateway.log" &
gwpid=$!
for _ in $(seq 50); do curl -fsS "http://$gw/healthz" >/dev/null 2>&1 && break; sleep 0.2; done
grep -h 'serving git' "$work/gateway.log" | jq -c '{msg, gitlab, repo_host}'

# g TOKEN ARGS...: git with the credential helper the README documents and
# no user configuration.
g() {
	MULTICA_TOKEN=$1 GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 \
		GIT_AUTHOR_NAME=agent GIT_AUTHOR_EMAIL=agent@dev.test GIT_COMMITTER_NAME=agent GIT_COMMITTER_EMAIL=agent@dev.test \
		git -c credential.helper='!f() { echo username=task; echo "password=$MULTICA_TOKEN"; }; f' "${@:2}"
}
# step NAME CMD...: run, print the output and the exit status.
step() {
	printf '\n$ %s\n' "$1"
	shift
	set +e
	"$@" 2>&1 | sed 's/^/  /'
	printf '  exit %s\n' "${PIPESTATUS[0]}"
	set -e
}
base=http://$gw/git
branch=agent/live-$run
step "clone sandbox-dev/app-a (in the project)" g "$tok_p" clone "$base/sandbox-dev/app-a.git" "$work/a"
echo "live check $run" >"$work/a/live-$run.txt"
g "" -C "$work/a" add . && g "" -C "$work/a" commit -qm "live check $run"
step "push HEAD:$branch" g "$tok_p" -C "$work/a" push origin "HEAD:$branch"
# 2 MB of noise: over http.postBuffer, so git probes, then sends chunked.
head -c 2000000 /dev/urandom >"$work/a/noise-$run.bin"
g "" -C "$work/a" add . && g "" -C "$work/a" commit -qm "noise $run"
step "push HEAD:$branch again, 2 MB (chunked)" g "$tok_p" -C "$work/a" push origin "HEAD:$branch"
step "push HEAD:main" g "$tok_p" -C "$work/a" push origin HEAD:main
step "clone sandbox-dev/app-b (not in the project)" g "$tok_p" clone "$base/sandbox-dev/app-b.git" "$work/b"
step "clone sandbox-dev/app-a from the task whose issue has no project" g "$tok_n" clone "$base/sandbox-dev/app-a.git" "$work/c"

# mcp TOKEN METHOD PARAMS: one JSON-RPC call; prints the result or error.
mcp() {
	curl -sS -X POST "http://$gw/mcp" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
		-H 'Accept: application/json, text/event-stream' -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$2\",\"params\":$3}"
}
tool() { mcp "$1" tools/call "{\"name\":\"$2\",\"arguments\":$3}" | jq -r '.result | (if .isError then "isError: " else "" end) + .content[0].text'; }
printf '\n$ MCP initialize, tools/list\n'
mcp "$tok_p" initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"live","version":"0"}}' | jq -c '.result | {protocolVersion, serverInfo}' | sed 's/^/  /'
mcp "$tok_p" tools/list '{}' | jq -c '[.result.tools[].name]' | sed 's/^/  /'
printf '\n$ MCP create_merge_request from %s\n' "$branch"
tool "$tok_p" create_merge_request "{\"repo\":\"sandbox-dev/app-a\",\"source_branch\":\"$branch\",\"title\":\"Live check $run\"}" >"$work/mr.json"
jq -c '{iid, state, source_branch, target_branch, web_url}' "$work/mr.json" | sed 's/^/  /' || sed 's/^/  /' "$work/mr.json"
iid=$(jq -r .iid "$work/mr.json")
printf '\n$ MCP create_merge_request from main\n'
tool "$tok_p" create_merge_request '{"repo":"sandbox-dev/app-a","source_branch":"main","title":"x"}' | sed 's/^/  /'
printf '\n$ MCP get_pipeline_status of !%s until it ends\n' "$iid"
for i in $(seq 60); do
	tool "$tok_p" get_pipeline_status "{\"repo\":\"sandbox-dev/app-a\",\"merge_request_iid\":$iid}" >"$work/pipeline.json"
	st=$(jq -r '.pipeline.status // "none"' "$work/pipeline.json" 2>/dev/null || echo error)
	printf '  +%ss %s\n' "$((i * 5 - 5))" "$st"
	case "$st" in success | failed | canceled | error) break ;; esac
	sleep 5
done
jq -c '.pipeline | {id, status, ref, jobs: [.jobs[] | {name, status}]}' "$work/pipeline.json" | sed 's/^/  /'
printf '\n$ MCP get_merge_request !%s\n' "$iid"
tool "$tok_p" get_merge_request "{\"repo\":\"sandbox-dev/app-a\",\"iid\":$iid}" | jq -c '{iid, state, detailed_merge_status, head_pipeline}' | sed 's/^/  /'
printf '\n$ MCP get_pipeline_status of sandbox-dev/app-b main (not in the project)\n'
tool "$tok_p" get_pipeline_status '{"repo":"sandbox-dev/app-b","branch":"main"}' | sed 's/^/  /'

printf '\naudit\n'
jq -c 'del(.time, .level, .duration_ms)' "$work/audit.jsonl" | sed 's/^/  /'
if grep -qF -e "$tok_p" -e "$tok_n" -e "$(cat "$GATEWAY_GITLAB_TOKEN_FILE")" "$work/audit.jsonl" "$work/gateway.log"; then
	echo "FAIL: a token is in the gateway's output"
	exit 1
fi
echo "the gateway's output carries no token"
