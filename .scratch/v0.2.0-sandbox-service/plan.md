Type: plan
Status: PR1 to PR6 done on `v0.2.0-sandbox-service`; PR7 deferred; PR8 waits for the live check; the data shape amended 2026-12-06 (idle pods run)

# v0.2.0: the manager on the sandbox service it is built for

## Goal

v0.1.0 takes pods from the sandbox service v0.3.0 but uses it as a pod
factory: it creates and deletes sandboxes and keeps its own idea of the rest.
A task's key (its issue, else its chat session) keeps a running pod held for
up to `SANDBOX_HOLD_TIMEOUT`; idle pool pods keep running for a day; the
manager keeps `SANDBOX_WARM_PODS` running pods of its own; held and idle pods
fill the budget, so a full budget evicts them.

v0.2.0 uses the service for what it does: a key's sandbox is **paused** when
its task ends (its files archived to object storage, its pod deleted) and
**resumed** for the key's next task; `paused_ttl` bounds how long it waits;
the service's warm pools are what make a new sandbox quick; each kind of
runtime gets the service runtime, and so the egress, it needs; and the
sandbox gateway can ask the service which sandbox a caller's address belongs
to (`/v1/resolve`). Dropping the Multica CLI moves to v0.3.0
(`.scratch/company-v0.1.0/plan.md`, last section).

The service is read at its tag `v0.3.0` (`../sandbox-service`): `GLOSSARY.md`,
`internal/api/api.go`, `internal/engine/ops.go`, `deploy/examples/config.yaml`.

## The data shape

The core holds **sandboxes**: what it calls a pod is a sandbox of the
service, whose ID outlives its Kubernetes pods (each resume is a new pod, the
next generation). The policy's phases stay; what each one means in the
service changes.

Amended 2026-12-06 (`eb415c1`, `f2f49c1`): only a held sandbox is paused. An
idle one runs: pausing it served no one (the load run `contention` paused 205
idle sandboxes, resumed none, and ran its pods at 77%).

| Phase | In the service | Budget (`SANDBOX_MAX_PODS`) | Quota | Occupancy (fair share) |
| --- | --- | --- | --- | --- |
| warm | `Running`, daemon registered, no task yet | counts | no | only while a claim is made against it |
| running | `Running` (or `Resuming` while its placed task waits) | counts | its task counts | counts |
| held | `Paused`, for its key | **does not count** | no | **does not count** |
| idle (pool kind) | `Running`, for any key of its workspace | counts | no | **does not count** |

- **A hold is a paused sandbox.** A task with a key ends: its sandbox goes
  held and is paused. A task with no key (or no hold) ends: a pool sandbox
  goes idle and keeps running, a clean one is deleted. The hold timeout (`SANDBOX_HOLD_TIMEOUT`,
  per workspace `hold_timeout`) now bounds how long a key's sandbox stays
  paused; its default rises from 10m to 12h, the service's default
  `paused_ttl`, which caps it anyway. Then the sandbox is deleted, pool or
  clean. An idle one is deleted after `SANDBOX_POD_MAX_IDLE`.
- **Placement is unchanged**: the key's held sandbox, then (pool) an idle one
  of the workspace, then a warm one. A task placed on a held sandbox resumes
  it; the resumed pod's daemon registers and picks the task up as any pod
  does. A resume needs a pod, so it needs room in the budget: with none, the
  warm or idle sandbox the claim was made against is deleted to make it. A
  task that finds no room and no such sandbox to give up waits, as a task
  does for a pod. The pool counts every pod start, a create or a resume,
  under one lock; a resume asked with no room is refused, and the policy
  places its task again with the budget full.
- **The budget counts pods, not sandboxes**: warm, starting, running and
  idle ones (pausing and resuming included). Paused sandboxes cost object
  storage only, bounded by the runtime's snapshot `max_size` and
  `paused_ttl`. So no held sandbox is evicted. An idle one is deleted when a
  claim that may take a pod has a queued task, the budget is full and the
  pods starting do not cover the queued work: one of a workspace with nothing
  queued first, then the one idle longest. A budget full of running tasks
  waits for one to end. v0.1.0's eviction order and victim choice are
  deleted.
- **Quota** counts a workspace's tasks and claims in flight, as before; paused
  sandboxes never did and do not.
- **Resume fails, or the snapshot is gone** (the service gives up and puts the
  sandbox back to `Paused` with a reason, the sandbox ended at `paused_ttl` or
  its expiry, or the resumed pod's daemon does not call within
  `SANDBOX_POD_START_TIMEOUT`): the pool reports the sandbox lost and deletes
  it. Its task had not started, so the policy makes it wait for another pod,
  as for any pod lost before its task started: it takes a warm sandbox, fresh.
  The task runs once: it was handed to no pod. The key's files are lost; work
  a later task must see is pushed by the agent, as the hold always said.
- **A pause fails** (the service puts the sandbox back to `Running` with
  `PAUSE_FAILED`, or the runtime keeps no snapshot, or the pool cannot pause
  at all): the sandbox is deleted and forgotten; the key's next task starts
  fresh.
- **The dispatch record needs no new column.** A pod row's phase says what
  the service should hold: held rows are paused sandboxes, warm, running and
  idle rows running ones. A new leader adopts every sandbox its record
  holds with that wanted state, and the pool converges each to it: a sandbox
  the record says is running but the service has `Paused` (no reason) is
  resumed again; one the record says is held but the service has `Running` is
  paused again; one `Paused` with a reason after a resume was asked is lost.
  So a crash between the record and the call to the service repeats the call;
  every call is idempotent in the service (`pause` of a pausing or paused
  sandbox, `resume` of a resuming or running one, answer 202).
- **Expiry.** The service ends a sandbox at its `expiresAt`, and the clock
  runs while paused. Each resume renews it for the lifetime the sandbox was
  created with, so a key in use is never cut off mid-task.

## Pod-template mode

It stays, for kind only, and does not pause: `Pause` answers
`ErrUnsupported`, and the manager tells the policy the pool cannot pause
(`NoPause`), so in that mode no key is held and a task's pod ends as one with
no key does (amended 2026-12-07, from the review: a failed pause lost the
pod at every keyed task end). What it still
proves in kind is a task on a pod and the pod failures it classifies itself
(out of memory, eviction, image), which the service classifies on its own
side. Removing it would rewrite every end-to-end scenario at once, blind
while kind is busy; it is cheaper to keep it as the zero-dependency dev path.
The manager's integration harness (`internal/manager`) moves off it onto a
fake of the service's lifecycle API, so the hold tests run against pause and
resume. Holds, pause and resume are proved in kind against the service only.

## PRs in landing order

```
PR1 plan ─► PR2 harness-on-service ─► PR3 pause-resume-client ─► PR4 holds-are-paused ─┬─► PR5 warm-from-service ─┐
                                                                                       ├─► PR6 resolve ──────────┼─► PR8 release notes
                                                                                       └─► PR7 runtime-per-kind ─┘
```

Each PR ends with `go vet ./...`, `go test ./...`, the store tests with
`SANDBOX_TEST_DATABASE_URL`, and the gateway's tests when it changes. The
live check (PR8) needs kind and comes last.

### PR1 plan

- [x] Depends on: nothing.
- [x] Files: this plan, `.scratch/company-v0.1.0/plan.md` (its last section).
- [x] Change: v0.2.0 is the manager on the service; the Multica CLI drop is v0.3.0.
- [x] Verify: none (docs).

### PR2 harness-on-service: the integration harness on a fake of the service

- [x] Depends on: PR1.
- [x] Files: `internal/sandbox/sandboxtest` (new: a fake of the lifecycle API the manager uses: create with env and metadata, list by metadata, get, delete, pause, resume, renew-expiration, metadata patch; hooks to fail creates, lose a sandbox, fail a pause or a resume), `internal/sandbox/remote_test.go` (uses it), `internal/manager/*_test.go` (the harness on `RemoteService` against it; simulated daemons take their pod token from the create's env).
- [x] Change: tests only. The harness proves the manager on the code path the company runs.
- [x] Result: every harness test passes on the fake service; no test of `internal/manager` imports `k8s.io`.
- [x] Verify: `go test ./...`, `go vet ./...`.
- [x] Done: `d93df19` (the fake), `41e1029` (the harness). `go test ./...` green; the harness imports no `k8s.io`.

### PR3 pause-resume-client: the pool side pauses and resumes

- [x] Depends on: PR2.
- [x] Files: `internal/sandbox` (`Service` gains `Pause` and `Resume`; `RemoteService` keeps a wanted state per held sandbox and converges to it on each listing, renews the expiry on resume, reports `pausing`, `paused`, `resuming`; a failed pause or resume reports the sandbox lost and deletes it; `Adopt` takes the wanted state; `KubeService` answers `ErrUnsupported`), `internal/core/ports.go` (`Pool.Pause`, `Pool.Resume`, `HeldPod.Paused`, the new pod states), `internal/multica/pool`, `internal/multica/devpods`.
- [x] Change: the pool can pause and resume; nothing asks it to yet.
- [x] Result: against the fake, a pause leaves the sandbox paused and listed as held; a resume brings it back under the same ID with its pod token; a resume the service gives up on, a pause it fails, and a paused sandbox ended at `paused_ttl` each report the sandbox lost once; a restart converges a sandbox whose wanted state the service had not reached.
- [x] Verify: unit tests of `RemoteService` against the fake; `go test ./...`.
- [x] Done: `2e0a693`. Unit tests of `RemoteService` against the fake; `go test ./...`, `-race`, store tests green.

### PR4 holds-are-paused: the data shape

- [x] Depends on: PR3.
- [x] Files: `internal/policy` (decisions `Pause` and `Resume`; held and idle sandboxes counted out of the budget and occupancy; room for a resume, else the claim's warm sandbox gives way; `victim`, `mayDelete` and the eviction order deleted), `internal/core` (carry out `Pause` and `Resume` without the lock, a failed pause deletes; restore passes the wanted state; live pods count no paused sandbox), `internal/multica/tasksource/overrides.go` and `cmd/sandbox-manager` (hold timeout default 12h), `GLOSSARY.md` (Hold, Pod, Budget, Occupancy, Eviction, Idle pod), `docs/ARCHITECTURE.md`, `docs/DEPLOYMENT.md`.
- [x] Change: the table above.
- [x] Result: the second task of an issue runs on the same sandbox, resumed (generation 2), and no pod runs between the two; a failed resume runs the task once, on a fresh sandbox; a full budget of running tasks makes a claim wait, deleting no paused sandbox; a manager restarted with a paused sandbox in its record resumes it for the key's next task.
- [x] Verify: policy tests (placement, budget, shares, restore), core tests with fakes, harness tests (hold, resume, failed resume, restart), store tests unchanged (no migration).
- [x] Done: `630bcee`. Policy, core and harness tests green, `-race` too; store tests unchanged and green. A listing that may predate a pause or resume call no longer calls again (found by the harness: a resume the service gave up on was retried).

### PR5 warm-from-service: no pods kept beyond the one that registers

- [x] Depends on: PR4.
- [x] Files: `internal/policy` (how many pods queued tasks are waiting for), `internal/core` (tells the pool each tick), `internal/sandbox/remote.go` (keeps that many bound, within the budget, instead of a fixed warm count plus one), `cmd/sandbox-manager` (`SANDBOX_WARM_PODS` default 1), docs.
- [x] Change: a create binds one of the service's warm pods at once, so the manager keeps one bound sandbox (its daemon registers the workspaces' runtimes, which the manager learns from it) and binds more as tasks queue. The operator sizes the service runtime's `warm`.
- [x] Result: with five tasks queued and one warm sandbox, five sandboxes are bound in one tick, not one per pod start.
- [x] Verify: policy and core tests; a harness test of the burst.
- [x] Done: `6ce216c`. The burst is proved by the policy (`Wanted`), the core (the tick tells the pool) and `RemoteService` (binds what is wanted within the budget, spares go after a minute) tests, not a harness test.

### PR6 resolve: the gateway checks where a task token comes from

- [x] Depends on: PR4.
- [x] Files: `internal/sandbox/remote.go` and `internal/core` (the sandbox's metadata names the task it runs, `sandbox-manager/task`, set when the pod picks it up and cleared when it ends), `gateway/` (with `GATEWAY_SANDBOX_RESOLVE_URL` and a resolver key, a request is served only when the caller's address resolves to a running sandbox whose task is the token's), docs.
- [x] Change: a task token copied out of its pod is refused anywhere else. Off unless configured, since a mesh may hide the caller's address.
- [x] Result: the gateway serves the pod running the task and refuses the same token from another pod.
- [x] Verify: gateway unit tests against a fake resolve; the manager's metadata in the fake's record.
- [x] Done: `583e73c`. Gateway tests (with `GATEWAY_TEST_DATABASE_URL`) and a harness test of the metadata.

### PR7 runtime-per-kind: each kind its service runtime, so its egress

Deferred (2026-12-06): not in this run. Design below; what it takes: the
policy's warm pods carry the kinds their runtime serves (`PodAcquired` with
kinds, `warmPod` by tenant and kind), `Acquire` names a kind and the core's
`Pool.Acquire` passes it, one `RemoteService` per runtime behind one pool
(each filtering the shared instance's listing by `extensions.runtime`, and
`Adopt` deleting only its runtime's), `Wanted` per kind, and the minimum of
one warm pod kept once overall. Until then a manager uses one runtime for
every kind (`SANDBOX_SERVICE_RUNTIME`), and that runtime's egress applies to
all its pods.

- [ ] Depends on: PR4.
- [ ] Files: `cmd/sandbox-manager` (`SANDBOX_SERVICE_RUNTIMES=pool=multica-pool,clean=multica-clean`; `SANDBOX_SERVICE_RUNTIME` stays for one runtime for all), `internal/sandbox/remote.go` (sandboxes by runtime), `internal/policy` (a warm sandbox takes only the kinds its runtime serves), docs.
- [ ] Change: the service renders egress per runtime (`RUNTIME_EGRESS`), so a clean runtime can be the locked one while the pool runtime is open, in one manager.
- [ ] Result: a clean task runs in a `multica-clean` sandbox, a pool task in a `multica-pool` one.
- [ ] Verify: policy and harness tests.

### PR8 release notes and the live check

- [ ] Depends on: PR4 to PR6 (PR7 deferred). Done except the live check: the docs, the changelog, the ADR (in PR4) and the scenarios are written; the scenarios have not run.
- [ ] Files: `docs/adr/0011-holds-are-paused-sandboxes.md`, `CHANGELOG.md` (Unreleased), `docs/DEPLOYMENT.md`, `deploy/RUNBOOK.md` (from v0.1.0: the record is read as is; its held pods are paused on takeover, its idle ones kept running), `deploy/k8s/e2e/scenarios.sh` (new scenarios, against the service only), the verify skill's table and feature map, `AGENTS.md`.
- [ ] Verify (kind, when the parent hands it over): `e2e.sh scenarios` against the sandbox service with the new scenarios `pause-resume` (the issue's second task on the same sandbox at generation 2, a file the first task wrote still there, no pod between the two), `resume-fallback` (the snapshot deleted in MinIO or the sandbox stopped meanwhile: the task runs once on a fresh sandbox), `paused-failover` (the leader killed with a paused sandbox in its record: the new leader resumes it for the key's next task); `failover`, `locked`, `smoke` green; template mode's `smoke` still green.

## Guarantee lending

Designed in `guarantee-lending.md`, for the operator's approval: a
guarantee's idle part may be lent (`lending_limit`, default 0), a lent pod
returns when its borrower's task ends, nothing is preempted. Its PRs are L1
to L5; L1 and L2 do not depend on lending.

A stopped replica drains (`SANDBOX_MANAGER_DRAIN`, the `### Fixed` entry
of the changelog's Unreleased): a v0.1.1 backport candidate, v0.1.0 has the
same fault.

## Service issues

Under `service-issues/`, for the service's maintainers; the manager works
around each.

## Decisions (operator, 2026-12-06)

1. Pause and resume replace holding a running pod; `paused_ttl`, resolve, the
   service's warm pools and per-runtime egress are used.
2. The Multica CLI drop moves to v0.3.0.
