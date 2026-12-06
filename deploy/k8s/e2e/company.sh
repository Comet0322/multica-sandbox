#!/usr/bin/env bash
# Scenario company: the manager as the company deploys it, IN the cluster
# from deploy/company/base/manager (the kind overlay company/): two replicas
# in a namespace of their own behind their real Service and kubelet probes,
# taking pods from the sandbox service (runtime multica-company: the locked
# pod, whose template names that Service). Remote mode only.
#
#   deploy       the base's two replicas run; exactly one is Ready (the
#                leader), and neither pod carries the managed-by label or a
#                service account token
#   task         one task through Multica completes on a sandbox-service pod
#   failover     the leader's pod deleted (--grace-period=0 --force) with a
#                task running: the gap from the delete to the Service's
#                EndpointSlice listing the new leader Ready; the task
#                completes, one run, one agent comment
#   rollout      kubectl rollout restart with tasks queued and running: none
#                fails, each runs once; the gap to the new leader Ready
#
# Needs the manager image (docker build -f deploy/Dockerfile.manager -t
# multica-sandbox-manager:dev .; this script loads it into kind) and the
# runtime multica-company (deploy/locked/sandbox-service.patch). Its run holds
# the admin port (E2E_ADMIN_PORT) with a port-forward to the leader, so
# another e2e run refuses to start meanwhile.
#
#   deploy/k8s/e2e/company.sh
set -euo pipefail
export E2E_SANDBOX_SERVICE_RUNTIME=${E2E_SANDBOX_SERVICE_RUNTIME:-multica-company}
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"
[ -n "$remote" ] || { echo "company runs only against the sandbox service: set E2E_SANDBOX_SERVICE_URL (README.md)" >&2; exit 2; }
[ -n "$admin" ] || { echo "company needs the admin context (it deploys into the cluster)" >&2; exit 2; }
cns=${E2E_COMPANY_NAMESPACE:-sandbox-manager-company}
manager_image=${E2E_MANAGER_IMAGE:-multica-sandbox-manager:dev}
SEL=app.kubernetes.io/name=sandbox-manager
ck() { adminctl --context "$admin" -n "$cns" "$@"; }

# ready_pods: the manager pods the kubelet reports Ready, by name.
ready_pods() {
	ck get pods -l "$SEL" -o json | jq -r '.items[] | select(.metadata.deletionTimestamp == null)
		| select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name'
}
# endpoints: the pods the Service's EndpointSlices list Ready, by name.
endpoints() {
	ck get endpointslices -l kubernetes.io/service-name=sandbox-manager -o json |
		jq -r '[.items[].endpoints[]? | select(.conditions.ready == true) | .targetRef.name] | sort | join(" ")'
}
# leader: the one Ready pod; fails unless exactly one is.
leader() {
	local r
	r=$(ready_pods)
	[ "$(grep -c . <<<"$r")" = 1 ] || fail "want one Ready manager pod (the leader), have: ${r:-none}"
	echo "$r"
}
# gap_to_new_leader OLD T0: seconds from T0 until the Service lists one Ready
# endpoint other than OLD, polled as fast as kubectl answers, for 60 s.
gap_to_new_leader() {
	local e end
	end=$(($(date +%s) + 60))
	while [ "$(date +%s)" -lt "$end" ]; do
		e=$(endpoints)
		if [ -n "$e" ] && [ "$e" != "$1" ] && [[ $e != *"$1"* ]]; then
			echo "$(date +%s.%N) - $2" | bc | xargs printf '%.2f'
			return 0
		fi
		sleep 0.1
	done
	fail "the Service lists no new leader 60 s after $2 (endpoints: ${e:-none})"
}
# forward_admin: the admin API of the leader on $ADMIN, through a
# port-forward (the admin listener is the pod's loopback).
pf=""
forward_admin() {
	if [ -n "$pf" ]; then kill "$pf" 2>/dev/null || true; wait "$pf" 2>/dev/null || true; fi
	sleep 0.2
	local l
	l=$(leader)
	# kubectl itself in the background, not a function's subshell, so that
	# $pf is the process that holds the port.
	KUBECONFIG=${E2E_ADMIN_KUBECONFIG:-$HOME/.kube/config} kubectl --context "$admin" -n "$cns" \
		port-forward "pod/$l" --address 127.0.0.1 "$admin_port:8791" >>"$state/port-forward.log" 2>&1 &
	pf=$!
	wait_for "the leader's admin API through the port-forward" 20 curl -fsS "$ADMIN/v1/inventory"
}
runs() {
	echo "$(tasks "$1" | wc -l) $(call GET "/api/issues/$1/comments" | jq -r '.[]? | .content' | grep -c '^sandbox-fake: agent ran' || true)"
}
# keep_logs: follow every manager pod's log into $state/manager-<pod>.log,
# so a deleted pod's log is kept.
declare -A following=()
keep_logs() {
	local p
	for p in $(ck get pods -l "$SEL" -o jsonpath='{.items[*].metadata.name}'); do
		[ -n "${following[$p]:-}" ] && continue
		ck logs -f "$p" >>"$state/manager-$p.log" 2>&1 &
		following[$p]=$!
	done
}

company_cleanup() {
	set +e
	[ -z "$pf" ] || kill "$pf" 2>/dev/null
	# The managers first, so nothing creates a pod while teardown deletes them.
	adminctl --context "$admin" delete namespace "$cns" --ignore-not-found --wait=true --timeout=120s >/dev/null && echo "deleted namespace $cns"
	for p in "${following[@]}"; do kill "$p" 2>/dev/null; done
	cat "$state"/manager-*.log >"$state/manager.log" 2>/dev/null
	teardown
}

preflight
! curl -fsS -o /dev/null "http://127.0.0.1:$pod_port/healthz" 2>/dev/null || fail "an e2e manager listens on $pod_port: one run at a time"
adminctl --context "$admin" get namespace "$cns" >/dev/null 2>&1 && fail "namespace $cns exists: another company run, or one not cleaned up"
trap company_cleanup EXIT
trap 'exit 130' INT TERM
# Hold the admin port from now on, answering as an admin API would, so that
# another e2e run refuses to start while this one deploys; the port-forward
# to the leader takes it over.
python3 -I -c '
import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(b"{}")
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()' "$admin_port" >>"$state/port-forward.log" 2>&1 &
pf=$!
wait_for "the admin port held" 10 curl -fsS -o /dev/null "$ADMIN/v1/inventory"

step "deploy: the manager from deploy/company/base/manager in $cns"
bot_account company
ws=${workspaces[0]}
node=$(docker ps --filter label=io.x-k8s.kind.cluster=sandbox-dev --format '{{.Names}}' | head -n 1)
want=$(docker image inspect -f '{{.Id}}' "$manager_image") || fail "no image $manager_image: docker build -f deploy/Dockerfile.manager -t $manager_image ."
have=$(docker exec "$node" crictl inspecti -o go-template --template '{{.status.id}}' "$manager_image" 2>/dev/null || true)
[ "$want" = "$have" ] || kind load docker-image --name sandbox-dev "$manager_image" >/dev/null
adminctl --context "$admin" create namespace "$cns" >/dev/null
# The database as the cluster reaches it (the run's own, lib.sh).
sed -E 's|@[^/]*/|@multica-pg.multica-sandbox.svc:5432/|' "$state/database-url" >"$state/database-url-in-cluster"
ck create secret generic sandbox-manager --from-file=pool-token="$state/pool-token" \
	--from-file=database-url="$state/database-url-in-cluster" --from-file=payload-key="$state/payload-key" \
	--from-file=sandbox-service-key="$E2E_SANDBOX_SERVICE_KEY_FILE" >/dev/null
rm -f "$state/database-url-in-cluster"
# The run's instance and name over the kind overlay.
mkdir -p "$state/overlay"
cat >"$state/overlay/kustomization.yaml" <<EOF
resources: [$(realpath --relative-to="$state/overlay" "$here/company")]
configMapGenerator:
  - name: sandbox-manager-settings
    behavior: merge
    literals: [SANDBOX_SERVICE_INSTANCE=e2e-$run, "SANDBOX_MANAGER_NAME=E2E $run"]
EOF
kubectl kustomize "$state/overlay" >"$state/rendered.yaml"
ck apply -f "$state/rendered.yaml" >/dev/null
# Not kubectl rollout status: it waits for every replica to be available,
# and the follower is never Ready.
two_running() { [ "$(ck get pods -l "$SEL" --field-selector=status.phase=Running -o name | grep -c .)" = 2 ]; }
# rolled: the Deployment's two replicas are both of its current template.
rolled() { ck get deployment sandbox-manager -o json | jq -e '.status.updatedReplicas == 2 and .status.replicas == 2' >/dev/null; }
one_ready() { [ "$(ready_pods | grep -c .)" = 1 ]; }
wait_for "two manager pods running" 120 two_running
wait_for "one manager pod Ready" 60 one_ready
sleep 3
keep_logs
l=$(leader)
pods=$(ck get pods -l "$SEL" -o jsonpath='{.items[*].metadata.name}')
[ -z "$(ck get pods -l app.kubernetes.io/managed-by=sandbox-manager -o name)" ] || fail "a pod in $cns carries app.kubernetes.io/managed-by=sandbox-manager"
labels=$(ck get pods -l "$SEL" -o json | jq -c '[.items[].metadata.labels | del(.["pod-template-hash"])] | unique')
tokens=$(ck get pods -l "$SEL" -o json | jq -r '[.items[] | .spec.automountServiceAccountToken] | unique | join(",")')
[ "$tokens" = false ] || fail "the manager pods mount a service account token ($tokens)"
[ "$(endpoints)" = "$l" ] || fail "the Service lists '$(endpoints)', want the leader $l alone"
follower=$(tr ' ' '\n' <<<"$pods" | grep -vx "$l")
pass "company deploy: deploy/company/base/manager runs two replicas in $cns ($pods); one Ready, the leader $l, the only endpoint of the Service; the follower $follower not Ready; pod labels $labels (no managed-by); no service account token"

step "task: one task through Multica on a sandbox-service pod"
forward_admin
watch_pods &
watcher=$!
slow=$(make_agent slow "$(runtime pool)" '{"SANDBOX_FAKE_SLEEP":"45"}')
fast=$(make_agent fast "$(runtime pool)" '{"SANDBOX_FAKE_SLEEP":"10"}')
i0=$(new_issue "company first task" "$fast")
t0task=$(wait_tasks "$i0" 1 completed 300)
pod0=$(leases | jq -r --arg t "$t0task" '[.[] | select(.task_id == $t)][0].pod_id // empty')
[ -n "$pod0" ] || fail "no lease of task $t0task"
sbx GET "/sandboxes/$pod0" | jq -c '{id, state: .status.state, runtime: .metadata["sandbox-service/runtime"]?}' >"$state/first-sandbox.json" || true
[ "$(runs "$i0")" = "1 1" ] || fail "the first issue has $(runs "$i0") task runs and agent comments, want 1 1"
pass "company task: task $t0task completed through Multica on sandbox $pod0 of the sandbox service (runtime $E2E_SANDBOX_SERVICE_RUNTIME), its pods reaching the manager's Service; one run, one agent comment"

step "failover: the leader's pod deleted with a task running"
l=$(leader)
i1=$(new_issue "company failover" "$slow")
t1task=$(wait_tasks "$i1" 1 running 180)
sleep 5
keep_logs
t0=$(date +%s.%N)
ck delete pod "$l" --grace-period=0 --force >/dev/null 2>&1
echo "deleted the leader $l (--grace-period=0 --force) with task $t1task running"
gap=$(gap_to_new_leader "$l" "$t0")
nl=$(endpoints)
echo "failover: the Service listed $nl Ready $gap s after the delete"
forward_admin
keep_logs
wait_tasks "$i1" 1 completed 180 >/dev/null
reason=$(leases | jq -r --arg t "$t1task" '[.[] | select(.task_id == $t)][0].end_reason // empty')
[ "$reason" = "pod reported complete" ] || fail "task $t1task's lease ended '$reason', want its completion relayed by the new leader"
[ "$(runs "$i1")" = "1 1" ] || fail "the failover issue has $(runs "$i1") task runs and agent comments, want 1 1"
how=$(grep -h -o '"msg":"\(leadership released\|stepped down\)"' "$state/manager-$l.log" | head -n1 || true)
pass "company failover: the leader $l deleted (--grace-period=0 --force) with task $t1task running; the Service's EndpointSlice listed the new leader $nl Ready $gap s later; the old leader's log ends ${how:-without a release (killed)}; the task completed, its completion relayed by the new leader; one run, one agent comment"

step "rollout: kubectl rollout restart with tasks queued"
issues=()
for n in 1 2 3 4 5 6; do issues+=("$(new_issue "company rollout $n" "$fast")"); done
for _ in $(seq 60); do
	st=$(for i in "${issues[@]}"; do tasks "$i" | jq -rs '.[0].status // "none"'; done | sort | uniq -c | tr -s ' \n' ' ')
	case "$st" in *running*) break ;; esac
	sleep 2
done
echo "tasks when the rollout begins: $st"
case "$st" in *queued* | *none*) ;; *) fail "no task waits when the rollout begins: $st" ;; esac
l=$(leader)
t0=$(date +%s.%N)
ck rollout restart deployment/sandbox-manager >/dev/null
rgap=$(gap_to_new_leader "$l" "$t0")
wait_for "the rollout's two new replicas" 180 rolled
wait_for "two new manager pods running" 120 two_running
wait_for "one manager pod Ready" 60 one_ready
# What kubectl and the Deployment's status say of it: one of two available.
rs=$(ck rollout status deployment/sandbox-manager --timeout=5s 2>&1 | tail -n1 || true)
ds=$(ck get deployment sandbox-manager -o json | jq -c '{replicas: .status.replicas, updated: .status.updatedReplicas, ready: .status.readyReplicas, available: .status.availableReplicas, progressing: ([.status.conditions[] | select(.type == "Progressing") | .reason][0])}')
echo "kubectl rollout status: $rs; Deployment status: $ds"
keep_logs
forward_admin
for i in "${issues[@]}"; do
	wait_tasks "$i" 1 completed 300 >/dev/null
	[ "$(runs "$i")" = "1 1" ] || fail "issue $i has $(runs "$i") task runs and agent comments, want 1 1"
done
failed=$(for i in "${issues[@]}"; do tasks "$i"; done | jq -s '[.[] | select(.status != "completed")] | length')
pass "company rollout: kubectl rollout restart with tasks waiting ($st); the Service listed a new leader $rgap s after the restart; both replicas replaced, one Ready (Deployment status $ds; kubectl rollout status never finishes: '$rs'); all ${#issues[@]} tasks completed, each run once, $failed failed"

step "company passed"
printf '  %s\n' "${passed[@]}"
