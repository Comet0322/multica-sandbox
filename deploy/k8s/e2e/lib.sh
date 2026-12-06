# Shared by scenarios.sh and smoke.sh: a manager on this host against a
# namespace with a Multica v0.11.0 backend in it, creating real pods there with
# the given kubeconfig. See README.md for the settings.
#
# Each run signs in a bot account of its own (e2e-<run>@<domain>), so it serves
# only the workspaces it creates, keeps its dispatch record in a database of
# its own, and on exit stops its manager, deletes every pod the manager
# labelled, archives its agents and deletes its workspaces and its database.

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../../.." && pwd)
devstate=${E2E_DEV_STATE:-$("$root/deploy/k8s/dev/state-dir.sh")}
API=${E2E_API:-http://127.0.0.1:18080}
export KUBECONFIG=${E2E_KUBECONFIG:-$devstate/dev-user.kubeconfig}
[ -r "$KUBECONFIG" ] || {
	echo "no kubeconfig at $KUBECONFIG (set E2E_KUBECONFIG, or run deploy/k8s/dev/up.sh)" >&2
	exit 2
}
NS=${E2E_NAMESPACE:-$(kubectl config view --minify -o jsonpath='{..namespace}')}
NS=${NS:-default}
code=${E2E_CODE:-}
if [ -z "$code" ] && [ -f "$devstate/backend.env" ]; then
	code=$(sed -n 's/^MULTICA_DEV_VERIFICATION_CODE=//p' "$devstate/backend.env")
fi
[ -n "$code" ] || {
	echo "set E2E_CODE to the backend's MULTICA_DEV_VERIFICATION_CODE" >&2
	exit 2
}
image=${E2E_POD_IMAGE:-multica-sandbox-pod:kube-fake}
pull=${E2E_PULL_POLICY:-Never}
pod_port=${E2E_POD_PORT:-8796}
admin_port=${E2E_ADMIN_PORT:-8797}
if [ -n "${E2E_MANAGER_URL:-}" ]; then
	manager_url=$E2E_MANAGER_URL
else
	# kind's pods reach the host at the kind network's gateway.
	gw=$(docker network inspect kind -f '{{range .IPAM.Config}}{{if .Gateway}}{{.Gateway}} {{end}}{{end}}' | tr ' ' '\n' | grep -m1 '\.')
	manager_url=http://$gw:$pod_port
fi
ADMIN=http://127.0.0.1:$admin_port
# The MCP echo server of the skills-and-mcp scenario runs on this host beside
# the manager, so the pods reach it the same way (on the sandbox service's
# kind deployment its runtime's egress must allow this port, README.md).
mcp_port=${E2E_MCP_PORT:-8798}
mcp_url=${E2E_MCP_URL:-${manager_url%:*}:$mcp_port/mcp}
# The Deployment that owns the pods (SANDBOX_POD_OWNER), when the kubeconfig
# may read it; the kind namespace has sandbox-e2e-owner (deploy/k8s/dev).
owner=${E2E_OWNER_DEPLOYMENT-sandbox-e2e-owner}
if [ -n "$owner" ] && ! kubectl get deployment "$owner" >/dev/null 2>&1; then owner=""; fi
LABEL=app.kubernetes.io/managed-by=sandbox-manager
# With E2E_SANDBOX_SERVICE_URL the manager takes its pods from the sandbox
# service (its kind deployment) instead of creating them: E2E_SANDBOX_SERVICE_KEY_FILE
# is the manager's client key there, E2E_SANDBOX_SERVICE_RUNTIME its runtime.
remote=${E2E_SANDBOX_SERVICE_URL:-}
REMOTE_LABEL=app.kubernetes.io/managed-by=sandbox-service,sandbox-service/runtime=${E2E_SANDBOX_SERVICE_RUNTIME:-multica}
# The service owns its pods and their template: no owner Deployment here.
[ -z "$remote" ] || owner=""
run=${E2E_RUN:-$(date +%H%M%S)$((RANDOM % 90 + 10))}
state=${E2E_STATE:-${TMPDIR:-/tmp}/sandbox-e2e-$run}
mkdir -p "$state"
chmod 700 "$state"
k() { kubectl -n "$NS" "$@"; }
# adminctl runs kubectl with a context that may do more than the manager's
# kubeconfig: delete the stand-in owner Deployment, or reach the kind
# namespace's Postgres. admin is that context, empty when there is none.
adminctl() { KUBECONFIG=${E2E_ADMIN_KUBECONFIG:-$HOME/.kube/config} kubectl "$@"; }
admin=${E2E_ADMIN_CONTEXT:-}
if [ -z "$admin" ] && adminctl config get-contexts -o name 2>/dev/null | grep -qx kind-sandbox-dev; then admin=kind-sandbox-dev; fi

# The dispatch record: E2E_DATABASE_URL as given, else a database of this run's
# own on the kind namespace's Postgres (deploy/k8s/dev/manager-db.sh), dropped
# at teardown. The payload key is the run's own.
run_db=""
if [ -n "${E2E_DATABASE_URL:-}" ]; then
	(umask 077 && printf '%s' "$E2E_DATABASE_URL" >"$state/database-url")
elif [ -f "$devstate/manager-db-url" ] && [ -n "$admin" ]; then
	run_db=sandbox_e2e_$run
	(umask 077 && sed "s|/sandbox_manager?|/$run_db?|" "$devstate/manager-db-url" >"$state/database-url")
else
	echo "set E2E_DATABASE_URL, or run deploy/k8s/dev/up.sh for a database in the kind namespace" >&2
	exit 2
fi
(umask 077 && openssl rand -base64 32 >"$state/payload-key")
# pg runs SQL as the kind namespace's Postgres superuser.
pg() { adminctl --context "$admin" -n "$NS" exec -i multica-pg-0 -- psql -U multica -d multica -v ON_ERROR_STOP=1 -qtA "$@"; }

step() { printf '\n== %s\n' "$*"; }
passed=()
pass() {
	passed+=("$1")
	echo "PASS: $1"
}
fail() {
	echo "FAIL: $*" >&2
	[ -f "$state/manager.log" ] && tail -n 40 "$state/manager.log" >&2
	curl -fsS "$ADMIN/v1/inventory" 2>/dev/null | jq -c '{pods: [.pods[] | {name, phase, kind, workspace_id, key, task_id}], workspaces: [.workspaces[] | {slug, queued, occupied_pods}]}' >&2
	exit 1
}
# wait_for DESCRIPTION SECONDS COMMAND...: run COMMAND every 2s until it
# succeeds.
wait_for() {
	local what=$1 secs=$2
	shift 2
	for _ in $(seq $((secs / 2))); do
		"$@" >/dev/null 2>&1 && return 0
		sleep 2
	done
	fail "timed out waiting for $what"
}

# sbx METHOD PATH calls the sandbox service as the manager's client.
sbx() { curl -fsS -X "$1" "$remote/v1$2" -H "OPEN-SANDBOX-API-KEY: $(cat "$E2E_SANDBOX_SERVICE_KEY_FILE")"; }
# run_sandboxes prints this run's sandboxes in the sandbox service: ID and state.
run_sandboxes() {
	local filter
	filter=$(jq -rn --arg v "e2e-$run" '"sandbox-manager/instance=\($v)" | @uri')
	sbx GET "/sandboxes?pageSize=200&metadata=$filter" | jq -r '.items[] | "\(.id) \(.status.state)"'
}
# sandbox_state and sandbox_generation read one sandbox of this run.
sandbox_state() { sbx GET "/sandboxes/$1" 2>/dev/null | jq -r '.status.state // empty'; }
sandbox_generation() { sbx GET "/sandboxes/$1" 2>/dev/null | jq -r '.extensions.generation // empty'; }
sandbox_paused() { [ "$(sandbox_state "$1")" = Paused ]; }
# A sandbox lives until its delete is asked for (Stopping) or it ends.
sandbox_live() { case $1 in Pending | Running | Pausing | Paused | Resuming) return 0 ;; esac; return 1; }

# managed_pods prints the names of the manager's pods: in remote mode, its
# live sandboxes (a pod's name in the manager is its sandbox ID).
managed_pods() {
	if [ -n "$remote" ]; then
		local id st
		run_sandboxes | while read -r id st; do sandbox_live "$st" && echo "$id"; done
		return 0
	fi
	k get pods -l "$LABEL" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}
no_managed_pods() { [ -z "$(managed_pods)" ]; }
pod_exists() {
	if [ -n "$remote" ]; then
		sandbox_live "$(sbx GET "/sandboxes/$1" 2>/dev/null | jq -r '.status.state // empty')"
		return
	fi
	k get pod "$1" >/dev/null 2>&1
}
pod_gone() { ! pod_exists "$1"; }
# delete_managed_pods deletes every pod of the manager's and waits until they
# are gone; in remote mode, every sandbox of this run.
delete_managed_pods() {
	if [ -n "$remote" ]; then
		local id st n=0
		while read -r id st; do
			[ "$st" = Terminated ] || { sbx DELETE "/sandboxes/$id" >/dev/null && n=$((n + 1)); }
		done < <(run_sandboxes)
		for _ in $(seq 60); do no_managed_pods && break; sleep 2; done
		echo "deleted $n sandboxes in the sandbox service"
		return
	fi
	k delete pods -l "$LABEL" --wait=true --timeout=120s 2>&1 | tail -n 1
}

# Templates: the dev template with this run's image and manager address, and
# one whose image does not exist.
template() {
	sed -e "s|@MANAGER_URL@|$manager_url|" -e "s|image: multica-sandbox-pod:kube-fake|image: $1|" \
		-e "s|imagePullPolicy: Never|imagePullPolicy: $pull|" "$root/deploy/k8s/dev/pod.yaml"
}

# --- manager -----------------------------------------------------------------

manager=""
# start_manager [NAME=VALUE...]: start the manager with the base settings and
# these, and wait until its admin API answers.
start_manager() {
	launch_manager "$state/manager.log" "$@"
	manager=$!
	wait_for "the manager's admin API" 30 curl -fsS "$ADMIN/v1/inventory"
}
# launch_manager LOG [NAME=VALUE...]: start a manager with the base settings
# and these in the background, its output appended to LOG; $! is its PID.
launch_manager() {
	local log=$1
	shift
	[ -x "$state/sandbox-manager" ] || (cd "$root" && go build -o "$state/sandbox-manager" ./cmd/sandbox-manager)
	(
		export MULTICA_SERVER_URL=$API \
			SANDBOX_POOL_TOKEN_FILE=$state/pool-token \
			SANDBOX_DATABASE_URL_FILE=$state/database-url \
			SANDBOX_PAYLOAD_KEY_FILE=$state/payload-key \
			SANDBOX_POD_TEMPLATE=$state/pod.yaml \
			SANDBOX_NAMESPACE=$NS \
			SANDBOX_MANAGER_NAME="E2E $run" \
			SANDBOX_RUNTIMES=pool,clean \
			SANDBOX_PROVIDERS=claude \
			SANDBOX_MAX_PODS=4 \
			SANDBOX_WARM_PODS=1 \
			SANDBOX_POD_START_TIMEOUT=60s \
			SANDBOX_POOL_SYNC_INTERVAL=5s \
			SANDBOX_POOL_RECONCILE_INTERVAL=5s \
			SANDBOX_WORKSPACE_OVERRIDES_FILE=$state/overrides.yaml \
			SANDBOX_MANAGER_LISTEN=0.0.0.0:$pod_port \
			SANDBOX_POOL_ADMIN_LISTEN=127.0.0.1:$admin_port \
			SANDBOX_AUDIT_FILE=$state/audit.jsonl
		[ -n "$owner" ] && export SANDBOX_POD_OWNER=deployment/$owner
		if [ -n "$remote" ]; then
			export SANDBOX_SERVICE_URL=$remote SANDBOX_SERVICE_KEY_FILE=$E2E_SANDBOX_SERVICE_KEY_FILE \
				SANDBOX_SERVICE_RUNTIME=${E2E_SANDBOX_SERVICE_RUNTIME:-multica} SANDBOX_SERVICE_INSTANCE=e2e-$run
		fi
		for kv in "$@"; do export "${kv?}"; done
		exec "$state/sandbox-manager"
	) >>"$log" 2>&1 &
}
stop_manager() {
	[ -n "$manager" ] || return 0
	kill "$manager" 2>/dev/null || true
	wait "$manager" 2>/dev/null || true
	manager=""
}
# crash_manager: kill the manager outright, as a node failure would.
crash_manager() {
	[ -n "$manager" ] || return 0
	kill -KILL "$manager" 2>/dev/null || true
	wait "$manager" 2>/dev/null || true
	manager=""
}
dispatch() { curl -fsS "$ADMIN/v1/dispatch"; }
# task_state TASK: the task's state on the dispatch page (starting, running,
# ended), empty when the manager does not show it.
task_state() { dispatch | jq -r --arg t "$1" '[.workspaces[].tasks[]? | select(.id == $t)][0].state // empty'; }
# reload: make the manager read the overrides file again at once.
reload() { kill -HUP "$manager"; }
# overrides YAML: write the overrides file (keys are this run's slugs a and
# b) and reload it.
overrides() {
	printf '%s\n' "$1" | sed -E "s/^(a|b):/e2e-$run-\1:/" >"$state/overrides.yaml"
	[ -n "$manager" ] && reload
	sleep 2
}

inventory() { curl -fsS "$ADMIN/v1/inventory"; }
leases() { curl -fsS "$ADMIN/v1/leases"; }
# lease_pod TASK prints the name of the pod that ran TASK.
lease_pod() {
	local id
	id=$(leases | jq -r --arg t "$1" '[.[] | select(.task_id == $t)][0].pod_id // empty')
	[ -n "$id" ] || fail "no lease of task $1"
	grep -m1 "^$id " "$state/pod-ids" | cut -d' ' -f2 | grep . || fail "pod $id of task $1 was not seen"
}
# phase_of POD prints the pod's phase in the manager's inventory.
phase_of() { inventory | jq -r --arg n "$1" '.pods[] | select(.name == $n) | .phase'; }
pod_in_phase() { [ "$(phase_of "$1")" = "$2" ]; }

# Every pod name, IP and manager ID seen during the run, for the privacy check
# and lease_pod (a pod's ID stays in the leases after it is deleted).
watch_pods() {
	# Runs in the background, through manager restarts: no errexit.
	set +e
	while :; do
		if [ -n "$remote" ]; then
			adminctl get pods -A -l "$REMOTE_LABEL" -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP}{"\n"}{end}' 2>/dev/null >>"$state/pods-seen"
		fi
		k get pods -l "$LABEL" -o jsonpath='{range .items[*]}{.metadata.name} {.status.podIP}{"\n"}{end}' 2>/dev/null >>"$state/pods-seen"
		curl -fsS "$ADMIN/v1/inventory" 2>/dev/null | jq -r '.pods[] | "\(.id) \(.name)"' >>"$state/pod-ids" 2>/dev/null
		sleep 1
	done
}

# --- Multica -----------------------------------------------------------------

login() {
	curl -fsS -X POST "$API/auth/send-code" -H 'Content-Type: application/json' -d "{\"email\":\"$1\"}" >/dev/null
	curl -fsS -X POST "$API/auth/verify-code" -H 'Content-Type: application/json' \
		-d "{\"email\":\"$1\",\"code\":\"$code\"}" | jq -r .token
}
# call METHOD PATH [BODY]: the backend's API as the bot, in workspace $ws.
call() {
	curl -fsS -X "$1" "$API$2" -H "Authorization: Bearer $jwt" -H "X-Workspace-ID: $ws" \
		-H 'Content-Type: application/json' ${3:+-d "$3"}
}
# bot_account SLUG...: sign in this run's bot, create its workspaces (IDs in
# the array workspaces, in order) and write its PAT for the manager.
bot_account() {
	jwt=$(login "e2e-$run@${E2E_EMAIL_DOMAIN:-dev.test}")
	[ -n "$jwt" ] && [ "$jwt" != null ] || fail "could not sign in the bot"
	workspaces=()
	local slug
	for slug in "$@"; do
		workspaces+=("$(curl -fsS -X POST "$API/api/workspaces" -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
			-d "{\"name\":\"e2e $run $slug\",\"slug\":\"e2e-$run-$slug\"}" | jq -r .id)")
	done
	(umask 077 && curl -fsS -X POST "$API/api/tokens" -H "Authorization: Bearer $jwt" -H 'Content-Type: application/json' \
		-d '{"name":"sandbox-e2e"}' | jq -j .token >"$state/pool-token")
}
# runtime KIND [PROVIDER]: wait for the manager's runtime of KIND (pool or
# clean) for PROVIDER (default claude) in $ws and print its ID.
runtime() {
	local sel='.daemon_id | endswith("-clean") | not' provider=${2:-claude}
	[ "$1" = clean ] && sel='.daemon_id | endswith("-clean")'
	rt_present() { call GET /api/runtimes | jq -e "[.[] | select(.provider == \"$provider\" and ($sel))] | length > 0" >/dev/null; }
	wait_for "the manager's $1 $provider runtime in $ws" 60 rt_present
	call GET /api/runtimes | jq -r "[.[] | select(.provider == \"$provider\" and ($sel))][0].id"
}
# make_agent NAME RUNTIME [ENV_JSON]: create an agent on RUNTIME in $ws.
make_agent() {
	local id env=${3:-}
	[ -n "$env" ] || env='{}'
	id=$(call POST /api/agents "{\"name\":\"$1-$run\",\"runtime_id\":\"$2\",\"visibility\":\"workspace\",\"max_concurrent_tasks\":10,\"custom_env\":$env}" | jq -r .id)
	# Recorded in a file: callers run this in a command substitution.
	echo "$ws $id" >>"$state/agents"
	echo "$id"
}
# new_issue TITLE AGENT: create an issue in $ws assigned to AGENT, which
# queues a task, and print its ID.
new_issue() {
	call POST /api/issues "{\"title\":\"$1\",\"assignee_type\":\"agent\",\"assignee_id\":\"$2\"}" | jq -r .id
}
# assign ISSUE AGENT: hand the issue to another agent, which queues its task.
assign() { call PUT "/api/issues/$1" "{\"assignee_type\":\"agent\",\"assignee_id\":\"$2\"}" >/dev/null; }
# comment ISSUE TEXT: comment as the bot, which queues the issue's agent again.
comment() { call POST "/api/issues/$1/comments" "{\"content\":\"$2\"}" >/dev/null; }
# tasks ISSUE: the issue's tasks as JSON lines {id,status,error}, oldest first.
tasks() { call GET "/api/issues/$1/task-runs" | jq -c 'sort_by(.created_at) | .[] | {id, status, error}'; }
# wait_tasks ISSUE N STATUS SECONDS: wait until the issue's Nth task is in
# STATUS, and print its ID.
wait_tasks() {
	local issue=$1 n=$2 want=$3 secs=$4 st=""
	for _ in $(seq $((secs / 2))); do
		st=$(tasks "$issue" | jq -rs --argjson n "$n" 'if length >= $n then .[$n-1].status else "" end')
		[ "$st" = "$want" ] && tasks "$issue" | jq -rs --argjson n "$n" '.[$n-1].id' && return 0
		case "$st" in completed | failed | cancelled) fail "task $n of issue $issue ended $st, want $want: $(tasks "$issue" | jq -rs --argjson n "$n" '.[$n-1].error')" ;; esac
		sleep 2
	done
	fail "task $n of issue $issue is '$st' after ${secs}s, want $want"
}
# task_error ISSUE N: the Nth task's error.
task_error() { tasks "$1" | jq -rs --argjson n "$2" '.[$n-1].error // ""'; }
# last_comment ISSUE: the fake agent's latest comment on ISSUE.
last_comment() { call GET "/api/issues/$1/comments" | jq -r '.[]? | .content' | grep '^sandbox-fake: agent ran' | tail -n 1; }

# --- skills and MCP servers ------------------------------------------------------

# create_skill NAME CONTENT: a workspace skill in $ws; prints its ID.
create_skill() {
	call POST /api/skills "$(jq -nc --arg n "$1" --arg c "$2" '{name: $n, description: "e2e skill", content: $c}')" | jq -r .id
}
# bind_skill AGENT SKILL: give the skill to the agent (a skill in the library reaches nobody).
bind_skill() { call POST "/api/agents/$1/skills/add" "{\"skill_ids\":[\"$2\"]}" >/dev/null; }
# create_mcp_server NAME CONFIG_JSON: an MCP server in $ws's library, as the
# object under a name in mcpServers; prints its ID. Its config is write-only:
# Multica never shows it again.
create_mcp_server() {
	call POST "/api/workspaces/$ws/mcp-servers" "$(jq -nc --arg n "$1" --argjson c "$2" '{name: $n, config: $c}')" | jq -r .id
}
# bind_mcp AGENT SERVER: give the server to the agent.
bind_mcp() { call POST "/api/agents/$1/mcp-servers" "{\"server_id\":\"$2\"}" >/dev/null; }

# start_mcp_echo: run deploy/fake/mcp-echo on this host, behind a bearer secret
# of this run's own (in $mcp_secret and $state/mcp-secret), and wait until it
# answers.
mcpecho=""
start_mcp_echo() {
	[ -n "$mcpecho" ] && return 0
	mcp_secret=$(openssl rand -hex 16)
	(umask 077 && printf '%s' "$mcp_secret" >"$state/mcp-secret")
	(cd "$root" && go build -o "$state/mcp-echo" ./deploy/fake/mcp-echo)
	MCP_ECHO_SECRET_FILE=$state/mcp-secret MCP_ECHO_LISTEN=0.0.0.0:$mcp_port "$state/mcp-echo" >>"$state/mcp-echo.log" 2>&1 &
	mcpecho=$!
	mcp_up() { curl -fsS -H "Authorization: Bearer $mcp_secret" -d '{"jsonrpc":"2.0","id":1,"method":"ping"}' "http://127.0.0.1:$mcp_port/mcp"; }
	wait_for "the MCP echo server on port $mcp_port" 20 mcp_up
}
stop_mcp_echo() {
	[ -n "$mcpecho" ] || return 0
	kill "$mcpecho" 2>/dev/null || true
	wait "$mcpecho" 2>/dev/null || true
	mcpecho=""
}
# each_pod COMMAND: run COMMAND NAMESPACE POD for every pod of the manager's
# (the kind namespace's, or the sandbox service's).
each_pod() {
	if [ -n "$remote" ]; then
		adminctl --context "$admin" get pods -A -l "$REMOTE_LABEL" -o jsonpath='{range .items[*]}{.metadata.namespace} {.metadata.name}{"\n"}{end}'
	else
		adminctl --context "$admin" -n "$NS" get pods -l "$LABEL" -o jsonpath='{range .items[*]}{.metadata.namespace} {.metadata.name}{"\n"}{end}'
	fi | while read -r n p; do "$1" "$n" "$p"; done || true
}
# pod_logs and pod_files_with_secret (the files under the pod's HOME that hold
# the MCP secret), through the admin context: the manager's own kubeconfig may
# not read logs or exec.
pod_logs() { adminctl --context "$admin" -n "$1" logs "$2" --all-containers; }
pod_skill_file() {
	adminctl --context "$admin" -n "$1" exec "$2" -- find /home/pod/workspaces -path '*/.claude/skills/e2e-skill/SKILL.md' 2>/dev/null || true
}
pod_files_with_secret() {
	adminctl --context "$admin" -n "$1" exec -i "$2" -- sh -c 'grep -rlF -f - /home/pod 2>/dev/null' <<<"$mcp_secret" | sed "s|^|$2:|" || true
}

# --- the locked deployment (deploy/locked) ---------------------------------------

locked_ns=${E2E_LOCKED_NAMESPACE:-sandbox-locked}
lk() { adminctl --context "$admin" -n "$locked_ns" "$@"; }
GATEWAY=app.kubernetes.io/name=multica-sandbox-gateway
# member_key EMAIL [KEY]: as the administrator, set the member's row in the
# key table the gateway reads (deploy/company/sql/llm-keys.sql, database
# llm_keys), or delete it without KEY. The key goes in on stdin.
member_key() {
	if [ -n "${2:-}" ]; then
		printf "INSERT INTO llm_key (email, key) VALUES ('%s', '%s') ON CONFLICT ((lower(btrim(email)))) DO UPDATE SET key = excluded.key, updated_at = now();\n" "$1" "$2"
	else
		printf "DELETE FROM llm_key WHERE lower(btrim(email)) = lower('%s');\n" "$1"
	fi | lk exec -i postgres-0 -- psql -U postgres -d llm_keys -v ON_ERROR_STOP=1 -qAt
}
# delete_gateway_replica SINCE: delete one gateway pod (its default grace)
# and keep its log since SINCE, until it ends, in
# $state/gateway-deleted-<pod>.log; print the pod's name.
delete_gateway_replica() {
	local pod
	pod=$(lk get pods -l "$GATEWAY" --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}')
	[ -n "$pod" ] || fail "no gateway replica runs"
	lk logs -f "$pod" --since-time="$1" >"$state/gateway-deleted-$pod.log" 2>&1 &
	sleep 1
	lk delete pod "$pod" --wait=false >/dev/null
	echo "$pod"
}
# gateway_logs SINCE: the log of every gateway replica since SINCE, the
# replicas deleted during the run included.
gateway_logs() {
	cat "$state"/gateway-deleted-*.log 2>/dev/null || true
	lk logs -l "$GATEWAY" --since-time="$1" --tail=-1 --max-log-requests=10
}

# --- teardown ----------------------------------------------------------------

teardown() {
	set +eu
	[ -n "${watcher:-}" ] && kill "$watcher" 2>/dev/null
	stop_mcp_echo
	stop_manager
	step "teardown"
	delete_managed_pods
	local w a n=0
	while read -r w a; do
		ws=$w call POST "/api/agents/$a/archive" >/dev/null 2>&1 && n=$((n + 1))
	done < <(cat "$state/agents" 2>/dev/null)
	echo "archived $n agents"
	if [ "${KEEP:-}" != 1 ]; then
		for w in "${workspaces[@]:-}"; do
			[ -n "$w" ] || continue
			curl -fsS -X DELETE "$API/api/workspaces/$w" -H "Authorization: Bearer $jwt" >/dev/null 2>&1
		done
		echo "deleted workspaces ${workspaces[*]}"
		if [ -n "$run_db" ]; then
			echo "DROP DATABASE IF EXISTS $run_db WITH (FORCE);" | pg && echo "dropped database $run_db"
		fi
	fi
	left=$(managed_pods)
	[ -z "$left" ] && echo "no pods left" || echo "pods left: $left" >&2
	echo "state and manager log: $state"
}

# preflight: the namespace must hold no pod of another manager, which this one
# would take over.
preflight() {
	k auth can-i create pods >/dev/null || fail "the kubeconfig may not create pods in $NS"
	curl -fsS "$API/health" >/dev/null || fail "no Multica backend at $API"
	no_managed_pods || fail "namespace $NS already has managed pods (another manager?): $(managed_pods | tr '\n' ' ')"
	! curl -fsS -o /dev/null "$ADMIN/v1/inventory" 2>/dev/null || fail "something already listens on $ADMIN"
	if [ -n "$run_db" ]; then
		echo "CREATE DATABASE $run_db OWNER sandbox_manager;" | pg || fail "could not create the run's database $run_db"
	fi
	echo "namespace $NS, kubeconfig $KUBECONFIG, backend $API, pods reach the manager at $manager_url, pods owned by ${owner:-nothing}, database ${run_db:-from E2E_DATABASE_URL}, run $run"
}

# privacy: no pod name, IP or hostname of the run reaches Multica, in any
# workspace's runtimes, issues, comments, task runs or task messages.
privacy() {
	step "privacy: no pod name, hostname or IP in Multica"
	local out=$state/multica-dump w i t x names ips n
	: >"$out"
	for w in "${workspaces[@]}"; do
		ws=$w
		call GET /api/runtimes >>"$out"
		for i in $(call GET "/api/issues?limit=200" | jq -r '(.issues // .)[] | .id'); do
			call GET "/api/issues/$i" >>"$out"
			call GET "/api/issues/$i/comments" >>"$out"
			call GET "/api/issues/$i/task-runs" >>"$out"
			for t in $(call GET "/api/issues/$i/task-runs" | jq -r '.[].id'); do
				call GET "/api/tasks/$t/messages" >>"$out" 2>/dev/null || true
			done
		done
	done
	names=$(awk '{print $1}' "$state/pods-seen" | sort -u)
	ips=$(awk 'NF > 1 {print $2}' "$state/pods-seen" | sort -u)
	n=$(echo "$names" | grep -c . || true)
	[ "$n" -gt 0 ] || fail "no pods were seen"
	for x in $names $ips; do
		grep -qwF "$x" "$out" && fail "Multica shows $x"
	done
	grep -q 'sandbox-fake: agent ran in sandbox ' "$out" || fail "no agent comment names the neutral hostname"
	grep -oE 'agent ran in [^ ]+' "$out" | sort -u | grep -vx 'agent ran in sandbox' && fail "an agent ran on another hostname"
	note=""
	if [ -s "$state/mcp-secret" ]; then
		grep -qF "$(cat "$state/mcp-secret")" "$out" && fail "Multica shows the MCP server's secret"
		note="; the MCP server's secret appears nowhere"
	fi
	pass "privacy: none of $n pod names or $(echo "$ips" | grep -c .) pod IPs appear in $(wc -c <"$out") bytes of Multica's runtimes, issues, comments, task runs and messages; agents saw the hostname 'sandbox'$note"
}
