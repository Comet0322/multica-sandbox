#!/usr/bin/env bash
# The load test: how the manager shares pods between workspaces under
# contention and under rising load, judged from the recorded history.
#
#   deploy/k8s/e2e/load.sh [PROFILE]      (default: contention)
#
# PROFILE is a file, or a name in deploy/k8s/e2e/load/profiles/ (contention,
# s1-equal ... s8-priority, ramp-rate, ramp-workspaces, ramp-burst,
# real-small). The profile holds everything about the load and the bounds;
# load/README.md describes it.
#
# The manager runs as in failover.sh: two replicas on this host behind
# deploy/fake/service-proxy, the dispatch record in a database of the run's
# own, against the kind namespace's Multica. The pods are
#   simulated  deploy/fake/simpods stands in for the sandbox service: no
#              container, no Kubernetes pod, a stock daemon in miniature per
#              pod, so a run of hundreds of tasks costs little and the pods
#              live on when the leader is killed;
#   real       the fake agent image in the kind namespace, or the sandbox
#              service's pods with E2E_SANDBOX_SERVICE_URL (README.md).
#
# The run: sandbox-load (load/) creates the agents, then sends the
# profile's arrivals open-loop from a seeded schedule (issues and follow-up
# comments, at their planned times whatever the manager does) while it
# samples the leader's /v1/inventory and the managers' CPU and memory every
# second. At the profile's failover time the leader is killed (kill -9) and
# started again once the follower leads. After the drain the managers stop,
# the dispatch record is read from Postgres, and sandbox-load report checks
# the whole history and writes report.html, criteria.txt and criteria.json
# to the state directory. Exits 1 when a criterion fails.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)

profile=${1:-contention}
[ -f "$profile" ] || profile=$here/load/profiles/$profile.yaml
[ -f "$profile" ] || {
	echo "no profile $1 (a file, or one of: $(cd "$here/load/profiles" && ls | sed 's/\.yaml$//' | tr '\n' ' '))" >&2
	exit 2
}
profile=$(cd "$(dirname "$profile")" && pwd)/$(basename "$profile")

export E2E_RUN=${E2E_RUN:-$(date +%H%M%S)$((RANDOM % 90 + 10))}
export E2E_STATE=${E2E_STATE:-${TMPDIR:-/tmp}/sandbox-load-$E2E_RUN}
mkdir -p "$E2E_STATE"
chmod 700 "$E2E_STATE"
load=$E2E_STATE/sandbox-load
(cd "$root" && go build -o "$load" ./deploy/k8s/e2e/load)
cp "$profile" "$E2E_STATE/profile.yaml"
eval "$("$load" settings -profile "$profile")"
mode=$LOAD_PROFILE_MODE

sim_port=${E2E_SIMPODS_PORT:-18091}
simpods=""
if [ "$mode" = simulated ]; then
	# The pods call the manager through the Service's stand-in, on this host.
	export E2E_MANAGER_URL=http://127.0.0.1:${E2E_POD_PORT:-8796}
	export E2E_SANDBOX_SERVICE_URL=http://127.0.0.1:$sim_port E2E_SANDBOX_SERVICE_KEY_FILE=$E2E_STATE/simpods-key
	(umask 077 && openssl rand -hex 24 >"$E2E_SANDBOX_SERVICE_KEY_FILE")
	! curl -fsS -o /dev/null "http://127.0.0.1:$sim_port/stats" 2>/dev/null || {
		echo "something already listens on port $sim_port" >&2
		exit 1
	}
	(cd "$root" && go build -o "$E2E_STATE/simpods" ./deploy/fake/simpods)
	"$E2E_STATE/simpods" -listen "127.0.0.1:$sim_port" -key-file "$E2E_SANDBOX_SERVICE_KEY_FILE" -manager "$E2E_MANAGER_URL" \
		-start "$LOAD_START" -seed "$LOAD_SEED" -events "$E2E_STATE/simpods-events.jsonl" >>"$E2E_STATE/simpods.log" 2>&1 &
	simpods=$!
	for _ in $(seq 50); do curl -fsS -o /dev/null "http://127.0.0.1:$sim_port/stats" 2>/dev/null && break; sleep 0.1; done
fi

# shellcheck source=lib.sh
. "$here/lib.sh"

declare -A podp=([a]=${E2E_REPLICA_A_PORT:-8801} [b]=${E2E_REPLICA_B_PORT:-8802})
declare -A admp=([a]=${E2E_REPLICA_A_ADMIN_PORT:-8803} [b]=${E2E_REPLICA_B_ADMIN_PORT:-8804})
proxy=""
failover_job=""
driver=""

# The replicas' PIDs live in files, so that the failover job, a subshell,
# can restart one and the cleanup still find it.
replica_pid() { cat "$state/pid-$1" 2>/dev/null || true; }
write_pids() {
	local n p
	for n in a b; do
		p=$(replica_pid "$n")
		if [ -n "$p" ]; then echo "manager-$n $p"; fi
	done >"$state/pids.new"
	mv "$state/pids.new" "$state/pids"
}
# start_replica NAME: start the replica with the profile's settings and
# wait until it answers.
start_replica() {
	local args=(SANDBOX_MANAGER_REPLICA="e2e-$run-$1" SANDBOX_MANAGER_LISTEN="127.0.0.1:${podp[$1]}"
		SANDBOX_POOL_ADMIN_LISTEN="127.0.0.1:${admp[$1]}" SANDBOX_RUNTIMES=pool SANDBOX_MAX_PODS="$LOAD_BUDGET"
		SANDBOX_WARM_PODS="$LOAD_WARM" SANDBOX_HOLD_TIMEOUT="$LOAD_HOLD" SANDBOX_POOL_QUOTA="$LOAD_QUOTA"
		SANDBOX_POOL_SYNC_INTERVAL="$LOAD_SYNC" SANDBOX_POOL_RECONCILE_INTERVAL="$LOAD_RECONCILE"
		SANDBOX_MODELS="claude=claude-sonnet-4-6" "${LOAD_MANAGER_ENV[@]}")
	launch_manager "$state/manager-$1.log" "${args[@]}"
	echo $! >"$state/pid-$1"
	write_pids
	local i
	for i in $(seq 600); do
		curl -fsS -o /dev/null "http://127.0.0.1:${podp[$1]}/healthz" 2>/dev/null && return 0
		sleep 0.05
	done
	fail "replica $1 did not answer within 30 s"
}
# stop_replica NAME SIGNAL: signal the replica and wait until it is gone.
stop_replica() {
	local p
	p=$(replica_pid "$1")
	[ -n "$p" ] || return 0
	kill "-$2" "$p" 2>/dev/null || true
	for _ in $(seq 300); do kill -0 "$p" 2>/dev/null || break; sleep 0.1; done
	rm -f "$state/pid-$1"
	write_pids
}
leads() { curl -fsS "http://127.0.0.1:${podp[$1]}/readyz" 2>/dev/null | jq -e '.status == "ok" or .status == "degraded"' >/dev/null 2>&1; }
other() { [ "$1" = a ] && echo b || echo a; }
leader() {
	local n
	for n in a b; do
		[ -n "$(replica_pid "$n")" ] && leads "$n" && echo "$n" && return 0
	done
	return 1
}
now() { date +%s.%N; }
event() { printf '{"t":%s,"ev":"%s","replica":"%s"%s}\n' "$(now)" "$1" "$2" "${3:+,$3}" >>"$state/events.jsonl"; }

# failover: at the profile's time, kill the leader outright, record how long
# the follower took to lead, and start the killed replica again.
failover() {
	set +e
	while [ ! -s "$state/t0" ]; do sleep 1; done
	local at l f t0 gap i
	at=$(echo "$(cat "$state/t0") + $LOAD_FAILOVER_AT" | bc)
	while (($(echo "$(now) < $at" | bc))); do sleep 0.2; done
	l=$(leader) || {
		event no-leader ""
		return
	}
	f=$(other "$l")
	t0=$(now)
	stop_replica "$l" KILL
	event kill "$l"
	echo "$(date +%T) leader $l killed (kill -9)"
	for i in $(seq 1200); do
		leads "$f" && break
		sleep 0.05
	done
	gap=$(echo "$(now) - $t0" | bc | xargs printf '%.2f')
	event leading "$f" "\"gap_s\":$gap"
	echo "$(date +%T) replica $f leads $gap s after the kill"
	start_replica "$l"
	event restart "$l"
}

cleanup() {
	set +e
	[ -n "$driver" ] && kill "$driver" 2>/dev/null
	[ -n "$failover_job" ] && kill "$failover_job" 2>/dev/null && wait "$failover_job" 2>/dev/null
	stop_replica a TERM
	stop_replica b TERM
	if [ -n "$proxy" ]; then
		kill "$proxy" 2>/dev/null
		wait "$proxy" 2>/dev/null
	fi
	while read -r w; do workspaces+=("$w"); done < <(cat "$state/workspaces-joined" 2>/dev/null)
	teardown
	if [ -n "$simpods" ]; then
		kill "$simpods" 2>/dev/null
		wait "$simpods" 2>/dev/null
		tail -n 1 "$state/simpods.log"
	fi
	rm -f "$state/jwt"
}

for p in "${podp[@]}" "${admp[@]}"; do
	! curl -fsS -o /dev/null "http://127.0.0.1:$p/healthz" 2>/dev/null || fail "something already listens on port $p"
done
[ -n "$run_db" ] || fail "the load test reads the dispatch record from a database of the run's own (unset E2E_DATABASE_URL)"
preflight
trap cleanup EXIT
trap 'exit 130' INT TERM

step "plan"
"$load" plan -profile "$profile" | tee "$state/plan.txt"

step "bot account, $(echo $("$load" names -profile "$profile") | wc -w) workspaces; the Service's stand-in; $LOAD_REPLICAS replica(s), $mode pods"
# shellcheck disable=SC2046
bot_account $("$load" names -profile "$profile")
(umask 077 && printf '%s' "$jwt" >"$state/jwt")
names=$("$load" names -profile "$profile")
paste -d' ' <(echo "$names") <(printf '%s\n' "${workspaces[@]}") | jq -R 'split(" ") | {(.[0]): .[1]}' | jq -s add >"$state/workspaces.json"
"$load" overrides -profile "$profile" -run "$run" >"$state/overrides.yaml"
if [ "$mode" = real ]; then template "$image" >"$state/pod.yaml"; else : >"$state/pod.yaml"; fi
(cd "$root" && go build -o "$state/service-proxy" ./deploy/fake/service-proxy)
replicas=("a=127.0.0.1:${podp[a]},127.0.0.1:${admp[a]}")
[ "$LOAD_REPLICAS" = 2 ] && replicas+=("b=127.0.0.1:${podp[b]},127.0.0.1:${admp[b]}")
"$state/service-proxy" "0.0.0.0:$pod_port=pods" "127.0.0.1:$admin_port=admin" -- "${replicas[@]}" >>"$state/service-proxy.log" 2>&1 &
proxy=$!
start_replica a
wait_for "replica a to lead" 30 leads a
if [ "$LOAD_REPLICAS" = 2 ]; then
	start_replica b
	wait_for "both replicas behind the proxy" 30 curl -fsS -o /dev/null "http://127.0.0.1:$admin_port/v1/inventory"
fi
[ -n "$LOAD_FAILOVER_AT" ] && {
	failover &
	failover_job=$!
}

step "load: $LOAD_NAME"
sim_arg=()
[ "$mode" = simulated ] && sim_arg=(-simpods "http://127.0.0.1:$sim_port")
"$load" drive -profile "$profile" -state "$state" -api "$API" -admin "$ADMIN" -run "$run" "${sim_arg[@]}" &
driver=$!
wait "$driver"
driver=""
[ -z "$failover_job" ] || wait "$failover_job" || true
failover_job=""

step "the managers stop; the dispatch record"
stop_replica a TERM
stop_replica b TERM
q="SELECT coalesce(json_agg(t), '[]') FROM (SELECT id, tenant, kind, key, pod, state, claimed_at, started_at, ended_at, end_reason, fail_reason FROM tasks) t"
adminctl --context "$admin" -n "$NS" exec -i multica-pg-0 -- psql -U multica -d "$run_db" -qtA -c "$q" >"$state/record-tasks.json"
q="SELECT coalesce(json_agg(p), '[]') FROM (SELECT id, phase, tenant, kind, key, created_at, ready_at, gone_at, gone_why FROM pods) p"
adminctl --context "$admin" -n "$NS" exec -i multica-pg-0 -- psql -U multica -d "$run_db" -qtA -c "$q" >"$state/record-pods.json"
echo "record: $(jq length "$state/record-tasks.json") tasks, $(jq length "$state/record-pods.json") pods"

step "check"
set +e
"$load" report -profile "$profile" -state "$state"
rc=$?
set -e
[ "$rc" -le 1 ] || fail "sandbox-load report failed (exit $rc)"
step "load test $([ "$rc" = 0 ] && echo passed || echo FAILED): $state/report.html"
exit "$rc"
