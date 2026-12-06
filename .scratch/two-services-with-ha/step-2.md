Status: resolved

# Step 2: two manager replicas, one leader elected in Postgres

Goal of the whole effort: manager and sandbox service as two services, each highly available. This step makes the manager two replicas, one of which leads: killing or rolling the manager loses no task, and the gap is short (target under 20 s from the leader's death to the new leader Ready). It is PR1 of `.scratch/company-v0.1.0/plan.md`. The proposal, with what was rejected and why, is `issues/01-manager-failover.md`; step 1 (`step-1.md`) put the dispatch record in Postgres, which is what a new leader takes over from.

## What changes

- A `leader` table (migration `00002_leader.sql`) holds the one leadership. A replica takes it when it is free or expired, renews it while it leads, and gives it up on SIGTERM. Postgres's clock decides expiry.
- Every write of the dispatch record checks, in the same statement, that the writer still holds the leadership of the term it was elected in, and locks the leader row until the write commits. A deposed leader's writes write nothing; the core sees `core.ErrDeposed` and the manager exits.
- Only the leader serves: a follower answers every pod and admin request with 503 and `/readyz` 503, so the Kubernetes Service (no longer `publishNotReadyAddresses`) sends the pods' daemons and Multica relays to the leader alone. A follower makes no call to Multica or to the sandbox service and runs no loop but its campaign.
- Taking over: load the record, adopt the pods (the sandbox service's snapshot), list the workspaces and reconcile the leases with Multica, then Ready and start the dispatch tick, the heartbeats, the sync and the pod side's loops.
- `/readyz` means "this replica leads and has taken over". The leader's own problems (no workspace listing, the record not written, pods that do not start) no longer make it unready, since an unready leader would cut the pods off; `/readyz` answers 200 with `{"status":"degraded","reason":...}` instead, and the inventory and the dispatch page show them as before.
- `deploy/k8s/manager.yaml`: two replicas, RollingUpdate, readiness on `/readyz`.
- A replica is named by `SANDBOX_MANAGER_REPLICA`, its hostname by default (the pod's name in Kubernetes).

Out: the sandbox service's own replicas (moved to `../sandbox-service`), buffering pod messages across a failover with Multica's `idempotency_key` (issue 01, "Optional later"), metrics.

## The data shape

```
leader(
  name       text PRIMARY KEY,                 -- 'manager', one row
  holder     text NOT NULL DEFAULT '',          -- the replica that leads, or led last
  generation bigint NOT NULL DEFAULT 0,         -- the term: bumped by every acquisition
  expires_at timestamptz NOT NULL DEFAULT '-infinity'
)
```

| Operation | Statement | Outcome |
| --- | --- | --- |
| Acquire | `UPDATE leader SET holder=$me, generation=generation+1, expires_at=now()+ttl WHERE name='manager' AND (expires_at <= now() OR holder=$me) RETURNING generation` | a row: elected for that term |
| Renew | `UPDATE leader SET expires_at=now()+ttl WHERE name='manager' AND holder=$me AND generation=$term` | no row: deposed |
| Release | `UPDATE leader SET expires_at='-infinity' WHERE name='manager' AND holder=$me AND generation=$term` | free at once |
| Fence | every upsert is `INSERT ... SELECT <values> FROM leader WHERE name='manager' AND holder=$me AND generation=$term FOR SHARE ON CONFLICT ...`; prune's deletes carry the same `EXISTS (... FOR SHARE)` | no row written: `ErrDeposed`, the transaction rolls back |

`FOR SHARE` makes the fence hold across the commit: an acquisition waits for a fenced write in flight to commit, and a write that waited behind an acquisition reads the new term and writes nothing. So a new leader's `Load`, which runs after its acquisition, sees every write of the old term, and no write of the old term lands after it.

`OR holder=$me` lets a replica that crashed and came back under the same name (a container restarted in its pod) take over at once instead of waiting for its own lease to expire; the new term fences out anything the dead process left in flight. Two live processes must therefore never share a name: the hostname is the pod's name in Kubernetes; on one host, set `SANDBOX_MANAGER_REPLICA`.

The core knows none of this: `core.Store` keeps `Load` and `Write`, and `Write` may now return `core.ErrDeposed`. The Postgres store holds the term it was elected in.

## Timings (client-go's split)

- TTL 15 s: how long a lease lasts without renewal.
- Renew every 2 s.
- Renew deadline 10 s: a leader that has not renewed for 10 s, on its own monotonic clock counted from when it sent its last successful renewal, stops all upstream and pod work and exits, 5 s before anyone else may take over.
- A follower tries to acquire every second.

Expected gaps: kill -9 of the leader, up to TTL plus a second plus the takeover (about 16 to 17 s); SIGTERM, a second plus the takeover.

## The leader's state machine (`internal/manager/leader.go`, `Replica`)

```
follower ──acquired──► taking over ──record loaded, pods adopted,──► leading (Ready)
   ▲  (every 1 s)          │          workspaces listed, reconciled        │
   │                       │                                               │
 start                     └──────────────► stepping down ◄────────────────┘
                                             │  why:
                                             │  - SIGTERM: stop work, flush the record, release; exit 0
                                             │  - renewal found another term (deposed): exit 1
                                             │  - a write was fenced (core.ErrDeposed): exit 1
                                             │  - no renewal for 10 s (own clock): release if it can; exit 1
                                             ▼
                                            exit (Kubernetes restarts it as a follower)
```

Serving follows the state: a replica serves pods and administrators only while leading. Stepping down closes the gate first, then stops the work, then writes and releases.

## Orphans

Unchanged from step 1: no recover-orphans upstream. A task the old leader claimed but never recorded is handed again by Multica after 90 s to the new leader's next claim on that runtime, or failed as a retryable timeout at 300 s.

## Verification

- Store tests against Postgres: election (one of two wins; the other wins once the lease expires or is released), renewal (keeps the term; refused after another term), release, fencing (a deposed store's write writes nothing and returns `ErrDeposed`; a write blocked behind an acquisition is fenced).
- Core with fakes: a fenced write closes `Deposed()`, and nothing is claimed after it.
- `Replica` with a fake elector: a follower serves nothing; takes over then Ready; deposed by a renewal; steps down on its own clock before the TTL; SIGTERM flushes then releases.
- e2e scenario `failover`, in both modes: the baseline (one replica killed and restarted), the failover gap with a task running across a kill -9 of the leader (completes, reaches Multica once), a rolling restart with tasks queued (none fails), and from both managers' logs: the leaderships never overlap and every claim falls within its manager's leadership.
- `e2e.sh scenarios` green in both modes.

## Answer

Done on `ha-leader` (from `b1aaf19`), code final at `515a9ac`.

Measured (the harness restarts a killed manager at once, so its baseline is the manager's own restart; Kubernetes adds its pod replacement):

| What | Gap to Ready | Where |
| --- | --- | --- |
| Baseline at `b1aaf19`: one manager, `kill -9`, started again | 0.07 s (3 samples, both modes) | `/tmp/verify-sandbox-manager/ha-leader/baseline-{kube,remote}` |
| Kubernetes: a one-replica Deployment's pod deleted (`--grace-period=0 --force`) to its replacement Ready | 1.0 to 2.0 s (3 samples) | `baseline-kube/k8s-restart.log` |
| This branch: one replica `kill -9` and started again under its name | 0.09 to 0.15 s | `failover` runs |
| This branch: the leader `kill -9`, the follower Ready | 14.80 to 15.03 s (4 runs, both modes) | `failover` runs |
| This branch: SIGTERM handover | 0.41 to 1.08 s | `failover` runs |

The failover gap is the lease: the follower can take over only once the dead leader's 15 s run out, counted from its last renewal (at most 2 s before the kill), plus up to a 1 s retry. A replica restarted in its pod is back at once under its name; the gap applies when the leader's pod is gone too.

Found on the way and fixed: a task placed before a restart could be handed to a pod before any pod had registered the workspace with the new manager, and failed on its skill bundle ("runtime not found"); it now waits until the runtime is served. And a request during a takeover now waits for it instead of getting 503, since a refused registration holds a daemon back for a minute.

Evidence (`/tmp/verify-sandbox-manager/ha-leader/`): `20261206T035130Z-scenarios` (kind), `20261206T035609Z-scenarios` (sandbox service), `20261206T035931Z-failover` (kind), `20261206T040159Z-failover` (sandbox service), all exit 0 with nothing left behind.

Not proven here: the in-cluster Service and kubelet probes (the harness's `service-proxy` stands in), a rollout of the two-replica Deployment, and a leader stepping down on its own clock against a real database outage (unit-tested with a fake elector only).
