# Architecture

The sandbox manager runs Multica tasks on pods it creates through the
Kubernetes API, one task at a time per pod. Toward Multica it is one ordinary
local daemon of one bot account; toward each pod it is the Multica server.
Multica and the daemon in the pods are stock: nothing in them knows the
manager exists.

```
Multica server ──/api/daemon/* (bot PAT)── task source ─┐
      ▲                                                  │
      │ task reports, agent calls (relayed)            core ── policy
      │                                                  │  └── store ── Postgres (dispatch record)
      │                                                  │
      └──────────────────────────────────── pool side ──┴── sandbox service ── Kubernetes API
                                                │                                   │
                                                └── daemon protocol ── pods (tini + stock daemon + agent CLIs)
```

Terms follow [GLOSSARY.md](../GLOSSARY.md). How to run it is in the
[deployment guide](DEPLOYMENT.md).

## Components and their jobs

| Component | Package | Job | Knows nothing of |
| --- | --- | --- | --- |
| Task source | `internal/multica/tasksource` | The one daemon Multica sees. Follows the bot account's workspaces, registers a pool and a clean runtime set in each (each under its own daemon ID), heartbeats them, reads their pending lists, claims tasks and reports failures. | Pods, Kubernetes |
| Core | `internal/core` | Carries out the policy's decisions: acquire, claim, place, hold, delete, fail. Keeps the dispatch record (the pods it holds, every task it claimed from claim to end) in its store, and reconciles it with Multica. | Multica, Kubernetes (it sees tenants, opaque tasks and pod IDs) |
| Store | `internal/store` | Keeps the dispatch record in Postgres, so a restarted manager takes over from it. Encrypts each task's payload, and keeps it only until the task runs. Holds the one leadership of the replicas, and writes the record only in the term it was elected in. | Multica, Kubernetes |
| Policy | `internal/policy` | Pure decisions: which department claims next, where a claimed task goes, whether a pod may be created, when a pod is paused and resumed, when holds and idle pods end. | Anything outside itself |
| Pool side | `internal/multica/pool` | Plays the Multica server toward each pod's daemon: authenticates it by its pod token, answers its registration, hands its claim the task the core placed on its pod, and relays its reports and its agents' calls upstream. | The policy |
| Sandbox service | `internal/sandbox` | Creates pods from the operator's pod template, watches them, keeps the warm pods, deletes pods that do not start in time, and reports lost pods with their reason. At start it adopts the pods the dispatch record holds and deletes the others. With `SANDBOX_SERVICE_URL`, takes them from the sandbox service instead ([SANDBOX-SERVICE.md](SANDBOX-SERVICE.md)). | Multica, workspaces, tasks |
| Manager | `internal/manager`, `cmd/sandbox-manager` | Wires the parts together, reads the settings, serves the admin API and the dispatch page. Runs one replica: a follower, which forwards what it is asked to the leader, until it leads; the only one that works and serves while it does. | |
| Pod | `deploy/Dockerfile.pod` | `tini` and the stock daemon, which runs one agent CLI per task as a non-root user. | The manager's internals |

The import rules that keep these apart are tested (`imports_test.go` in each
package; see [AGENTS.md](../AGENTS.md)).

## The life of a task

1. **A department is picked.** Every dispatch tick (1 second) the task source
   reads the pending list of each runtime in each workspace. The policy picks
   the department to claim for by fair share, then its oldest task of the
   highest priority.
2. **A pod is ready first.** Nothing is claimed without a pod for it: an
   idle pod of the department (pool runtime), else a warm pod. If there is
   none, the core asks the sandbox service for one, or, with the budget full,
   deletes an idle pod to make room (see below). Until a pod is ready the
   task stays queued in Multica.
3. **The task is claimed** upstream for that department's runtime of that
   kind. Its **key** is its issue, else its chat session.
4. **The task is placed.** The policy places it by its kind:
   - pool: its key's held pod, else an idle pod of its department, else a
     warm pod, else a new pod;
   - clean: its key's held pod, else a warm pod, else a new pod.

   The pod readied for the claim stays warm if the task goes elsewhere.
5. **The pod runs it.** The core sends the pod's daemon a wake hint; the
   daemon claims from the pool side and gets that task, runs the agent CLI,
   and reports start, progress, messages and the result through the pool
   side, which relays them to Multica with the bot's PAT. The agent calls
   Multica with the task token Multica issued, through the manager. The
   task is in the dispatch record before its pod gets it, and the pod gets
   it again on every claim until its start report reaches Multica, so a
   lost answer or a manager restart costs nothing. The daemon runs one task
   at a time, so it claims only while it runs none.
6. **The task ends.** With a key, the pod is **held**, paused, for it for
   the department's hold timeout, so the issue's next task (the same agent
   again, or the next agent of a handoff) lands on it. Without a key, or with
   no hold, a pool runtime pod becomes **idle** at once, running, free for
   any task of its department, and a clean pod is deleted. An idle pod is
   deleted after its maximum idle lifetime, or sooner for the budget.
7. **The hold ends.** The pod is deleted, pool or clean: its key's next task
   did not come.

A pod whose task cannot finish (out of memory, evicted, its daemon exited, the
pod deleted) is deleted, and the task is failed in Multica with what happened
and what to do next. The sandbox service classifies every pod failure by
phase (create, start, run) and kind, and keeps the latest for the dispatch
page. With `SANDBOX_POD_OWNER`, every pod is owned by the
manager's Deployment, so Argo CD and `kubectl` show the pods under it and
deleting it deletes them. A restarted manager takes over from its dispatch
record: running tasks run on, a task placed or handed but not started is
handed to its pod again, held pods stay paused for the rest of their hold
and idle pods keep running. Every other pod
is deleted, and warm pods are made again.

## Two replicas, one leader

The manager runs as two replicas that elect one leader in its database: a
row with the holder, a term (`generation`, bumped by every acquisition) and
an expiry on the database's clock. The leader renews every 2 seconds; a
follower takes over once the lease, 15 seconds, runs out, or at once when the
leader releases it as it stops. A leader that could not renew for 10 seconds
stops on its own clock before anyone can take over. Every write of the
dispatch record selects the leader row of its term `FOR SHARE` in the
statement that writes, so a deposed leader writes nothing, and a new leader's
first read sees every write of the term before. The core knows none of this:
its store's write answers `ErrDeposed`, and the manager stops.

```
follower ──acquired──► taking over ──record, pods, workspaces, leases──► leading
(forwards)                  │                                               │
    ▲                       └────────────► stepping down ◄──────────────────┘
  start                           SIGTERM: flush, release │ deposed │ not renewed for 10 s
                                                          ▼
                                       stopped: unready, forwards for the drain (5 s from the stop)
                                                          ▼
                                                        exit
```

Both replicas are Ready and behind the Service. The leader records in its row
where it is reached, by listener; the follower reads it every second and
forwards every request it gets there (`internal/manager/forward.go`), the
pods' wake sockets included, and makes no call to Multica or Kubernetes. A
request is forwarded once at most and never to the follower's own address;
while nobody leads or the leader cannot be reached it waits, and the
follower that takes over meanwhile serves it. Readiness means the replica
can serve: a leader that cannot reach Multica stays Ready, so its pods still
reach it, and says it is degraded; a follower is Ready while it reads the
leadership from the database.

## Pool and clean runtimes

Each workspace sees up to two machines of the manager in its runtime list,
chosen with `SANDBOX_RUNTIMES`. Members choose by binding an agent to one.

| | Pool runtime | Clean runtime |
| --- | --- | --- |
| A task lands on | its key's held pod, an idle pod of its department, a warm pod, a new pod | its key's held pod, a warm pod, a new pod |
| After a task with no key or no hold | the pod is idle and may serve another key of the department | the pod is deleted |
| After the hold | the pod is deleted | the pod is deleted |
| Sees earlier work of | its own issue, and of the department's earlier tasks with no key or no hold | its own issue only |
| Suits | ordinary work, handoffs within a squad | work that must not see or leave traces for other issues |

In both kinds a pod runs one task at a time and never serves another
department. A pod's daemon registers the runtimes of both kinds, since it may
be given a task of either.

## Fair sharing

Pods are shared between departments in whole pods. A department **occupies**
its running pods and the pods its claims in flight were made against, not its
held or idle pods. Each has, from the overrides file:

- a **guarantee**: pods kept for it even while it runs nothing; others may not
  take them;
- a **weight**: its share of the pods beyond the guarantees;
- a **quota**: the most pods its running tasks may take at once.

The next claim goes to the department with a queued task and room under its
quota that occupies the fewest pods beyond its guarantee per unit of weight;
between equals, the one whose next task has waited longest. Priority orders
tasks within one department only. Running tasks are never stopped to
rebalance: a department over its share gives pods back as its tasks end.

## Warm pods and the budget

`SANDBOX_MAX_PODS` is the **budget**: the pods that run count, warm,
starting, running and idle. Held pods are **paused** in the sandbox service
(their files in its object storage, their Kubernetes pod gone), so they take
no room. `SANDBOX_WARM_PODS` new pods that have served no one are
kept ready within it, so a claim seldom waits for a pod to start. A warm pod
belongs to no department or kind until its first task. At least one warm pod
is kept: the manager learns a workspace's runtimes from a pod's daemon
registering them.

A task placed on a held pod resumes it, which needs a pod: room in the
budget, or the warm or idle pod the task was claimed against, which is
deleted to make room. The sandbox service counts every pod start, a create or
a resume, against the budget under one lock; a resume asked with no room is
refused, and the policy places its task again with the budget full. A hold lasts until
its timeout or the service's `paused_ttl`; a resume that fails gives the task
a fresh pod.

An idle pod runs, so it counts in the budget. When a claim that may take a
pod has a queued task, the budget is full and the pods starting do not cover
the queued work, an idle pod is deleted for it: one of a department with
nothing queued first, then the one idle longest. A running pod is never
deleted for the budget: a budget full of running tasks waits for one to end.

A pod that has not started (its daemon has not called in) within
`SANDBOX_POD_START_TIMEOUT`, or whose image cannot be pulled, is deleted, and
pod creation backs off. Nothing was claimed for it, so no task fails. When a
failure recurs on every pod (a missing image, refused credentials) or
`SANDBOX_POD_START_FAILURES` pods in a row fail, the pods are **broken**: one
pod at a time tries until one starts, instead of filling the budget with pods
that cannot start, and `/readyz` says why (degraded, still Ready).

## What never reaches Multica

- **Pod details.** Pod names, IPs, node names and the pod count never appear
  in what the manager sends upstream: the runtimes carry the manager's own
  names, and pods run with the fixed hostname `sandbox`, so an agent printing
  its hostname shows that. The end-to-end scenarios check this
  (`deploy/k8s/e2e`).
- **Pod tokens.** Each pod's token is known only to the manager and that pod.
- **Kubernetes errors as such.** Multica sees a failed task's reason in words
  (`the pod ran out of memory (limit 4Gi). Split the task into smaller
  steps, ...`), not Kubernetes objects.
- **The pods' heartbeats.** The manager heartbeats its runtimes itself; a
  runtime is online while the manager runs, pods or not.

In the other direction, the bot's PAT never reaches a pod, and nothing about
who started a task is written on a pod. The manager handles no repository or
LLM credentials: agents bring their own in their custom environment in
Multica, which the daemon passes to the agent unchanged.

## Design trade-offs

| Choice | What it gives | What it costs |
| --- | --- | --- |
| One task per pod | Each task gets its own memory limit; one task running out of memory ends only itself. Kubernetes packs pods onto nodes by their requests. | A pod's fixed overhead (the daemon and `tini`) per running task, and a pod start when no ready pod is at hand. |
| The manager creates pods through the Kubernetes API | Pods are sized and placed by Kubernetes; the pod count follows demand within the budget. | The manager needs rights on pods in its namespace, and the namespace's admission policies apply to every pod. |
| Pods are deleted, never cleaned for reuse | Nothing of a pod outlives it; no reset logic to trust. | Work an agent did not push is lost with the pod. |
| Holds by key, paused | A handoff within a squad finds the previous agent's unpushed work for as long as the pod is held, at the cost of storage only. | The key's next task waits for a resume (a new pod and its files restored); a resume that fails loses the unpushed work. |
| Pool runtime pods shared within a department | Fewer pod starts; an issue's later tasks may reuse a warm cache. | Another issue of the department may see files left on the pod; the clean runtime exists for work that must not. |
| Warm pods | Claims rarely wait for a pod to start. | Pods that use their requests while serving no one. |
| The dispatch record in Postgres | A restart, or a crash, fails no task: running tasks run on, a task not started yet is handed again, and failure reports are sent until Multica takes them. Pods need no `patch` verb. | The manager needs a database and a payload key. While the database cannot be written, nothing is claimed and no pod is handed a new task. |
| Two replicas, one leader in Postgres | Losing the leader's node costs a gap bounded by the 15-second lease instead of minutes until the pod is rescheduled; a stop hands over within a second, and a leader restarted in its pod takes back over at once. No Kubernetes Lease, so no right beyond pods. | A follower serves by forwarding to the leader, one more hop for the requests the Service sends it. A leader whose process is killed outright while its pod goes too leaves a gap of up to the lease, where Kubernetes would have started one replica's new pod in a second or two. Pods' progress messages during a gap are lost. |
| Stock Multica and stock daemon | No fork to maintain; the manager follows Multica's daemon protocol. | The manager depends on that protocol (pinned to v0.11.0 by fixtures) and on Multica's API for workspaces and tasks. |
| One bot account for every workspace | One credential, one daemon identity, workspaces found by membership. | The PAT is a single point of failure, and a workspace that invites the bot is served by it. |
