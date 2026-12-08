#!/usr/bin/env bash
# End-to-end scenarios against a namespace with real pods, the stock v0.11.0
# daemon (the fake-agent pod image) and a Multica v0.11.0 backend. The manager
# runs on this host; settings and how to point it at another namespace are in
# README.md.
#
#   handoff-across-pods  after the hold ended and its pod is gone, agent B
#                        lands on another pod and does not find agent A's
#                        unpushed branch
#   clean                a clean task gets a new pod, the pod serves its own
#                        issue again and no other, and a resume after the pod
#                        is gone runs on a new pod without an error (with the
#                        sandbox service; with pod templates nothing is
#                        held, and the second task gets a new pod)
#   out-of-memory        a task over its pod's memory limit fails with the
#                        out-of-memory reason, and the next task runs
#   restart              restarting the manager mid-task keeps the task, and
#                        its result reaches Multica through the new manager
#   restart-before-start a manager killed with a task placed on a pod that
#                        has not started it hands it again once restarted:
#                        the task runs and is not failed
#   handoff-on-one-pod   agent B lands on the held pod and finds agent A's
#                        unpushed branch (sandbox service only)
#   pause-resume         between A and B the held sandbox is Paused, and B
#                        runs on its next generation (sandbox service only)
#   paused-restart       a manager restarted while a key's sandbox is paused
#                        resumes it for the key's next task (sandbox service
#                        only)
#   resume-fallback      a key whose paused sandbox ended (as at its
#                        paused_ttl) gets a fresh sandbox: the task runs once
#                        and does not fail (sandbox service only)
#   skills-and-mcp       a skill and an MCP server bound to an agent in
#                        Multica reach the agent in the pod and work there
#                        (a host MCP server behind a bearer secret, called
#                        from the pod); an agent with none bound sees neither;
#                        the secret is not shown by Multica or logged
#   linger               with SANDBOX_HOLD_LINGER, the key's next task runs
#                        on the still running pod with no resume, and the
#                        pod is paused when its linger ends (sandbox
#                        service only)
#   budget               paused pods take no room: with the budget full of
#                        paused pods, new tasks run, and no paused pod is
#                        deleted for them (sandbox service only)
#   owner                every pod is owned by the owner Deployment, and
#                        deleting it has Kubernetes delete the pods (kind
#                        only)
#   cannot-start         a pod whose image is missing breaks the pods at once:
#                        one pod at a time tries, the task stays queued,
#                        /readyz says why; once the image is there (kind
#                        only), pods start again and the task completes
#   privacy              no pod name, hostname or IP appears in Multica
#
#   deploy/k8s/e2e/scenarios.sh
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

preflight
trap teardown EXIT
trap 'exit 130' INT TERM

step "bot account in two workspaces (departments a and b)"
bot_account a b
wsa=${workspaces[0]} wsb=${workspaces[1]}
template "$image" >"$state/pod.yaml"
# A tag the pod image's repository lacks: a registry answers NotFound, which
# breaks the pods at once as ErrImageNeverPull does in kind.
missing_image=${image%:*}:e2e-missing-$run
template "$missing_image" >"$state/pod-broken.yaml"
overrides 'a: {hold_timeout: 20s}'

step "manager: pool and clean runtimes, 4 pods, 1 warm, idle pods kept 10s"
start_manager SANDBOX_POD_MAX_IDLE=10s
watch_pods &
watcher=$!
ws=$wsa
rta=$(runtime pool)
rtca=$(runtime clean)
ws=$wsb
rtb=$(runtime pool)
ws=$wsa
agent_a=$(make_agent agent-a "$rta" '{"SANDBOX_FAKE_BRANCH":"handoff"}')
agent_b=$(make_agent agent-b "$rta" '{"SANDBOX_FAKE_BRANCH":"handoff"}')
clean=$(make_agent clean "$rtca")
oom=$(make_agent oom "$rta" '{"SANDBOX_FAKE_MEMORY":"1536"}')
slow=$(make_agent slow "$rta" '{"SANDBOX_FAKE_SLEEP":"45"}')
fast=$(make_agent fast "$rta")
ws=$wsb
fast_b=$(make_agent fast-b "$rtb")
slow_b=$(make_agent slow-b "$rtb" '{"SANDBOX_FAKE_SLEEP":"20"}')

# --- handoff across pods -------------------------------------------------------
step "handoff across pods (hold 20s, idle 10s)"
ws=$wsa
y=$(new_issue "handoff across pods" "$agent_a")
t1=$(wait_tasks "$y" 1 completed 180)
pa=$(lease_pod "$t1")
last_comment "$y" | grep -q 'branch handoff created' || fail "agent A did not create its branch: $(last_comment "$y")"
wait_for "agent A's pod $pa to be deleted after its hold" 120 pod_gone "$pa"
assign "$y" "$agent_b"
t2=$(wait_tasks "$y" 2 completed 180)
pb=$(lease_pod "$t2")
[ "$pb" != "$pa" ] || fail "agent B ran on agent A's pod $pa"
c=$(last_comment "$y")
case "$c" in *"earlier task files 0"*"branch handoff created"*) ;; *) fail "agent B found something of agent A's on $pb: $c" ;; esac
pass "handoff across pods: A ran on $pa, which was deleted after its hold; B ran on $pb, found no file and no branch of A's (only what A pushed would be there)"

# --- clean ----------------------------------------------------------------------
step "clean runtime (hold 20s)"
seen_before=$(leases | jq -r '.[].pod_id' | sort -u)
z=$(new_issue "clean z" "$clean")
tz1=$(wait_tasks "$z" 1 completed 180)
pc=$(lease_pod "$tz1")
id=$(leases | jq -r --arg t "$tz1" '[.[] | select(.task_id == $t)][0].pod_id')
grep -qxF "$id" <<<"$seen_before" && fail "the clean task ran on $pc, which had served before"
last_comment "$z" | grep -q 'earlier task files 0' || fail "the clean task's pod had files: $(last_comment "$z")"
if [ -z "$remote" ]; then
	# Pod templates cannot pause: nothing is held, the pod goes with its task.
	wait_for "the clean pod $pc to be deleted when its task ends" 60 pod_gone "$pc"
	comment "$z" "again"
	tz2=$(wait_tasks "$z" 2 completed 180)
	[ "$(lease_pod "$tz2")" != "$pc" ] || fail "the second clean task ran on the deleted pod $pc"
	pass "clean (pod templates): issue z got the new pod $pc, deleted when its task ended; the next task got another"
else
wait_for "$pc to be held" 30 pod_in_phase "$pc" held
wait_for "$pc to be paused in the sandbox service" 60 sandbox_paused "$pc"
comment "$z" "again"
w=$(new_issue "clean w" "$clean")
tz2=$(wait_tasks "$z" 2 completed 120)
[ "$(lease_pod "$tz2")" = "$pc" ] || fail "the issue's second clean task ran on $(lease_pod "$tz2"), want its held pod $pc"
case "$(last_comment "$z")" in *"earlier task files 0"*) fail "the second task did not find the first one's files on $pc" ;; esac
tw=$(wait_tasks "$w" 1 completed 120)
pw=$(lease_pod "$tw")
[ "$pw" != "$pc" ] || fail "another issue's clean task ran on $pc"
wait_for "the clean pod $pc to be deleted when its hold ends" 90 pod_gone "$pc"
comment "$z" "resume"
tz3=$(wait_tasks "$z" 3 completed 180)
pz3=$(lease_pod "$tz3")
[ "$pz3" != "$pc" ] || fail "the resumed task ran on the deleted pod"
last_comment "$z" | grep -q 'earlier task files 0' || fail "the resumed task's new pod had files"
pass "clean: issue z got the new pod $pc and again within its hold (paused between); issue w got $pw; after the hold the resume ran on the new pod $pz3 and completed"
fi

# --- out of memory -------------------------------------------------------------
step "out of memory (a 1.5 GiB task in a 1Gi pod)"
o=$(new_issue "out of memory" "$oom")
wait_tasks "$o" 1 failed 180 >/dev/null
err=$(task_error "$o" 1)
case "$err" in *"ran out of memory"*) ;; *) fail "the task failed with '$err', want the out-of-memory reason" ;; esac
# Stop Multica retrying it.
ws=$wsa call POST "/api/agents/$oom/archive" >/dev/null
nx=$(new_issue "after out of memory" "$fast")
wait_tasks "$nx" 1 completed 180 >/dev/null
pass "out of memory: the task failed with '$err'; the next task completed"

# --- restart -------------------------------------------------------------------
step "restart the manager mid-task"
r=$(new_issue "restart" "$slow")
tr=$(wait_tasks "$r" 1 running 120)
sleep 5
stop_manager
echo "manager stopped while task $tr runs"
overrides 'a: {hold_timeout: 10m}'
start_manager
grep -q 'dispatch record restored' "$state/manager.log" || fail "the new manager restored nothing"
wait_tasks "$r" 1 completed 120 >/dev/null
reason=$(leases | jq -r --arg t "$tr" '[.[] | select(.task_id == $t)][0].end_reason // empty')
[ "$reason" = "pod reported complete" ] || fail "task $tr's lease ended '$reason', want its completion relayed by the new manager"
[ "$(tasks "$r" | wc -l)" = 1 ] || fail "the issue has $(tasks "$r" | wc -l) tasks, want only the one that ran through the restart"
pass "restart: task $tr ran on through a manager restart; the new manager relayed its completion to Multica"

# --- restart before the task starts ---------------------------------------------
step "restart the manager before a placed task starts"
stop_manager
# Without the wake socket a pod takes a task placed on it at its next poll
# (every 30 seconds), which leaves time to kill the manager before it does.
start_manager SANDBOX_POOL_WAKE_INTERVAL=0
q=$(new_issue "restart before start" "$fast")
placed=""
for _ in $(seq 120); do
	id=$(tasks "$q" | jq -rs '.[0].id // empty')
	if [ -n "$id" ] && [ "$(task_state "$id")" = starting ]; then
		placed=$id
		crash_manager
		break
	fi
	sleep 0.5
done
[ -n "$placed" ] || fail "no task of issue $q was placed on a pod"
st=$(tasks "$q" | jq -rs '.[0].status')
[ "$st" = dispatched ] || fail "task $placed is $st upstream when the manager was killed, want dispatched (not started)"
echo "manager killed with task $placed placed on a pod and not started"
start_manager
restored=$(grep '"msg":"pod restored"' "$state/manager.log" | jq -r --arg t "$placed" 'select(.task_id == $t) | .task_state' | tail -n 1)
case "$restored" in placed | handed) ;; *) fail "the new manager restored task $placed as '$restored', want placed or handed" ;; esac
wait_tasks "$q" 1 completed 120 >/dev/null
[ "$(tasks "$q" | wc -l)" = 1 ] || fail "the issue has $(tasks "$q" | wc -l) tasks, want the one handed again, not a retry"
pass "restart before start: task $placed, $restored and not started when the manager was killed, was handed again by the new manager and completed"

# --- handoff on one pod --------------------------------------------------------
if [ -n "$remote" ]; then
step "handoff on one pod (hold 10m), paused between"
x=$(new_issue "handoff on one pod" "$agent_a")
tx1=$(wait_tasks "$x" 1 completed 180)
px=$(lease_pod "$tx1")
last_comment "$x" | grep -q 'branch handoff created' || fail "agent A did not create its branch: $(last_comment "$x")"
wait_for "$px to be held" 30 pod_in_phase "$px" held
gen1=$(sandbox_generation "$px")
wait_for "$px to be paused in the sandbox service" 60 sandbox_paused "$px"
resume_from=$(date +%s)
assign "$x" "$agent_b"
tx2=$(wait_tasks "$x" 2 completed 240)
echo "B's task completed $(($(date +%s) - resume_from))s after its assignment, a resume included (a new pod, the files restored)"
[ "$(lease_pod "$tx2")" = "$px" ] || fail "agent B ran on $(lease_pod "$tx2"), want the held sandbox $px"
gen2=$(sandbox_generation "$px")
[ "$gen2" -gt "$gen1" ] || fail "$px is at generation $gen2 after B, want past A's $gen1: it was not resumed"
last_comment "$x" | grep -q 'branch handoff found' || fail "agent B did not find A's branch: $(last_comment "$x")"
pass "handoff on one pod: agent B landed on the held sandbox $px and found agent A's unpushed branch"
pass "pause-resume: $px was Paused between A and B (generation $gen1), and B ran on generation $gen2"

step "paused restart: the manager restarts while $px is paused"
wait_for "$px to be paused again" 60 sandbox_paused "$px"
stop_manager
start_manager
grep -q '"msg":"pods adopted"' "$state/manager.log" || fail "the new manager adopted nothing"
sandbox_paused "$px" || fail "$px is $(sandbox_state "$px") after the restart, want still Paused"
comment "$x" "after the restart"
tx3=$(wait_tasks "$x" 3 completed 240)
[ "$(lease_pod "$tx3")" = "$px" ] || fail "the task after the restart ran on $(lease_pod "$tx3"), want the paused sandbox $px"
gen3=$(sandbox_generation "$px")
[ "$gen3" -gt "$gen2" ] || fail "$px is at generation $gen3, want past $gen2"
pass "paused-restart: the restarted manager kept $px paused and resumed it (generation $gen3) for the issue's next task"

step "resume fallback: the paused sandbox ends, the key's next task gets a fresh one"
wait_for "$px to be paused again" 60 sandbox_paused "$px"
sbx DELETE "/sandboxes/$px" >/dev/null
wait_for "the manager to forget $px" 60 sh -c "! curl -fsS '$ADMIN/v1/inventory' | jq -e --arg id '$px' '.pods[] | select(.id == \$id and .phase != \"failed\")' >/dev/null"
comment "$x" "after the sandbox ended"
tx4=$(wait_tasks "$x" 4 completed 180)
px4=$(lease_pod "$tx4")
[ "$px4" != "$px" ] || fail "the task ran on the ended sandbox $px"
[ "$(tasks "$x" | jq -rs '[.[] | select(.status == "failed")] | length')" = 0 ] || fail "a task of the issue failed: $(tasks "$x")"
[ "$(tasks "$x" | wc -l)" = 4 ] || fail "the issue has $(tasks "$x" | wc -l) tasks, want 4: the last ran once"
pass "resume-fallback: with $px ended while paused, the next task ran once on the fresh sandbox $px4 and nothing failed"

step "linger (SANDBOX_HOLD_LINGER=90s): the key's next task runs on the running pod, no resume"
stop_manager
start_manager SANDBOX_HOLD_LINGER=90s
l=$(new_issue "linger" "$fast")
tl1=$(wait_tasks "$l" 1 completed 180)
pl=$(lease_pod "$tl1")
lingered=$(date +%s)
wait_for "$pl to linger" 30 pod_in_phase "$pl" held
[ "$(sandbox_state "$pl")" = Running ] || fail "$pl is $(sandbox_state "$pl") while it lingers, want Running"
genl=$(sandbox_generation "$pl")
# The key's task is claimed against a warm pod, then runs on the lingering one.
wait_for "a warm pod to claim against" 60 sh -c "curl -fsS '$ADMIN/v1/inventory' | jq -e '[.pods[] | select(.phase == \"warm\")] | length > 0' >/dev/null"
comment "$l" "while it lingers"
tl2=$(wait_tasks "$l" 2 completed 120)
[ "$(lease_pod "$tl2")" = "$pl" ] || fail "the key's next task ran on $(lease_pod "$tl2"), want the lingering pod $pl"
[ "$(sandbox_generation "$pl")" = "$genl" ] || fail "$pl went from generation $genl to $(sandbox_generation "$pl"): it was resumed"
! grep '"msg":"paused pod resumed for its task"' "$state/manager.log" | grep -qF "$pl" || fail "the manager resumed $pl"
wait_for "$pl to be paused once its linger ends" 180 sandbox_paused "$pl"
pass "linger: the key's next task ran on the running pod $pl at generation $genl, no resume; after the linger it was paused ($(($(date +%s) - lingered))s)"
stop_manager
start_manager
fi

# --- skills and MCP ------------------------------------------------------------
step "skills and MCP: what Multica binds to an agent reaches it in the pod"
ws=$wsa
start_mcp_echo
marker=bound-$run-$RANDOM
skill=$(create_skill e2e-skill "$(printf -- '---\nname: e2e-skill\ndescription: e2e skill\n---\n\nsandbox-marker: %s\n' "$marker")")
server=$(create_mcp_server mcp-echo "$(jq -nc --arg u "$mcp_url" --arg s "$mcp_secret" '{type: "http", url: $u, headers: {Authorization: ("Bearer " + $s)}}')")
[ -n "$skill" ] && [ "$skill" != null ] && [ -n "$server" ] && [ "$server" != null ] || fail "could not create the skill ($skill) or the MCP server ($server) in Multica"
agent_env=$(jq -nc --arg m "$marker" '{SANDBOX_FAKE_MCP_ARG: $m}')
with=$(make_agent with-skill-mcp "$rta" "$agent_env")
without=$(make_agent without-skill-mcp "$rta" "$agent_env")
bind_skill "$with" "$skill"
bind_mcp "$with" "$server"
s1=$(new_issue "skills and mcp" "$with")
wait_tasks "$s1" 1 completed 180 >/dev/null
c=$(last_comment "$s1")
case "$c" in *"; skill e2e-skill (marker $marker)"*) ;; *) fail "the bound skill did not reach the agent with its marker: $c" ;; esac
case "$c" in *"; mcp mcp-echo: echo $marker (tools echo)"*) ;; *) fail "the agent did not get an answer from the bound MCP server: $c" ;; esac
# The library entries reach nobody until bound: the agent without them sees neither.
s2=$(new_issue "skills and mcp, nothing bound" "$without")
wait_tasks "$s2" 1 completed 180 >/dev/null
c2=$(last_comment "$s2")
case "$c2" in *"e2e-skill"* | *"mcp-echo"*) fail "the agent with nothing bound got the skill or the MCP server: $c2" ;; esac
# The server's secret stays between Multica, the manager's relay and the pod's
# daemon: not in the manager's log, its audit log, or any pod's log.
leaked=""
for f in "$state/manager.log" "$state/audit.jsonl" "$state/pods-seen"; do
	grep -qF "$mcp_secret" "$f" && leaked="$leaked $f"
done
if [ -n "$admin" ]; then
	npods=$(each_pod echo | grep -c . || true)
	[ "$npods" -gt 0 ] || fail "no pod to look for the MCP secret in"
	each_pod pod_logs >"$state/pod-logs" 2>"$state/pod-logs.err"
	grep -qF "$mcp_secret" "$state/pod-logs" && leaked="$leaked pod-logs"
	# Once the task is over, its mcp-config file is gone with the rest of the task.
	each_pod pod_files_with_secret >"$state/pod-files-with-secret" 2>>"$state/pod-logs.err"
	[ -s "$state/pod-files-with-secret" ] && leaked="$leaked $(tr '\n' ' ' <"$state/pod-files-with-secret")"
	echo "the skill's file in the pod: $(each_pod pod_skill_file | head -n 1)"
	logs="the logs ($(wc -l <"$state/pod-logs") lines) and HOME files of $npods pods"
else
	logs="pods (not checked: no admin context)"
fi
[ -z "$leaked" ] || fail "the MCP server's secret appears in:$leaked"
stop_mcp_echo
pass "skills-and-mcp: the agent with the skill and MCP server bound saw 'skill e2e-skill (marker $marker)' and 'mcp mcp-echo: echo $marker'; the agent with none bound saw neither; the secret is not in the manager's log, its audit log or $logs"

# --- budget --------------------------------------------------------------------
if [ -n "$remote" ]; then
step "budget: 2 pods, paused pods take no room"
stop_manager
delete_managed_pods >/dev/null
overrides 'a: {hold_timeout: 10m}
b: {hold_timeout: 10m}'
start_manager SANDBOX_MAX_PODS=2 SANDBOX_WARM_PODS=1
ws=$wsb
b1=$(new_issue "budget b1" "$fast_b")
pb1=$(lease_pod "$(wait_tasks "$b1" 1 completed 180)")
ws=$wsa
a1=$(new_issue "budget a1" "$fast")
pa1=$(lease_pod "$(wait_tasks "$a1" 1 completed 180)")
wait_for "$pb1 to be paused" 60 sandbox_paused "$pb1"
wait_for "$pa1 to be paused" 60 sandbox_paused "$pa1"
echo "paused: $pb1 (b), $pa1 (a); the budget of 2 is free for running pods"
ws=$wsb
b2=$(new_issue "budget b2" "$fast_b")
ws=$wsa
a2=$(new_issue "budget a2" "$fast")
pb2=$(ws=$wsb lease_pod "$(ws=$wsb wait_tasks "$b2" 1 completed 180)")
pa2=$(lease_pod "$(wait_tasks "$a2" 1 completed 180)")
pod_exists "$pb1" && pod_exists "$pa1" || fail "a paused sandbox was deleted for the budget"
pass "budget: with $pb1 and $pa1 paused, b2 ran on $pb2 and a2 on $pa2 within a budget of 2; no paused sandbox was deleted"
fi

# --- owner ----------------------------------------------------------------------
if [ -n "$owner" ]; then
	step "owner: the pods belong to deployment $owner"
	uid=$(k get deployment "$owner" -o jsonpath='{.metadata.uid}')
	pods=$(managed_pods)
	[ -n "$pods" ] || fail "no pod to check"
	for p in $pods; do
		o=$(k get pod "$p" -o jsonpath='{range .metadata.ownerReferences[*]}{.kind}/{.name}/{.uid}/{.blockOwnerDeletion}{"\n"}{end}')
		[ "$o" = "Deployment/$owner/$uid/false" ] || fail "pod $p is owned by '$o', want Deployment/$owner/$uid/false"
	done
	n=$(wc -w <<<"$pods")
	# Only the dev stand-in is deleted, and put back from deploy/k8s/dev; the
	# kubeconfig may not delete deployments, so the kind admin context does.
	if [ "$owner" = sandbox-e2e-owner ] && [ -n "$admin" ]; then
		# Deleting the manager's Deployment stops the manager too.
		stop_manager
		adminctl --context "$admin" -n "$NS" delete deployment "$owner" --wait=true >/dev/null
		wait_for "Kubernetes to delete the $n pods the deployment owned" 90 no_managed_pods
		adminctl --context "$admin" -n "$NS" apply -f "$root/deploy/k8s/dev/owner.yaml" >/dev/null
		deleted="; deleting the deployment had Kubernetes delete all $n pods"
	else
		deleted="; deletion not checked (only the kind stand-in sandbox-e2e-owner is deleted)"
	fi
	pass "owner: all $n pods are owned by deployment $owner (not blocking its deletion)$deleted"
fi

# --- a pod that cannot start ---------------------------------------------------
# With the sandbox service its runtime holds the template: a missing image is
# the service's to report, not the manager's.
if [ -z "$remote" ]; then
step "a pod that cannot start (its image is missing)"
stop_manager
delete_managed_pods >/dev/null
cp "$state/pod-broken.yaml" "$state/pod.yaml"
start_manager SANDBOX_POD_START_TIMEOUT=20s SANDBOX_WARM_PODS=1
ws=$wsa
nostart=$(make_agent nostart "$rta")
n=$(new_issue "cannot start" "$nostart")
wait_for "the pods to break" 60 sh -c "curl -fsS '$ADMIN/v1/inventory' | jq -e '.broken // empty' >/dev/null"
inv=$(inventory)
broken=$(jq -r .broken <<<"$inv")
case "$broken" in *"image cannot be pulled"*"Check the image in the pod template"*) ;; *) fail "broken = '$broken', want the image and what to check" ;; esac
jq -e '.failures[0] | .kind == "image" and .phase == "start" and .permanent' <<<"$inv" >/dev/null ||
	fail "latest failure $(jq -c '.failures[0]' <<<"$inv"), want a permanent image start failure"
ready=$(curl -sS -o "$state/readyz" -w '%{http_code}' "http://127.0.0.1:$pod_port/readyz")
# Still ready, so the pods reach it, but degraded, and why.
[ "$ready" = 200 ] && jq -e '.status == "degraded" and (.reason | contains("pods do not start"))' "$state/readyz" >/dev/null ||
	fail "/readyz = $ready $(cat "$state/readyz"), want 200 degraded: pods do not start"
most=0
for _ in $(seq 20); do
	c=$(managed_pods | grep -c . || true)
	[ "$c" -gt "$most" ] && most=$c
	sleep 2
done
[ "$most" -le 1 ] || fail "$most pods at once while broken, want one at a time"
st=$(tasks "$n" | jq -rs '.[0].status')
[ "$st" = queued ] || fail "the task is $st while no pod can start, want queued"
echo "broken: $broken; at most $most pod at a time for 40s; the task queued; /readyz degraded"
cluster=${E2E_KIND_CLUSTER:-}
if [ -z "$cluster" ] && command -v kind >/dev/null && kind get clusters 2>/dev/null | grep -qx sandbox-dev; then cluster=sandbox-dev; fi
if [ -n "$cluster" ]; then
	docker tag "$image" "$missing_image"
	kind load docker-image --name "$cluster" "$missing_image" >/dev/null
	wait_for "pods to start again" 330 sh -c "curl -fsS '$ADMIN/v1/inventory' | jq -e '(.broken // \"\") == \"\"' >/dev/null"
	wait_tasks "$n" 1 completed 180 >/dev/null
	ready=$(curl -fsS "http://127.0.0.1:$pod_port/readyz" | jq -r .status)
	[ "$ready" = ok ] || fail "/readyz says $ready after pods started again, want ok"
	recovered="; once the image was loaded, pods started again without a restart and the task completed"
else
	recovered="; recovery not checked (no kind cluster to load the image into)"
fi
ws=$wsa call POST "/api/agents/$nostart/archive" >/dev/null
pass "cannot start: a missing image broke the pods at once, one pod at a time tried, the task stayed queued and /readyz said why$recovered"
stop_manager
delete_managed_pods >/dev/null
if [ -n "$cluster" ]; then
	# Remove the tag only: the image is the pod image under another name, and
	# removing it by ID (crictl rmi) would remove that too.
	for node in $(kind get nodes --name "$cluster"); do
		docker exec "$node" ctr -n k8s.io images rm "docker.io/library/$missing_image" >/dev/null 2>&1 || true
	done
	docker rmi "$missing_image" >/dev/null 2>&1 || true
fi
template "$image" >"$state/pod.yaml"
fi

privacy

step "all scenarios passed"
printf '  %s\n' "${passed[@]}"
