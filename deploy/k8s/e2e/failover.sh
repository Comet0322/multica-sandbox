#!/usr/bin/env bash
# The manager as two replicas, one leading, against a namespace with real
# pods and a Multica v0.11.0 backend (settings as for scenarios.sh,
# README.md). Both replicas run on this host, each on ports of its own,
# behind deploy/fake/service-proxy: it stands in for the manager's Service,
# sending the pods' daemons, the agents' relays and the admin API to the
# Ready replicas in turn. Both are Ready: the follower forwards to the
# leader.
#
#   baseline         one replica, killed (kill -9) with a task running and
#                    started again at once under its name: the gap from the
#                    kill to its leading again
#   failover         two replicas, both Ready; the follower serves what it
#                    gets by forwarding to the leader (its /readyz counts
#                    them, its admin API answers the leader's inventory);
#                    the leader killed (kill -9) with a task running: the
#                    follower takes over, the gap from the kill to the new
#                    leader leading is printed next to the baseline (target
#                    under 20 s), and the task completes and reaches Multica
#                    once
#   rolling restart  tasks queued and running; the leader stopped (SIGTERM)
#                    and started again, then the other: a call to the
#                    stopping replica right after its stop is answered,
#                    not refused; no task fails, each runs once
#   one leader       from both replicas' logs: their leaderships never
#                    overlap, every task claimed was claimed within its
#                    replica's leadership, and the proxy sent connections to
#                    both replicas
#
#   deploy/k8s/e2e/failover.sh
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

# Each replica's pod and admin listeners, on loopback: the proxy forwards.
declare -A podp=([a]=${E2E_REPLICA_A_PORT:-8801} [b]=${E2E_REPLICA_B_PORT:-8802})
declare -A admp=([a]=${E2E_REPLICA_A_ADMIN_PORT:-8803} [b]=${E2E_REPLICA_B_ADMIN_PORT:-8804})
declare -A pid=()
proxy=""

# start_replica NAME: start the replica and wait until it answers (as a
# follower or the leader), polling every 50 ms so that a gap measured across
# it is not rounded up.
start_replica() {
	launch_manager "$state/manager-$1.log" SANDBOX_MANAGER_REPLICA="e2e-$run-$1" \
		SANDBOX_MANAGER_LISTEN="127.0.0.1:${podp[$1]}" SANDBOX_POOL_ADMIN_LISTEN="127.0.0.1:${admp[$1]}"
	pid[$1]=$!
	local i
	for i in $(seq 600); do
		curl -fsS -o /dev/null "http://127.0.0.1:${podp[$1]}/healthz" 2>/dev/null && return 0
		sleep 0.05
	done
	fail "replica $1 did not answer within 30 s"
}
# stop_replica NAME SIGNAL: signal the replica and wait until it exits.
stop_replica() {
	[ -n "${pid[$1]:-}" ] || return 0
	kill "-$2" "${pid[$1]}" 2>/dev/null || true
	wait "${pid[$1]}" 2>/dev/null || true
	unset "pid[$1]"
}
is_ready() { curl -fsS -o /dev/null "http://127.0.0.1:${podp[$1]}/readyz" 2>/dev/null; }
# readyz NAME: the replica's /readyz body; a leader's says ok or degraded,
# a follower's follower, with its leader and how many requests it forwarded.
readyz() { curl -fsS "http://127.0.0.1:${podp[$1]}/readyz" 2>/dev/null; }
leads() { readyz "$1" | jq -e '.status == "ok" or .status == "degraded"' >/dev/null 2>&1; }
other() { [ "$1" = a ] && echo b || echo a; }
# leader: the one leading replica; fails unless exactly one leads.
leader() {
	local n found=""
	for n in a b; do
		if [ -n "${pid[$n]:-}" ] && leads "$n"; then
			[ -z "$found" ] || fail "replicas $found and $n both lead"
			found=$n
		fi
	done
	[ -n "$found" ] || return 1
	echo "$found"
}
# gap_until_leads NAME T0: seconds from T0 until the replica leads, polled
# every 50 ms for at most 60 s.
gap_until_leads() {
	local i
	for i in $(seq 1200); do
		leads "$1" && break
		sleep 0.05
	done
	leads "$1" || fail "replica $1 does not lead 60 s after $2"
	echo "$(date +%s.%N) - $2" | bc | xargs printf '%.2f'
}
# runs ISSUE: the issue's task runs and the fake agent's comments, "R C".
runs() {
	echo "$(tasks "$1" | wc -l) $(call GET "/api/issues/$1/comments" | jq -r '.[]? | .content' | grep -c '^sandbox-fake: agent ran' || true)"
}

cleanup() {
	set +e
	stop_replica a TERM
	stop_replica b TERM
	if [ -n "$proxy" ]; then
		kill "$proxy" 2>/dev/null
		wait "$proxy" 2>/dev/null
	fi
	teardown
}

for p in "${podp[@]}" "${admp[@]}"; do
	! curl -fsS -o /dev/null "http://127.0.0.1:$p/healthz" 2>/dev/null || fail "something already listens on port $p"
done
preflight
trap cleanup EXIT
trap 'exit 130' INT TERM

step "bot account in one workspace; the Service's stand-in"
bot_account a
ws=${workspaces[0]}
template "$image" >"$state/pod.yaml"
: >"$state/overrides.yaml"
(cd "$root" && go build -o "$state/service-proxy" ./deploy/fake/service-proxy)
"$state/service-proxy" "0.0.0.0:$pod_port=pods" "127.0.0.1:$admin_port=admin" -- \
	"a=127.0.0.1:${podp[a]},127.0.0.1:${admp[a]}" "b=127.0.0.1:${podp[b]},127.0.0.1:${admp[b]}" \
	>>"$state/service-proxy.log" 2>&1 &
proxy=$!

# --- baseline ------------------------------------------------------------------
step "baseline: one replica, killed with a task running and started again"
start_replica a
wait_for "replica a to lead" 30 leads a
watch_pods &
watcher=$!
slow=$(make_agent slow "$(runtime pool)" '{"SANDBOX_FAKE_SLEEP":"45"}')
fast=$(make_agent fast "$(runtime pool)" '{"SANDBOX_FAKE_SLEEP":"15"}')
i0=$(new_issue "baseline" "$slow")
t0task=$(wait_tasks "$i0" 1 running 120)
sleep 3
t0=$(date +%s.%N)
stop_replica a KILL
start_replica a
baseline=$(gap_until_leads a "$t0")
wait_tasks "$i0" 1 completed 120 >/dev/null
echo "baseline: replica a killed and started again: leading after $baseline s"
pass "baseline: one replica killed with task $t0task running and started again under its name led again after $baseline s; the task completed"

# --- failover ------------------------------------------------------------------
step "failover: both replicas Ready, the follower forwarding; kill the leader with a task running"
start_replica b
wait_for "the follower b to be Ready" 30 is_ready b
sleep 3
[ "$(leader)" = a ] || fail "replica a should lead, $(leader || echo none) does"
readyz b | jq -e --arg a "e2e-$run-a" '.status == "follower" and .leader == $a' >/dev/null ||
	fail "the follower's /readyz does not name the leader: $(readyz b)"
# The follower's admin API answers with the leader's inventory.
inv_a=$(curl -fsS "http://127.0.0.1:${admp[a]}/v1/inventory" | jq -c '[.workspaces[].workspace_id]')
inv_b=$(curl -fsS "http://127.0.0.1:${admp[b]}/v1/inventory" | jq -c '[.workspaces[].workspace_id]') ||
	fail "the follower's admin API did not answer"
[ "$inv_a" = "$inv_b" ] || fail "the follower's inventory $inv_b is not the leader's $inv_a"
i1=$(new_issue "failover" "$slow")
t1task=$(wait_tasks "$i1" 1 running 120)
sleep 5
fwd=$(readyz b | jq -r .forwarded)
[ "${fwd:-0}" -gt 1 ] || fail "the follower forwarded $fwd requests, want the pods' calls the proxy sent it"
t0=$(date +%s.%N)
stop_replica a KILL
echo "replica a (the leader) killed with task $t1task running; the follower had forwarded $fwd requests"
gap=$(gap_until_leads b "$t0")
echo "failover: replica b leading $gap s after the leader was killed (baseline $baseline s)"
start_replica a
sleep 3
[ "$(leader)" = b ] || fail "replica b should lead after the failover"
wait_tasks "$i1" 1 completed 120 >/dev/null
reason=$(leases | jq -r --arg t "$t1task" '[.[] | select(.task_id == $t)][0].end_reason // empty')
[ "$reason" = "pod reported complete" ] || fail "task $t1task's lease ended '$reason', want its completion relayed by the new leader"
[ "$(runs "$i1")" = "1 1" ] || fail "the issue has $(runs "$i1") task runs and agent comments, want 1 1"
(($(echo "$gap < 20" | bc))) || fail "the failover took $gap s, want under 20 s"
pass "failover: both replicas Ready; the follower served $fwd requests by forwarding them to the leader, and its admin API the leader's inventory; the leader killed (kill -9) with task $t1task running; the follower led $gap s later (baseline $baseline s, target 20 s); the task completed, its completion relayed by the new leader, one task run and one agent comment in Multica"

# --- rolling restart -----------------------------------------------------------
step "rolling restart with tasks queued"
issues=()
for n in 1 2 3 4 5 6; do issues+=("$(new_issue "rolling $n" "$fast")"); done
# Begin once a task runs, while others still wait in Multica.
for _ in $(seq 60); do
	st=$(for i in "${issues[@]}"; do tasks "$i" | jq -rs '.[0].status // "none"'; done | sort | uniq -c | tr -s ' \n' ' ')
	case "$st" in *running*) break ;; esac
	sleep 2
done
echo "tasks when the restart begins: $st"
case "$st" in *queued*) ;; *) fail "no task is queued when the restart begins: $st" ;; esac
handovers=()
for _ in 1 2; do
	l=$(leader) || fail "no leader before the handover"
	f=$(other "$l")
	t0=$(date +%s.%N)
	kill -TERM "${pid[$l]}"
	# Right after the stop, a call to the stopping replica, as a Service
	# sends one until its endpoints update: answered (by the next leader),
	# not refused.
	curl -sS -o "$state/stopping-$l.json" -w '%{http_code}' --max-time 30 \
		"http://127.0.0.1:${admp[$l]}/v1/inventory" >"$state/stopping-$l.code" 2>&1 &
	probe=$!
	h=$(gap_until_leads "$f" "$t0")
	handovers+=("$h")
	wait "$probe" || true
	stop_replica "$l" TERM
	code=$(cat "$state/stopping-$l.code")
	[ "$code" = 200 ] && jq -e '.workspaces' "$state/stopping-$l.json" >/dev/null ||
		fail "a call to replica $l right after its stop was answered '$code', want 200 and the inventory: $(head -c 300 "$state/stopping-$l.json" 2>/dev/null)"
	echo "replica $l stopped (SIGTERM); replica $f leading $h s later; a call to $l right after the stop answered $code"
	start_replica "$l"
	sleep 5
done
for i in "${issues[@]}"; do
	wait_tasks "$i" 1 completed 240 >/dev/null
	[ "$(runs "$i")" = "1 1" ] || fail "issue $i has $(runs "$i") task runs and agent comments, want 1 1"
done
pass "rolling restart: with tasks queued ($st), each replica stopped (SIGTERM) and started again in turn; handovers took ${handovers[*]} s; a call to each stopping replica right after its stop was answered with the inventory, not refused; all ${#issues[@]} tasks completed, each run once"

# --- one leader at a time ---------------------------------------------------------
step "one leader at a time, from both replicas' logs"
stop_replica a TERM
stop_replica b TERM
kill "$proxy" 2>/dev/null
wait "$proxy" 2>/dev/null || true
proxy=""
# Each line: lead REPLICA START END, or claim REPLICA TIME INSIDE (1 when the
# replica led then), in seconds since the epoch. A leadership runs from its
# acquisition to its release or step-down, or to the replica's last line
# when it was killed.
leaderships() {
	jq -Rr 'def ts: capture("^(?<b>[0-9-]+T[0-9:]+)(?:\\.(?<f>[0-9]+))?(?<z>Z|[+-][0-9]{2}:[0-9]{2})$") as $m
		| (($m.b + "Z") | fromdateiso8601) + (("0." + ($m.f // "0")) | tonumber)
		- (if $m.z == "Z" then 0 else ($m.z[0:1] + "1" | tonumber) * (($m.z[1:3] | tonumber) * 3600 + ($m.z[4:6] | tonumber) * 60) end);
		fromjson? // empty | select(.time and .msg) | "\(.time | ts)\t\(.msg)"' "$state/manager-$1.log" |
		awk -F'\t' -v n="$1" '
			$2 == "sandbox manager starting" { if (open) print "lead", n, start, last; open = 0 }
			$2 == "leadership acquired" { open = 1; start = $1 }
			$2 == "claimed task assigned to pod" { print "claim", n, $1, open + 0 }
			($2 == "leadership released" || $2 == "stepped down") && open { print "lead", n, start, $1; open = 0 }
			{ last = $1 }
			END { if (open) print "lead", n, start, last }'
}
{ leaderships a; leaderships b; } >"$state/leaderships"
grep '^lead ' "$state/leaderships" | sort -k3,3g | awk '
	{ if (NR > 1 && $3 <= end) { print "overlap: " $0 " starts before " prev " ended"; bad = 1 } if ($4 > end) end = $4; prev = $0 }
	END { exit bad }' || fail "two leaderships overlapped: $state/leaderships"
outside=$(awk '$1 == "claim" && $4 != 1' "$state/leaderships")
[ -z "$outside" ] || fail "tasks claimed outside their replica's leadership: $outside"
conns=$(grep -o 'connections a=[0-9]* b=[0-9]*' "$state/service-proxy.log" | tail -n1)
[[ $conns =~ a=([1-9][0-9]*)\ b=([1-9][0-9]*) ]] || fail "the proxy did not send connections to both replicas: '$conns' ($state/service-proxy.log)"
nl=$(grep -c '^lead ' "$state/leaderships")
nc=$(grep -c '^claim ' "$state/leaderships")
pass "one leader: $nl leaderships across both replicas' logs never overlapped; all $nc claims fell within their replica's leadership; the proxy sent connections to both Ready replicas ($conns)"

step "failover passed"
printf '  %s\n' "${passed[@]}"
