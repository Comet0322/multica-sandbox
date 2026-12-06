# Holds are paused sandboxes; the budget counts pods that run

A task's key (its issue, else its chat session) keeps its pod for the key's next task, so a handoff finds the previous agent's unpushed work. Until v0.1.0 the pod kept running through the hold: held and idle pods filled the budget, so the hold timeout was short (10 minutes) and a full budget evicted them, idle before held, from the department furthest over its share.

The sandbox service (v0.3.0) pauses a sandbox: it archives the runtime's declared files to object storage and deletes the Kubernetes pod; a resume starts a new pod, the next generation under the same sandbox ID, with the files restored. So a held or idle pod is now a paused sandbox. It costs storage only, so:

- the **budget** (`SANDBOX_MAX_PODS`) counts the pods that run, warm, starting and running; paused ones do not count, and **nothing is evicted**: a full budget waits for a running task to end;
- **occupancy** for fair sharing counts running pods and claims in flight, not paused ones; the **quota** never counted held pods;
- the **hold timeout** defaults to 12 hours, the service's default `paused_ttl`, which caps it anyway;
- a task placed on a paused sandbox **resumes** it, which needs a pod: room in the budget, or the warm pod its claim was made against, which is deleted to make room.

The dispatch record does not change: a pod row in phase held or idle is a paused sandbox, warm or running a running one. A new leader adopts each with that wanted state, and the pool side brings every sandbox to its wanted state on each listing, asking the service again when nothing is on its way (both calls are idempotent there). A pause or resume the service gives up on, a resumed pod whose daemon does not call in time, and a paused sandbox the service ends (`paused_ttl`, expiry) are reported as the pod lost: a task placed there had not started, so it takes a fresh pod and runs once. The incarnation being paused is never handed a task; a resumed sandbox serves once the service lists its next generation running.

Pod-template mode (`SANDBOX_POD_TEMPLATE`, kind only) cannot pause: its pause fails, so the core hands the pod back, and in that mode nothing is held.

## Considered options

- **Keep the pod running for a short hold, then pause.** Spares a quick follow-up the resume, at the cost of a third post-task state, running pods in the budget again, and eviction kept for them. Not taken: one rule (a pod runs only while it has a task, or is warm) is simpler to reason about and to operate; if the resume's latency hurts, the service can resume into a warm pod (`.scratch/v0.2.0-sandbox-service/service-issues/01-resume-into-a-warm-pod.md`).
- **Snapshot without pausing, and create a new sandbox from the snapshot for the key's next task.** The service supports it, but the manager would track snapshots per key, their retention, and their deletion; a paused sandbox is the same files with the service keeping that state.
- **Remove pod-template mode.** It is the zero-dependency path in kind and the only place the manager classifies pod failures itself; removing it would rewrite every end-to-end scenario at once. The integration tests moved to a fake of the service instead.

## Consequences

- The key's next task waits for a pod start and the restore, not a running pod. The live check measures it.
- What a handoff keeps is the runtime's `snapshot` (the daemon's `workspaces`, `.claude`, caches; never `.multica`, which holds the daemon's token). Processes and memory are gone, as with any task end.
- The manager's runtime in the service needs a `snapshot` and no `idle_policy`: the daemon talks to the manager, not through the service's gateway, so the service would see a running task as idle and pause it, which the manager reports as the pod lost.
- Supersedes the hold and eviction parts of ADR 0009.
