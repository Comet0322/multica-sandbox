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

## On v0.2.0 (`v0.2.0-sandbox-service`, paused holds), 2026-12-06

| Profile | Before (ca48e76) | After | Evidence |
| --- | --- | --- | --- |
| S3 | FAIL share: x 57% within (mean -0.76), y 57% (+0.49); x p95 wait 5.3 min | FAIL share on g's burst only (g 36% within over 11 samples, mean -1.48); x 94% (+0.08), y 86% (-0.53); x p95 4.5 min | `20261206T143740Z-load-s3-guarantee` |
| S6 | FAIL drain; 0 of 8 follow-ups on their held pod; 92 held pods deleted; 0.15 claims/s | PASS; 13 of 16 follow-ups on their held pod (resumed); 0 deleted for the budget; 0.26 claims/s; p95 waits a 4.5 to 1.2 min, b 7.7 to 3.3, c 7.6 to 2.6 | `20261206T144724Z-load-s6-holds` |
| contention | FAIL drain, share, starvation; 235 started | FAIL drain, share, waits; 276 started | `20261206T145513Z-load-contention` |
| real-small | PASS | FAIL: 5 running pods against a budget of 4 for 50 s (and the guarantee check with it); waits p95 a 8 s to 26 s, b 52 s to 32 s, c 36 s to 25 s | `20261206T151727Z-load-real-small` |

- Finding 1: fixed for idle pods (`fix(policy): resume an idle pod only when the workspace may take a pod`); x and y now share. g's burst still trails its share: pods free only as x's and y's tasks end, and each free pod is a fresh start now.
- Finding 2: gone. Nothing is deleted for the budget; follow-ups resume their pod.
- New: with idle pods paused, a pool task with no key ends in a pause and the next task needs a fresh pod (contention: 270 pauses, 280 creates), where v0.1.0 reused the running idle pod; resuming an idle pod first cost every task a resume (S3: 118 of 129) until warm pods came first (`fix(policy): a warm pod before an idle one`).
- New, open: real-small overran the budget by one running pod. Suspect: the policy decides a pause or resume under its lock and the pool's state changes only when the call is made, so the pool's warm top-up can create a pod in between. Not proven.
