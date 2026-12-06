Type: findings
Status: open (2026-12-06), from the load runs on `load-test` (0077f97, the scheduler of ca48e76)

# Scheduling under load: what the runs found

Evidence: `/tmp/verify-sandbox-manager/20261206T*-load-<profile>/state/{report.html,criteria.txt}`.
11 of 14 runs pass. Exactly-once held through every leader kill (contention: 235 tasks started once each; failover 15.8 s; real-small through the sandbox service: 20/20 once, failover 14.2 s).

## 1. A pod is not taken back while a guarantee is unmet (S3, contention)

`internal/policy/queue.go` `needPod`: without `NoCapacity` and with `take` false it returns nil, so the victim branch is never reached; the core sets `NoCapacity` only after a failed acquire. A workspace over its share keeps claiming onto its own idle pods. S3: x held 1 pod for 2 min with 35 queued while y held 4 (targets x 3, y 2).

## 2. Holds under a full budget cap throughput at one task per pod start (S6, contention)

Held pods are deleted for the budget (92 times in S6) rather than serving queued work, one deletion at a time while no pod starts. Claims ran at 0.15/s where 8 pods allow 0.40/s; no follow-up landed on its held pod. v0.2.0 (paused holds take no budget, eviction deleted) is expected to remove this; rerun S6 and contention on it.

## 3. Limits, not bugs

- One claim per 1-s tick: the ceiling is 1.0 tasks/s whatever the pod count (ramp-rate knee at 0.83/s offered).
- The tick reads workspaces' pending lists one by one, 2-3 ms each locally; about 1 s at a few hundred workspaces (extrapolated).
- A pod never serves another workspace, so a workspace without a free pod waits for a delete and a start (ramp-workspaces knee at 8 workspaces).
