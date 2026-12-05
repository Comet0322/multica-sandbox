#!/usr/bin/env bash
# Prototype for identity.md: start one task of each kind Multica v0.11 queues,
# as a member who is not the runtime's owner, read each live task's mat_ token
# from its pod, and resolve token -> task -> issue, project, member with the
# gateway's query (gateway/multica). Read-only on Multica's database.
#
#   PODS=7 STATE=<.state> deploy/k8s/dev/manager.sh &   # first, in another shell
#   .scratch/full-path-and-gateway/identity-proto.sh run      # start the tasks, print the table
#   .scratch/full-path-and-gateway/identity-proto.sh cleanup  # cancel the tasks, archive the agent
#
# One live token is written to $OUT/live-token (mode 600) for the gateway's
# live check. Tokens are never printed whole.
set -euo pipefail
state=${STATE:-deploy/k8s/dev/.state}
out=${OUT:-/tmp/gateway-identity}
api=http://127.0.0.1:18080
ns=multica-sandbox
code=$(sed -n 's/^MULTICA_DEV_VERIFICATION_CODE=//p' "$state/backend.env")
ws=$(cat "$state/workspace")
mkdir -p "$out"

psql() { kubectl --context kind-sandbox-dev -n "$ns" exec -i multica-pg-0 -- psql -U multica -d multica -v ON_ERROR_STOP=1 -P pager=off "$@"; }
# login EMAIL prints a JWT, kept in $out: sign-in codes are rate limited.
login() {
	local f="$out/jwt-$1"
	if [ ! -s "$f" ]; then
		curl -fsS -X POST "$api/auth/send-code" -H 'Content-Type: application/json' -d "{\"email\":\"$1\"}" >/dev/null
		curl -fsS -X POST "$api/auth/verify-code" -H 'Content-Type: application/json' -d "{\"email\":\"$1\",\"code\":\"$code\"}" |
			jq -j .token | (umask 077 && cat >"$f")
	fi
	cat "$f"
}
# as JWT METHOD PATH [BODY]
as() { curl -fsS -X "$2" "$api$3" -H "Authorization: Bearer $1" -H "X-Workspace-ID: $ws" -H 'Content-Type: application/json' ${4:+-d "$4"}; }

member_email=gw-member@dev.test

main() {
case "${1:-run}" in
run | cleanup)
	owner=$(login pool-bot@dev.test)
	member=$(login "$member_email")
	;;
esac
case "${1:-run}" in
run)
	run=$(date +%H%M%S)
	if inv=$(as "$owner" POST "/api/workspaces/$ws/members" "{\"email\":\"$member_email\",\"role\":\"member\"}" 2>/dev/null | jq -r .id); then
		as "$member" POST "/api/invitations/$inv/accept" >/dev/null
	fi
	rt=$(as "$owner" GET /api/runtimes | jq -r '[.[] | select(.provider == "claude" and (.daemon_id | endswith("-clean") | not))][0].id')
	agent=$(as "$owner" POST /api/agents "{\"name\":\"gw-proto-$run\",\"runtime_id\":\"$rt\",\"visibility\":\"workspace\",\"max_concurrent_tasks\":10,\"custom_env\":{\"SANDBOX_FAKE_SLEEP\":\"900\"}}" | jq -r .id)
	echo "$agent" >"$out/agent"
	project=$(as "$member" POST /api/projects "{\"title\":\"gw-proto $run\"}" | jq -r .id)
	echo "agent $agent, project $project, member $member_email"

	# 1. issue assignment, on an issue in the project
	as "$member" POST /api/issues "{\"title\":\"assign $run\",\"project_id\":\"$project\",\"assignee_type\":\"agent\",\"assignee_id\":\"$agent\"}" >/dev/null
	# 2. a comment that mentions the agent, on an issue with no assignee and no project
	issue2=$(as "$member" POST /api/issues "{\"title\":\"comment $run\"}" | jq -r .id)
	as "$member" POST "/api/issues/$issue2/comments" "{\"content\":\"[@gw-proto-$run](mention://agent/$agent) please look\"}" >/dev/null
	# 3. chat
	chat=$(as "$member" POST /api/chat/sessions "{\"agent_id\":\"$agent\",\"title\":\"chat $run\"}" | jq -r .id)
	as "$member" POST "/api/chat/sessions/$chat/messages" '{"content":"hello"}' >/dev/null
	# 4. autopilot, run now by the member (run_only: no issue)
	ap1=$(as "$member" POST /api/autopilots "{\"title\":\"manual $run\",\"assignee_id\":\"$agent\",\"execution_mode\":\"run_only\"}" | jq -r .id)
	as "$member" POST "/api/autopilots/$ap1/trigger" '{}' >/dev/null
	# 5. autopilot fired by its webhook trigger (create_issue, in the project)
	ap2=$(as "$member" POST /api/autopilots "{\"title\":\"webhook $run\",\"assignee_id\":\"$agent\",\"execution_mode\":\"create_issue\",\"project_id\":\"$project\"}" | jq -r .id)
	hook=$(as "$member" POST "/api/autopilots/$ap2/triggers" '{"kind":"webhook"}')
	hooktoken=$(jq -r '.webhook_token // (.webhook_url // "" | split("/") | last)' <<<"$hook")
	curl -fsS -X POST "$api/api/webhooks/autopilots/$hooktoken" -H 'Content-Type: application/json' -d '{"event":"proto"}' >/dev/null
	echo "$ap1 $ap2" >"$out/autopilots"

	echo "waiting for 5 running tasks of the agent"
	for _ in $(seq 90); do
		n=$(psql -At -c "SELECT count(*) FROM agent_task_queue WHERE agent_id = '$agent' AND status = 'running'")
		[ "$n" -ge 5 ] && break
		sleep 2
	done
	psql -c "SELECT id, status FROM agent_task_queue WHERE agent_id = '$agent' ORDER BY created_at"
	resolve
	;;
resolve) resolve ;;
cleanup)
	agent=$(cat "$out/agent")
	as "$owner" POST "/api/agents/$agent/cancel-tasks" >/dev/null || echo "cancel the agent's tasks failed"
	read -r ap1 ap2 <"$out/autopilots"
	for ap in $ap1 $ap2; do as "$member" DELETE "/api/autopilots/$ap" >/dev/null || echo "delete autopilot $ap failed"; done
	as "$owner" POST "/api/agents/$agent/archive" >/dev/null && echo "archived agent $agent"
	psql -c "SELECT status, count(*) FROM agent_task_queue WHERE agent_id = '$agent' GROUP BY 1"
	;;
esac
}

resolve() {
	# Each live agent process carries MULTICA_TASK_ID and MULTICA_TOKEN.
	: >"$out/tokens"
	chmod 600 "$out/tokens"
	for pod in $(kubectl --context kind-sandbox-dev -n "$ns" get pods -l app.kubernetes.io/managed-by=sandbox-manager -o name); do
		kubectl --context kind-sandbox-dev -n "$ns" exec "$pod" -- sh -c '
			for e in /proc/[0-9]*/environ; do
				t=$(tr "\0" "\n" <"$e" 2>/dev/null | sed -n "s/^MULTICA_TOKEN=//p")
				i=$(tr "\0" "\n" <"$e" 2>/dev/null | sed -n "s/^MULTICA_TASK_ID=//p")
				[ -n "$t" ] && [ -n "$i" ] && echo "$i $t"
			done' 2>/dev/null || true
	done | sort -u >>"$out/tokens"
	echo "tokens read from pods: $(wc -l <"$out/tokens")"

	# Resolve every token with the gateway's query, plus the columns that
	# show why originator_user_id is the member.
	values=$(while read -r task tok; do
		printf "('%s','%s','%s'),\n" "$task" "$(printf %s "$tok" | sha256sum | cut -d' ' -f1)" "${tok:0:8}…"
	done <"$out/tokens" | sed '$ s/,$//')
	psql -c "
WITH t(task_from_env, token_hash, token) AS (VALUES $values)
SELECT t.token, q.id::text = t.task_from_env AS same_task,
       coalesce(q.trigger_evidence_kind, '-') AS kind, q.originator_source AS source,
       q.status, tt.expires_at > now() AS unexpired,
       q.issue_id IS NOT NULL AS issue, i.project_id IS NOT NULL AS project,
       u.email AS member,
       ru.email AS token_user_id, iu.email AS initiator, au.email AS accountable
FROM t
JOIN task_token tt ON tt.token_hash = t.token_hash
JOIN agent_task_queue q ON q.id = tt.task_id
LEFT JOIN issue i ON i.id = q.issue_id
LEFT JOIN \"user\" u ON u.id = q.originator_user_id
LEFT JOIN \"user\" ru ON ru.id = tt.user_id
LEFT JOIN \"user\" iu ON iu.id = q.initiator_user_id
LEFT JOIN \"user\" au ON au.id = q.accountable_user_id
ORDER BY q.created_at"
	head -n 1 "$out/tokens" | cut -d' ' -f2 | (umask 077 && cat >"$out/live-token")
	head -n 1 "$out/tokens" | cut -d' ' -f1 >"$out/live-task"
}

main "$@"
