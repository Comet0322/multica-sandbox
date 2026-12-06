Type: findings
Status: open (2026-12-07): with guarantee lending (L1, L3 to L5) contention drains; its share misses are entitlement jumps (L2, not taken) and its wait bounds are below what the rule gives at its load; the rest pass at `ca8cf6a`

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

## On v0.2.0 after the fixes (77f7974), 2026-12-07

| Profile | Before (b0a3f8c) | After (77f7974) | Evidence |
| --- | --- | --- | --- |
| S3 | FAIL share: g 36% within (11 samples), x 94%, y 86% | PASS: x 100%, y 100%; g 100% over 8 samples (under the checker's floor of 10) | `20261206T164140Z-load-s3-guarantee` |
| S6 | PASS; 13 of 16 follow-ups on their held pod | PASS; 15 of 18; p95 waits a 67 s, b 3.3 min, c 2.6 min | `20261206T165030Z-load-s6-holds` |
| contention | FAIL drain, share, waits; 270 completed; pods busy 77% (min 1-10) | FAIL drain, share (a 94%, b 92%), waits; 282 completed; pods busy 84% | `20261206T165751Z-load-contention` |
| real-small | FAIL: 5 live pods against 4 for 50 s; guarantee check | PASS: at most 4 live; failover 15 s | `20261206T171744Z-load-real-small` |

Scenarios against the sandbox service: all pass at 77f7974
(`20261206T163842Z-scenarios`).

- **Budget overshoot** (`f2f49c1`, `77f7974`). Two actors started pods into
  the room a finished pause left, each on its own count: the remote
  service's listing top-up and the policy's resume. real-small's log shows
  it within 15 ms: `pod paused`, `pod requested`, `paused pod resumed`. Not
  the service's warm pool (the inventory counts only the manager's
  sandboxes) and not the resume's new pod (a pausing sandbox counts until
  it is paused). Every pod start, create or resume, now asks one count
  under the remote service's lock. A resume with no room is refused
  (`ErrNoRoom`) and the policy places its task again with the budget full,
  so the warm pod its claim was made against gives way. The first version
  parked the resume instead; the scenarios found it deadlock after a
  restart (the policy took the parked resume for running).
- **No task in these profiles is keyless.** Contention's 276 tasks all had
  an issue key. Its 270 pauses: 65 holds of b (hold 2m; 13 resumed), 205
  idle pods of a, c, d and e, whose hold is 0 s, none resumed. A pause
  earns its place only for a key a later task resumes. So (`eb415c1`) a
  pod with no key or no hold stays idle and running in the budget, takes
  its workspace's next pool task first, and is deleted when a claim with a
  queued task finds the budget full and the pods starting do not cover the
  work. A held pod whose hold ends is deleted.
- **S3's g** was the scheduler: every task end cost a pause and a fresh
  start (2-3 of 8 pods starting at once), so g never passed 4 of its 4.67.
  With idle pods running, the rest was the dispatch tick: a freed pod
  waited 0.95 s (median) for the next claim, and a sample in that second
  put g two pods under. `72aba4a` claims on a task's end. The checker
  judges the stated rule; it was not changed.
- **Contention's drain is the profile's load against the guarantee rule,
  not the scheduler.** a and d stop at minute 10, and their guarantees
  (2 + 2) stay kept while they have nothing to run, so b, c and e share 6
  of the 10 pods from minute 12 (samples: 6.0 running, 3.6 warm). From
  720 s, 106 tasks (about 3180 pod-s) remained: 530 s on 6 pods, done at
  about 1250 s, past the 1127 s deadline. A work-conserving 10-pod
  scheduler with no overhead would finish at 911 s. The profile's note
  ("then on every pod") assumed the guarantees free up; under the rule the
  drain needs about 10 minutes, or guarantees on a and d of 0.
- **Open: contention's share for a (94%) and b (92%)**, against 95%. a
  falls two pods under while warm pods are kept for d's guarantee and b
  runs over its target on pods it took earlier (running tasks are never
  preempted; `20261206T160403Z`, 265 to 278 s). Settled 2026-12-07 from the
  recorded run, no new run (`.scratch/v0.2.0-sandbox-service/guarantee-lending.md`,
  "Contention's remaining share misses"): half of a's misses are a fault, a
  tie in fair order that ignores weight (fix L1); the rest of a's and all of
  b's are entitlement jumps a pod cannot follow before its task ends, which
  the share check does not allow for (L2).

## With guarantee lending (L1, L3 to L5; L2 not taken), 2026-12-07

Written before the runs, from the design (`guarantee-lending.md`, L5):

- **contention drains at 1050 to 1110 s against its 1127 s deadline.** c's
  quota sets the floor: at 720 s c had 27 tasks (773 pod-s) left, which take
  386 s on its 2 pods, so about 1106 s. With 9 or 10 pods free, b and e
  finish earlier (2470 pod-s on 7 pods, 353 s, so about 1073 s). If the
  drain misses with c at 2 running pods throughout, the deadline is wrong,
  not the scheduler; the deadline stays as it is (8 min) and the numbers go
  here.
- **contention's share**: a within 1 pod in at least 95% of samples with
  L1 (expected about 97%); b's four excursions are inherent without L2,
  so b may still miss 95%.
- **S3 passes**: g's burst runs 2 tasks within 20 s and the third within
  30 s; x and y share 6 pods, not 5, while g is idle.
- **S6 and real-small keep their verdicts** (no `lending_limit`).

Measured (head `004c5fd`, the policy and checker at L5):

| Profile | Before (77f7974) | After | Evidence |
| --- | --- | --- | --- |
| S3 | PASS; x, y 100% within; guarantee wait 8.7 s | PASS; x 100% (mean +0.01), y 100% (-0.05); reserved wait 7.3 s (2 tasks), lent wait 9.4 s (1 task, bound 30 s); x p95 3.9 to 3.4 min, y 3.9 to 2.1 min | `20261206T182716Z-load-s3-guarantee` |
| S6 | PASS; 15 of 18 follow-ups on their held pod | PASS; 14 of 17; p95 waits a 65 s, b 3.3 min, c 2.6 min | `20261206T183704Z-load-s6-holds` |
| contention | FAIL drain, share (a 94%, b 92%), waits; 282 of 302 completed | FAIL share (a 91%, b 94%, d 88%, e 87%), waits; **drained**: 302 of 302 completed, the last at 1103 s | `20261206T184432Z-load-contention` |
| real-small (sandbox service) | PASS | PASS; at most 4 live; failover 14.5 s | `20261206T190609Z-load-real-small` |

- **Drain: as estimated.** The last task ended at 1103 s (estimate 1050
  to 1110 s, deadline 1127 s). c ran 2 pods from 720 s to 1080 s and ended
  at 1098 s (estimate 1106 s); b at 1103 s, e at 971 s. From 720 s the pods
  ran 8.6 to 8.9 of 10 (0.3 to 0.9 starting: a pod never serves another
  workspace, so a pod that changes hands is a fresh start).
- **Share: entitlement jumps, which L2 would allow for; L2 was not taken.**
  Re-judged offline from the samples, 104 of 109 misses fall within 47 s
  (L2's grace) of a change in that workspace's entitlement: a 20 of 24,
  b 25 of 26, d 22 of 22, e 37 of 37. Judged so, every workspace is within
  1 pod in at least 98.5% of samples. Lending makes the jumps larger, as
  the design said: d's entitlement rises by its whole guarantee when its
  first task arrives, and its pods come back as the borrowers' tasks end.
  Before lending the same count gave a 13 of 22 (the rest the fair-order
  tie, L1): a's misses not explained by a jump fell from 9 to 4.
- **a's 4 other misses (315 to 318 s)**: e's burst stands at 0 pods, so it
  is first in fair order, and each claim for it deletes an idle pod
  (`roomFor`) until the pods starting cover all of e's 50 queued tasks,
  not e's share of 1.2. Pods starting count for no workspace, so e stays
  first while 4 pods start; two of them were a's idle pods, with a 1.4 under
  its entitlement and 2 queued. Fixed below (`f41a293`).
- **Waits: the bounds are below what the documented rule gives at this
  load.** Serving each workspace exactly its entitlement (rounded, FIFO,
  no pod start) gives p95 b 6.2 min, c 7.2 min, e max 10.1 min, against
  bounds of 6, 6 and 10 min. Measured: b 8.3 min, c 7.4 min, e 10.6 min
  (before: 11.4, 7.8, 14.3 min). The profile's note ("the others stay
  under 6 minutes unless one starves") does not hold for an offered load
  1.5 times the pods; the bounds stay as they are.

Then at `ca8cf6a`: `e2e.sh scenarios` against the sandbox service
(`20261206T190947Z-scenarios`) and in pod-template mode
(`20261206T191247Z-scenarios`), `e2e.sh failover`
(`20261206T191534Z-failover`) pass; `e2e.sh locked` failed once
(`20261206T191800Z-locked`) on its MCP session order, the gateway's two
replicas' logs read one pod after the other, fixed by sorting the audit
(`ca8cf6a`), and passed (`20261206T191936Z-locked`).

## Starting pods counted (f41a293, d8993a1), 2026-12-07

Two faults in `roomFor`, the deletion of an idle pod to make room with the
budget full, each with a policy test from the run's shape
(`internal/policy/starting_test.go`):

- **A pod starting in the room made for a workspace counted for no one**
  (`f41a293`). The policy now records the workspace each deletion was for;
  that start counts in its standing until a pod is acquired (oldest first,
  and never more starts than the budget's room outside the policy's pods).
  It counts in fair order and in which idle pod goes: the idle pod of the
  workspace with nothing queued, else of the one that stands highest, else
  the one idle longest (was: idle longest). Occupancy, the quota, the budget
  and the guarantee checks count pods as before. In the rerun, e's burst
  deleted one idle pod (c's, 301.7 s) and took its pod at 308 s. a's
  misses not explained by an entitlement change went from 4 to 0.
- **An idle pod went while a pod started for no one was starting**
  (`d8993a1`, found in the rerun at `f41a293`, `20261206T201616Z`). At
  381 s and 407 s, c's and e's idle pods, both with tasks queued, were
  deleted for b while pods started in the room of a pause or an ended hold
  were on their way. b took one of those, and c and e waited a fresh start
  for the pod they had (e at 0 for 5 samples). The gate "the pods starting
  cover the work in sight" never holds under a backlog. `roomFor` now also
  leaves the idle pods alone while more pods are starting than the starts
  it made for workspaces. Deletions for room in `contention`: 66, 63, then
  45.

Every profile at `d8993a1`, one at a time:

| Profile | Before | At d8993a1 | Evidence |
| --- | --- | --- | --- |
| s1-equal | PASS (c 100%, `112022Z`) | FAIL once (c 94%), then PASS twice (all 100%). The base `3869d1d` also failed once (a, c 95%) and passed once: variance at the threshold, every miss within 47 s of an entitlement change | `205645Z`, `215157Z`, `215653Z`; base `220151Z`, `220650Z` |
| s2-weights | PASS | PASS; all 100% | `210147Z` |
| s4-quota | PASS | PASS; all 100% | `210850Z` |
| s5-elephant | PASS; elephant p95 5.3 min | PASS; elephant p95 4.8 min, mice under 45 s | `211545Z` |
| s7-ties | PASS | PASS; all 100% | `212129Z` |
| s8-priority | PASS; 0 of 87 out of priority | PASS; 0 of 87 | `212441Z` |
| s3-guarantee | PASS; reserved wait 7.3 s, lent 9.4 s | PASS; x, y 100%; reserved wait 7.7 s, lent 8.7 s | `213013Z` |
| s6-holds | PASS; 14 of 17 follow-ups on their held pod | PASS; 14 of 16 | `213748Z` |
| contention | FAIL share (a 91%, b 94%, d 88%, e 87%), waits; drained at 1103 s | FAIL share (a 95%, b 93%, c 100%, d 91%, e 95%), waits (b p95 8.2 min, c 7.0, e max 10.3); drained, 302 of 302, the last at 1090 s | `203740Z` |
| real-small (sandbox service) | PASS | PASS; at most 4 live; failover 15.1 s | `214513Z` |

The evidence is under `/tmp/verify-sandbox-manager/20261206T<time>-load-<profile>`.
`e2e.sh scenarios` against the sandbox service passed at `d8993a1`
(`20261206T214851Z-scenarios`).

- **Contention's share, as expected.** Re-judged offline with L2's 47 s
  grace, as above: a, c, d and e are 100% within, b 99.3%. The only misses
  no entitlement change explains are b at 290 to 292 s: b's tasks ended
  under their holds, their pods paused, and b, first in fair order, took
  the pod already starting at 293.3 s. Deleting an idle pod would have
  started one later. That is the pause plus a 5 s start, not a fault.
- **Contention's waits** stand as before: the bounds are below what the
  documented rule gives at this load (see above).
- **s1-equal at the threshold.** With fixed 20 s tasks, every workspace's
  tasks end together, and a workspace whose queue refills (entitlement up)
  falls 1.3 under for a pod start. 5 or more such samples of 110 fail it.
  The base fails it too. L2's grace would judge these misses; not taken.

