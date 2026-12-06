# Managed Sandbox

Runs Multica agent tasks in centrally run execution environments, so members get a cloud runtime without a machine of their own.

## Language

**Managed Sandbox**:
The product name members see for the cloud runtime the pool provides. Used only in product-facing names.
_Avoid_: Using "sandbox" for a pod or for the pool

**Pool**:
The pods the manager runs tasks on. The manager creates them in one namespace, up to its budget.
_Avoid_: Sandbox pool, cluster, pool size

**Pod**:
One execution environment that runs the stock Multica daemon and agent CLIs. It runs one task at a time and is deleted, never reset. With the sandbox service it is a sandbox there: its ID outlives its Kubernetes pods, since a pause lets the Kubernetes pod go and a resume starts the next one (the next generation) with the same files.
_Avoid_: Sandbox (outside the sandbox service's API), container, pool pod, worker, slot

**Pod token**:
The credential that identifies one pod to the manager for as long as the pod exists. The sandbox service sets it in the pod's environment (`SANDBOX_POD_TOKEN`, values starting `mpt_`) when it creates the pod. Go identifiers spell it `ticket` (`PodTicketEnv`), since scanners take any string named "token" for a hard-coded credential.
_Avoid_: Pod IP, boot nonce, pool placeholder

**Manager**:
The program that acts as a daemon toward the Multica server and as the server toward the pods' daemons, and decides which pod runs which task. It reaches pods only through the sandbox service.
_Avoid_: Broker, controller, pool manager

**Leader**:
The one replica of the manager that works and serves, elected in the manager's database for a term; the other replica, the follower, forwards what it is asked to the leader and waits to take over. Every write of the dispatch record is fenced by the leader's term.
_Avoid_: Master, primary, active manager

**Core**:
The part of the manager that carries out the policy's decisions and keeps the dispatch record. It knows tenants, opaque tasks and pod IDs only.
_Avoid_: Broker, dispatcher, scheduler

**Dispatch record**:
The core's record of the pods it holds and the tasks it claimed, from claim to end, kept in the manager's Postgres database. A restarted manager takes over from it. A task in it is placed (on a pod or waiting for one), handed (its pod was given it and has not reported it started), running or ended.
_Avoid_: State on the pods, pod record, annotations

**Policy**:
The pure part of the core's decisions:
- which tenant claims next;
- where a claimed task goes;
- whether a pod may be created;
- which pod is deleted when the budget is full;
- when holds end.

It knows no Kubernetes and no Multica. It lives in `internal/policy` (formerly `internal/lending`, the "lending policy").
_Avoid_: Lending policy, scheduler, placement engine

**Task source**:
The part of the manager that is the one daemon Multica sees: it follows the bot account's workspaces, registers and heartbeats their runtimes, and claims and fails tasks when the core says so.
_Avoid_: Upstream adapter, Multica client

**Pool side**:
The part of the manager that serves the pods: the sandbox service, and the Multica server it plays toward the daemon in each pod.
_Avoid_: Worker gateway, executor

**Sandbox service**:
The module that owns the pods themselves. Callers use it through Create, Delete, PutFiles, GetFiles and Exec. It creates pods from the operator's pod template through the Kubernetes API, watches them, and deletes them.
_Avoid_: Pod manager, provider, runtime, executor

**Pod template**:
The Pod YAML the operator provides (`SANDBOX_POD_TEMPLATE`). It sets the image, resources, probes, security context and anything else of the pod. The sandbox service fills in only the pod's name, its own label, restart policy, owner, pod token and one daemon task slot (`MULTICA_DAEMON_MAX_CONCURRENT_TASKS=1`), and a neutral hostname (`sandbox`) when the template sets none.
_Avoid_: Pod spec (for the file), manifest

**Acquire**:
Taking a ready pod that serves no one from the sandbox service (a successful Create), so the manager may run tasks on it.
_Avoid_: Create (outside the interface), allocate, check out

**Hand back**:
Returning an acquired pod to the sandbox service (Delete). The pod is deleted, paused or not.
_Avoid_: Delete (outside the interface), release, free, reset

**Lease**:
The period during which one pod runs one task.
_Avoid_: Claim, assignment, allocation

**Pool runtime**:
The runtime kind whose tasks may use an idle pod of their department that served another key.
_Avoid_: Shared runtime, default runtime

**Clean runtime**:
The runtime kind whose pods never serve another key. A clean task gets its key's held pod or a pod that has served no one.
_Avoid_: Fresh runtime, isolated runtime

**Key**:
The issue a task belongs to, else its chat session. A pod is held for one key. Tasks with neither have no key and are never held.
_Avoid_: Affinity key, sharing key, binding key

**Hold**:
The time after a task ends during which its pod waits, paused, for the next task of the same key, up to the department's hold timeout (12 hours by default) and the sandbox service's `paused_ttl`. The key's next task resumes it; once the hold ends, the pod is deleted. It is never guaranteed: a resume that fails, or a pause, gives the key a fresh pod. Work that a later pod must see is pushed by the agent.
_Avoid_: Grace, keep-alive, warm pod, binding

**Pause**:
What the sandbox service does to a held pod: it archives the pod's declared files to object storage and deletes its Kubernetes pod. A paused pod costs storage only. An idle pod is not paused: a pause earns its place only for a key.
_Avoid_: Suspend, hibernate, stop

**Resume**:
Starting a paused pod again, the next generation under the same ID, its files restored, for a task placed on it. Its daemon registers anew and picks the task up.
_Avoid_: Wake (the service's word for a resume on access), restore (the service's word for unpacking the files)

**Warm pod**:
A new, ready pod that has served no one and belongs to no department or runtime kind until its first task.
_Avoid_: Free pod, spare, standby

**Idle pod**:
A pool runtime pod whose task had no key, or ran with no hold, kept running in the budget. The department's next pool task, of any key, takes it before a warm pod, with no resume. It is deleted after its maximum idle lifetime, or sooner when queued work needs its room (eviction). A held pod whose hold ended is deleted, not made idle.
_Avoid_: Free pod, free (for an idle pod)

**Budget**:
The most pods that run at once (`SANDBOX_MAX_PODS`): warm, starting, running and idle pods. Held pods are paused and do not count. Every pod start, a create or a resume, needs room; a resume asked with no room is refused, and the manager plans it again with the budget full (a warm or idle pod gives way, or the task waits). A held pod resumes in place of the warm or idle pod its claim was made against when the budget is full. A running pod is never deleted to make room.
_Avoid_: Capacity, slots, pool size, quota

**Tenant**:
What the policy scopes quota, guarantees and keys to. For Multica it is a workspace; the policy knows nothing else of it.
_Avoid_: Workspace (inside the policy), customer

**Occupancy**:
The pods a workspace takes up, counted in whole pods by fair sharing: its running pods and the pods its claims in flight were made against. Its held pods, paused, and its idle pods take up nothing.
_Avoid_: Usage, load

**Guarantee**:
The number of pods kept for one workspace: while it occupies fewer, no other workspace may take the rest. Its reserved part is kept even when it has nothing to run; its lent part only while it has work.
_Avoid_: Reservation (a ready pod exists before each claim instead), minimum, floor

**Reserved part**:
The part of a guarantee never lent: `guarantee - lending_limit`, scaled with the guarantee. A task inside it starts at once.
_Avoid_: Reservation, nominal quota

**Lending limit**:
The part of a workspace's guarantee other workspaces may borrow while it has nothing to run (`lending_limit`, 0 by default). A borrowed pod comes back when the borrower's task on it ends; nothing is preempted.
_Avoid_: Borrowing limit (that would cap a borrower; the quota does)

**Weight**:
A workspace's share of the pods beyond the guarantees: the next claim goes to the workspace that would have the least occupancy beyond its guarantee per unit of weight once it took the pod.
_Avoid_: Priority (that orders tasks within one workspace)

**Quota**:
The most pods one workspace's running tasks may occupy at once; held and idle pods do not count against it.
_Avoid_: Limit, max leases

**Pod failure**:
A pod that could not be created, did not start, or was lost once ready, classified by phase (create, start, run) and kind (oom, evicted, image, refused...). A permanent failure recurs on every pod until an operator acts.
_Avoid_: Error, crash

**Pod owner**:
The Deployment, normally the manager's own, that every new pod carries an owner reference to (`SANDBOX_POD_OWNER`): tools such as Argo CD show the pods under it, and deleting it deletes them.
_Avoid_: Parent, controller (the reference is not a controller one)

**Broken**:
The pods' state once a permanent failure happened or `SANDBOX_POD_START_FAILURES` pods in a row failed to start: one pod at a time tries until one gets ready, which clears it.
_Avoid_: Degraded, down, halted

**Eviction**:
Deleting an idle pod for queued work: a claim that may take a pod has a queued task, the budget is full, and the pods starting do not cover the queued work. An idle pod of a department with nothing queued goes first, then the one idle longest. Held pods are paused and take no room, so no hold is ended for the budget, and a running task is never evicted.
_Avoid_: Preemption, reclaim
