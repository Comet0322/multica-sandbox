#!/usr/bin/env bash
# Measures one resume of a locked sandbox whose snapshot is near the
# runtime's max_size (Acceptance 2 of plan.md), through the manager as a
# member's task would, against sandbox service v0.5.1 on kind.
#
#   E2E_SANDBOX_SERVICE_URL=... E2E_SANDBOX_SERVICE_KEY_FILE=... \
#   .scratch/sandbox-service-v0.5.1/measure-resume.sh [MiB, default 1000]
#
# A key's first task runs; while its hold lingers, MiB of random bytes (zstd
# cannot shrink them) are written into the daemon's workspaces. The hold
# pauses the sandbox, the key's next task resumes it. The manager runs with
# SANDBOX_POD_START_TIMEOUT=20m so its own deadline cuts nothing: what is
# measured is the service's resume. Printed, and in $E2E_STATE/resume.txt:
# the pause; the resume from the manager's call to Running at the new
# generation; and in the new pod, its scheduling, the restore init
# container's run (the archive streamed in by the service, its sha256 taken
# on the way, then unpacked), and what an unpack and a sha256 of the same
# bytes take on their own in the restore container's image.
set -euo pipefail
mib=${1:-1000}
export E2E_SANDBOX_SERVICE_RUNTIME=${E2E_SANDBOX_SERVICE_RUNTIME:-multica-locked}
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
# shellcheck source=../../deploy/k8s/e2e/lib.sh
. "$root/deploy/k8s/e2e/lib.sh"
[ -n "$remote" ] || { echo "set E2E_SANDBOX_SERVICE_URL" >&2; exit 2; }
sns=${E2E_SANDBOX_NAMESPACE:-sbx-locked}
sk() { adminctl --context "$admin" -n "$sns" "$@"; }
out=$state/resume.txt
note() { echo "$*" | tee -a "$out"; }
ts() { date +%s.%N; }
secs() { printf '%.1f' "$(echo "$2 - $1" | bc)"; }
k8s_secs() { echo $(($(date -d "$2" +%s) - $(date -d "$1" +%s))); }

preflight
trap teardown EXIT
trap 'exit 130' INT TERM
bot_account measure
ws=${workspaces[0]}
template "$image" >"$state/pod.yaml"
: >"$state/overrides.yaml"
start_manager SANDBOX_HOLD_LINGER=150s SANDBOX_POD_START_TIMEOUT=20m
watch_pods &
watcher=$!
agent=$(make_agent measure "$(runtime pool)" '{"SANDBOX_FAKE_BRANCH":"measure"}')
issue=$(new_issue "resume near max_size" "$agent")
t1=$(wait_tasks "$issue" 1 completed 300)
sid=$(lease_pod "$t1")
gen1=$(sandbox_generation "$sid")

step "fill the workspaces: $mib MiB of random bytes while the hold lingers"
# The held pod is the one where the task left its branch: the manager binds
# warm pods too, whose daemon runs no task.
kpod=""
for p in $(sk get pods -l "$REMOTE_LABEL" --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}'); do
	sk exec "$p" -c daemon -- sh -c 'find /home/pod/workspaces -maxdepth 3 -name .sandbox-fake-repo | grep -q .' 2>/dev/null && kpod=$p && break
done
[ -n "$kpod" ] || fail "no bound pod of $sid in $sns"
sk exec "$kpod" -c daemon -- sh -c "head -c ${mib}M /dev/urandom >/home/pod/workspaces/measure.bin && sha256sum /home/pod/workspaces/measure.bin" >"$state/measure.sha256"
note "sandbox $sid (pod $kpod, generation $gen1): wrote $mib MiB, sha256 $(cut -c1-12 "$state/measure.sha256")"

step "the hold pauses the sandbox"
not_running() { [ "$(sandbox_state "$sid")" != Running ]; }
wait_for "$sid to start pausing" 300 not_running
wait_for "$sid to be paused" 1200 sandbox_paused "$sid"
note "pause: $(grep '^{' "$state/manager.log" | jq -r --arg p "$sid" 'select(.msg == "pod paused" and .pod == $p) | .after' | head -n 1) from the manager's pause call to Paused"
sbx GET "/sandboxes/$sid" >"$state/sandbox-paused.json"

step "the key's next task resumes it"
comment "$issue" "again, after the pause"
r0=$(ts)
seen=""
while :; do
	st=$(sandbox_state "$sid")
	g=$(sandbox_generation "$sid")
	[ "$st" = "$seen" ] || { echo "$(secs "$r0" "$(ts)") s: $st (generation $g)"; seen=$st; }
	if [ "$st" = Running ] && [ "$g" -gt "$gen1" ]; then break; fi
	case $st in Failed | Stopping | "") fail "the resume ended $st" ;; esac
	[ "$(secs "$r0" "$(ts)" | cut -d. -f1)" -lt 1500 ] || fail "no resume in 25 minutes"
	sleep 0.5
done
r1=$(ts)
note "resume: $(secs "$r0" "$r1") s from the comment to Running at generation $g"
t2=$(wait_tasks "$issue" 2 completed 600)
# What SANDBOX_POD_START_TIMEOUT is held against: the manager's resume call
# (askedAt) to its listing seeing the new generation Running.
mlog() { grep '^{' "$state/manager.log" | jq -r --arg p "$sid" --arg m "$1" 'select(.msg == $m and .pod == $p) | .time' | head -n 1; }
note "resume in the manager: $(secs "$(date -d "$(mlog "pod resuming")" +%s.%N)" "$(date -d "$(mlog "pod resumed")" +%s.%N)") s from its resume call to the new generation Running (the deadline it holds is SANDBOX_POD_START_TIMEOUT)"
last_comment "$issue" | grep -q 'branch measure found' || fail "the resumed task did not find the first task's branch"

step "where the resume went, in the new pod"
npod=$(sk get pods -l "$REMOTE_LABEL" -o json | jq -r '[.items[] | select(any(.spec.initContainers[]?; .name == "restore"))] | sort_by(.metadata.creationTimestamp) | last | .metadata.name')
sk get pod "$npod" -o json >"$state/resumed-pod.json"
created=$(jq -r .metadata.creationTimestamp "$state/resumed-pod.json")
rs=$(jq -r '.status.initContainerStatuses[] | select(.name == "restore") | .state.terminated.startedAt' "$state/resumed-pod.json")
rf=$(jq -r '.status.initContainerStatuses[] | select(.name == "restore") | .state.terminated.finishedAt' "$state/resumed-pod.json")
dstart=$(jq -r '.status.containerStatuses[] | select(.name == "daemon") | .state.running.startedAt' "$state/resumed-pod.json")
note "pod $npod: created $created; restore container $rs to $rf ($(k8s_secs "$rs" "$rf") s: bind, stream with sha256, unpack); daemon started $dstart ($(k8s_secs "$rf" "$dstart") s later); $(k8s_secs "$created" "$rs") s from create to the restore container"
sk exec "$npod" -c daemon -- sha256sum /home/pod/workspaces/measure.bin | cmp -s - "$state/measure.sha256" ||
	fail "the $mib MiB file did not come back in $npod: not the held pod's, or the restore lost it"
note "the $mib MiB file came back intact (same sha256)"
# The unpack and the sha256 on their own, five times each, in the restore
# container's image (execd's) on this host, where kind's node runs: the
# same number of random bytes, archived as a pause archives them.
eimg=$(jq -r '.spec.initContainers[] | select(.name == "restore") | .image' "$state/resumed-pod.json")
mkdir -p "$state/unpack"
times=$(docker run --rm --user "$(id -u):$(id -g)" --entrypoint sh -v "$state/unpack:/w" "$eimg" -c '
	set -e
	now() { cut -d" " -f1 /proc/uptime; }
	cd /w && head -c $(($1 * 1048576)) /dev/urandom >m.bin && tar --zstd -cf m.tar.zst m.bin && rm m.bin
	for i in 1 2 3 4 5; do
		mkdir u && s=$(now) && tar --zstd --no-overwrite-dir -xpf m.tar.zst -C u && e=$(now)
		s2=$(now) && sha256sum m.tar.zst >/dev/null && e2=$(now)
		echo "$(echo "$e - $s" | bc) $(echo "$e2 - $s2" | bc)"; rm -rf u
	done
	echo "size $(stat -c %s m.tar.zst)"' sh "$mib")
rm -rf "$state/unpack"
note "the same bytes in $eimg on this host (5 runs): archive $(sed -n 's/^size //p' <<<"$times") bytes; unpack $(grep -v size <<<"$times" | awk '{print $1}' | sort -n | awk '{a[NR]=$1} END {printf "median %.1f s, range %.1f to %.1f", a[3], a[1], a[5]}'); sha256 $(grep -v size <<<"$times" | awk '{print $2}' | sort -n | awk '{a[NR]=$1} END {printf "median %.1f s, range %.1f to %.1f", a[3], a[1], a[5]}')"
stop_manager
step "measured"
cat "$out"
