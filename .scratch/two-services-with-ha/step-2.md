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

## Follow-up: both replicas Ready, the follower forwards

Status: done on `follower-forwards` (from `3c099fc`, `company-deploy-stack`).

The problem: `/readyz` meant "this replica leads", so the follower was never Ready. `kubectl rollout status` never finished, the Deployment ended in `ProgressDeadlineExceeded`, and Argo CD showed it degraded while it worked. Decided by the operator: the follower forwards every request it gets to the leader, as a standby of Vault or Consul does, rather than the leader labelling its pod for the Service. With the sandbox service the manager uses no Kubernetes API at all, and forwarding keeps it so.

### The data shape

The leader row gains where the leader is reached, by listener (migration `00003_leader_addresses.sql`):

```
leader(..., addresses jsonb NOT NULL DEFAULT '{}')   -- {"pods": "10.244.0.7:8790", "admin": "127.0.0.1:8791"}
```

| Operation | Statement |
| --- | --- |
| Acquire | as before, and `addresses = $3`: written with every acquisition, in the same statement |
| Leader | `SELECT holder, addresses FROM leader WHERE name='manager' AND expires_at > now() AND holder <> $me`: the other replica that leads, or none |

A listener's address is where it listens, with `SANDBOX_MANAGER_REPLICA_HOST` (the pod's IP from `status.podIP`; the hostname by default) in place of an unspecified IP. A follower reads `Leader` after each failed `Acquire`, every second, and keeps the answer in memory; no request reads the database.

### What forwards

Both listeners, through `httputil.ReverseProxy` (`internal/manager/forward.go`), which carries a websocket upgrade, so the pods' wake sockets forward too:

- the pod listener: the pods' daemon API, the wake socket, the agents' relays (`mat_` tokens), at the leader's pod IP and port 8790;
- the admin listener: at the leader's admin address. It listens on loopback in a pod of its own, the same address as the follower's: a follower never forwards to an address of its own, and answers 503 naming the leader. Reach the leader's admin API with `kubectl port-forward pod/<leader>`.

`/healthz` and `/readyz` are never forwarded: they are each replica's own.

### No leader, takeover, loops

| Situation | A request to a follower |
| --- | --- |
| a leader is named and answers | forwarded, the answer relayed |
| nobody leads (no live leadership) | waits; served by this replica once it has taken over, or forwarded once another leads |
| the named leader cannot be reached (killed, its lease not expired yet) | waits, retried every 250 ms; then as above |
| this replica takes over | waits for the takeover, then served here (as PR1 made requests wait during a takeover: a refused registration holds a daemon back 60 s) |
| the leader answers that it does not lead (it steps down) | sent again to the next leader, or served here |
| nothing of the above within twice the TTL (30 s), its own takeover not counted | 503 |

The request body is kept in memory up to 1 MiB so it can be sent again or served here; a larger one is forwarded once, as it streams, and a failure is 502.

Loops: a forwarded request carries `Sandbox-Manager-Forwarded`; a replica that does not lead answers it with 503 and `Sandbox-Manager-Not-Leader` and never forwards it again (one hop at most). A follower never forwards to the replica the row names when that is itself (`Leader` excludes it: a replica restarted under its own name acquires at once anyway), nor to an address of its own.

### Readiness

`/readyz` means "this replica can serve":

| Replica | `/readyz` |
| --- | --- |
| leading | 200 `ok`, or 200 `degraded` with why (unchanged: a degraded leader stays Ready and observable) |
| taking over | 200 `taking over` (requests wait for it) |
| following, reads the leadership | 200 `{"status":"follower","leader":<name>,"forwarded":<n>}` |
| following, cannot read the database | 503 |
| stepping down | 503 |

`/healthz` stays liveness. The leader's own problems show in its `/readyz`, the inventory and the dispatch page, which the follower forwards (where it can reach the admin listener).

### Deployment

`maxSurge: 1, maxUnavailable: 0`: each new replica is Ready (a follower) before an old one stops; the old leader releases as it stops and a new one takes over within a second. `kubectl rollout status` finishes. The replicas reach each other on port 8790. No PodDisruptionBudget yet, though one with `minAvailable: 1` now works.

### Verification

- Store, against Postgres: the leader's addresses read by the other replica, none after a release or the TTL, never itself.
- `Replica` with a fake elector and fake leaders: a follower is Ready and forwards a pod's call and a websocket to the leader; a forwarded request is never forwarded again; never to its own address; a call that waits while the leader cannot be reached is served by the follower once it takes over, body intact; a forward to a replica stepping down goes to the next leader; a follower that cannot read the database is not Ready; with nobody leading a call is refused after twice the TTL.
- e2e `failover`, both modes, the proxy now routing to any Ready replica in turn: both Ready, the follower's forwarded count and its admin API answering the leader's inventory, then the leader killed and the rolling restart as before.
- e2e `company`: both replicas Ready and both endpoints, `kubectl rollout status` finishing, the leader deleted during a task, a rollout restart with tasks queued.
- `e2e.sh scenarios` in both modes.

### Answer

Done at `7ea547a`. Measured (evidence under `/tmp/verify-sandbox-manager/`):

| What | Measured | Where |
| --- | --- | --- |
| Leader `kill -9`, the follower leading | 14.86 to 14.93 s (both modes) | `20261206T053525Z-failover` (kind), `20261206T053257Z-failover` (sandbox service) |
| SIGTERM handover, on one host | 0.16 to 1.00 s | same |
| Requests the follower served by forwarding before the kill | 6 to 7; the proxy sent the follower 96 of 228 connections | same |
| In the cluster: `kubectl rollout status` at deploy | finished in 6.0 s, both pods Ready and both endpoints | `20261206T054552Z-company` |
| In the cluster: leader pod deleted (`--grace-period=0 --force`) to the follower leading | 0.25 s (the kubelet still sends SIGTERM, so the leader releases) | same |
| In the cluster: `kubectl rollout restart` with 4 tasks queued, 2 running | rollout status finished, Deployment 2/2 available (`NewReplicaSetAvailable`); old leader's release to the new leader serving 0.74 s; 6 of 6 tasks completed once | same |

Also green at `7ea547a`: `e2e.sh scenarios` in both modes (`20261206T053743Z-scenarios`, `20261206T054227Z-scenarios`) and `go-checks.sh`.

Not proven here: a follower forwarding the admin API in a cluster (it is loopback there, by design); a NetworkPolicy between the replicas; a PodDisruptionBudget (none added).

## Follow-up: a stopped replica drains

Status: done on `v0.2.0-sandbox-service`; a v0.1.1 backport candidate.

The problem: stopped (SIGTERM), a replica handed over and then closed its listeners at once (`srv.Shutdown`), and while it stepped down it answered every request 503. A Service keeps sending a replica new connections until its endpoints update (the readiness probe, then every node's proxy), so calls sent in that window were refused. `20261206T224724Z-failover`: a task went to a pod 80 ms before its replica got SIGTERM; the stand-in proxy routed to that replica for about 0.2 s more; the agent's comment POST, which the CLI does not retry, was refused, and the task completed without its comment. v0.1.0 has the same fault.

The fix, the standard one (fail readiness, keep serving through the endpoint propagation, then shut down), fitted to a leader that must hand over fast:

| Moment | The stopped replica |
| --- | --- |
| SIGTERM | unready at once (`stepping down`); the leader stops its work, flushes and releases as before, so the handover is not delayed |
| while it steps down | a request waits (it used to get 503), as during a takeover |
| after the release | `stopped`: unready (`stopping`), reads who leads every second (`Replica.Drain`) and forwards every request there; a forwarded request still gets 503 `Not-Leader` (one hop) |
| `SANDBOX_MANAGER_DRAIN` (5 s) after the SIGTERM, or after the step-down if that took longer | listeners closed; requests in flight get up to 5 s |

A follower stopped does the same, without the step-down. A preStop sleep was not chosen: it delays the handover by the sleep, needs a `sleep` in the image or Kubernetes 1.30's sleep action, and does nothing outside Kubernetes (the e2e replicas run on the host). `terminationGracePeriodSeconds: 45` in both manifests: a step-down takes up to 27 s (the work's stop 10 s, the last write 15 s, the release 2 s), then 5 s for the requests in flight.

Verification: `TestAStoppedLeaderForwardsWhatItIsStillSentToTheNextLeader`, `TestAStoppedFollowerForwardsWhatItIsStillSent`, `TestAStoppedReplicaServesUntilTheDrainEnds`; `failover.sh`'s rolling restart calls each stopping replica's admin API right after its SIGTERM and wants the inventory (it failed before the fix).

Measured at `f460291` (evidence under `/tmp/verify-sandbox-manager/`): before the fix the call right after the stop was refused (`curl: (7) Failed to connect`, `20261206T233813Z-failover`, at `648270a`); after it, answered 200 in every handover of three kind runs (`20261206T234123Z`, `234406Z`, `234651Z`) and one against the sandbox service (`20261206T234932Z`). SIGTERM handovers 0.11 to 1.05 s (before: 1.08 and 4.20 s), kill failovers 14.84 to 14.90 s (before: about 15 s). `e2e.sh company` (`20261206T235240Z`): rollout status finished, the new leader 1.19 s after the old one released; `e2e.sh scenarios` against the sandbox service (`20261206T235459Z`) green.
