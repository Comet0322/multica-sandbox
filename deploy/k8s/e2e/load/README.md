# Load test

`deploy/k8s/e2e/load.sh [PROFILE]` shows how the manager shares pods between
workspaces under contention and under rising load. It sends the profile's
arrivals to the kind namespace's Multica, records what happens, judges the
history against the profile's criteria, and writes a report. Run it through
the skill so the evidence is kept:

```bash
.claude/skills/verify-sandbox-manager/scripts/e2e.sh load contention
```

The report is `state/report.html` in the evidence directory. It is one file
with inline SVG and no network access. `state/criteria.txt` holds the
criteria table and `state/criteria.json` the full verdict. The script exits 1
when a criterion fails. The design comes from
`.scratch/scheduling-load-test/research.md`.

## What runs

- **Manager**: two replicas on this host behind `deploy/fake/service-proxy`,
  as in `failover.sh`. The dispatch record lives in a Postgres database of
  the run's own. At the profile's `failover_at`, the leader is killed with
  `kill -9`. The follower's time to lead is recorded, and the killed replica
  is started again.
- **Pods**, set by the profile's `mode`:
  - `simulated` (the main mode): `deploy/fake/simpods` stands in for the
    sandbox service. Each sandbox is a small stock daemon on this host, with
    no container and no Kubernetes pod. It registers, heartbeats, keeps the
    wake socket open and claims one task at a time. It reports each task
    started, then completed (or failed at the agent's `SIMPODS_FAIL_RATE`)
    after a time drawn from `SIMPODS_DURATION`. Because the pods live
    outside the manager, they keep running through a failover.
    `cmd/sandbox-devpods` cannot do this: its pods live in its own process,
    and it has no database and one replica.
  - `real`: the fake agent image in the kind namespace, or the sandbox
    service's pods with `E2E_SANDBOX_SERVICE_URL` (see `../README.md`). The
    fake agent sleeps `SANDBOX_FAKE_SLEEP`, which is the task distribution's
    median. Keep these profiles small.
- **Driver** (`sandbox-load drive`): creates one agent per workspace, then
  sends issues and follow-up comments at the times of a schedule drawn from
  the profile's seed. This is an open model: an arrival goes out at its time
  whatever the manager does. Each arrival's planned and actual send time is
  logged, and an arrival sent later than `max_lag` fails the run. Every
  second the driver samples the leader's `/v1/inventory` (through the
  proxy), each manager's CPU time and RSS from `/proc`, and the simpods
  count. After the last arrival it waits up to `drain` for every queue to
  empty, then reads every issue's task runs from Multica.
- **History**: `arrivals.jsonl`, `samples.jsonl`, `multica-tasks.jsonl`,
  `issues.jsonl`, the dispatch record (`record-tasks.json`,
  `record-pods.json`) read from Postgres after the managers stop,
  `simpods-events.jsonl` (each pod's create, ready, claim, start, end and
  delete), `events.jsonl` (kill, leading, restart), and the managers' logs
  and audit.

## The checker

`sandbox-load report` reads only the history. Waits are measured from the
time Multica queued the task (its `created_at`), never from the driver's
send time. "Claimed" is the dispatch record's `claimed_at`, and "started" is
Multica's `started_at`. Percentiles are exact (nearest rank).

The fair-share calculator (`oracle.go`) works from the rules in
`docs/DEPLOYMENT.md`, independently of `internal/policy`:

- A guarantee is kept while its workspace has work waiting. With nothing
  waiting, only its reserved part (`guarantee - lending_limit`) is kept, and
  the lent part goes to the others. When the guarantees add up to more than
  the pods, each is scaled down in proportion, the lent part first.
- The pods beyond the guarantees are shared by weight among the workspaces
  with work waiting (weighted water-filling). Each workspace is capped by its
  quota and by what it can use.
- A workspace with nothing waiting keeps its running pods. A borrowed pod
  counts in the borrower's occupancy. Its held pods
  are paused and its idle pods can be deleted for the budget, so they are
  shared out.

Entitlements are fractional. The report also shows how often the manager's
own `target_pods` differs from the calculator.

| Criterion | Kind | Rule |
| --- | --- | --- |
| open-loop arrivals | hard | Every planned arrival sent and accepted, none later than `max_lag` |
| drained | hard | Every queue empty within `drain` of the last arrival |
| budget never exceeded | hard | Live pods ≤ budget in every sample. In simulated mode, the simpods count too |
| quota never exceeded | hard | Claimed tasks at once ≤ quota, from the record's claim and end times, and running pods in every sample |
| a reserved part never taken | hard | In every sample, the occupied pods plus every unmet reserved part (scaled to the live pods) fit in the budget. With no `lending_limit` the reserved part is the guarantee |
| every task ended exactly once | hard | Every issue has a task. Every task completed (or failed as simulated), is ended in the record, and was started once by one pod (simulated mode), or got one fake-agent comment per completed task (real mode). The record holds no other task |
| no running task stopped | hard | Every lease ended by its pod's report or by Multica's end, never as lost or let go |
| failover | bound | The follower leads within `failover_gap` of the kill |
| weighted share | bound | In each listed phase, after `settle`: every workspace with work waiting is within `within` pods of the calculator in at least `fraction` of samples, with a mean deviation within `mean_within` |
| no starvation below entitlement | bound | A workspace with work waiting and at least a pod under its entitlement claims again within `bound` |
| a guaranteed workspace gets its pods | bound | A task within its workspace's reserved part (counting the tasks queued before it) is claimed within `guarantee_wait` |
| a lender gets its lent pods back | bound | A task beyond its workspace's reserved part but within its guarantee is claimed within `lent_wait`: its pods may be borrowed and come back as the borrowers' tasks end. Required with `guarantee_wait` when a workspace lends |
| waits | bound | Queued-to-claimed p95 and max per workspace |
| pick rule, ties | bound | Each claim, replayed from the record, went to a workspace with the fewest pods beyond its guarantee per weight. In a tie it went to the longest wait (exact while holds are off) |
| priority within a workspace | bound | Share of claims made while a higher-priority task of the same workspace had waited a second |
| hold hit rate | reported or bound | Follow-ups queued within their hold that ran on the held pod |
| Jain's index | reported | Mean over the share window of occupied ÷ entitled |

## Stress ramps

A profile with `steps` is cut into equal steps, and each ramp moves one
thing. `plan` prints the expected ceiling before the run:
min(1 claim per dispatch tick, budget ÷ mean task time). For each step the
report shows the offered, claimed and completed rates, wait percentiles, the
queue's mean and rise, and the dispatch tick's mean and worst second. The
tick comes from `/v1/inventory`'s `timings`, along with the time spent in
pending reads, claims and record writes. The report also shows CPU and RSS,
and the p95 latency of Multica and of the inventory. The first step past the
knee is the first one where:

- completions (shifted by the mean task time) fall below `completion` of
  the arrivals,
- the queue rises by 5 or more through the step's second half, or
- p95 wait exceeds `wait_factor` times the first step's.

A step is discarded when its sampled mean queue does not match the
queue the tasks themselves account for. That figure is the time each task
spent queued within the step, divided by the step's length (Little's L = λW
on the sample path). The match must be within `little_tolerance`, or within
the step's arrival rate × 1 s (Multica's `created_at` has whole seconds) plus
half a task. A mismatch means the sampled queue is wrong. Set
`after_step` to fail a run whose knee comes too early.

| Profile | Moves | Expected knee |
| --- | --- | --- |
| `ramp-rate` | Arrival rate, 0.25 to 1.5 tasks/s on 40 pods | One claim per tick, about 1/s |
| `ramp-workspaces` | Workspaces served, 4 to 32, at 0.5 tasks/s. The driver creates each step's workspaces | Where the tick, which reads every workspace's queue one after another, passes 1 s |
| `ramp-burst` | Bursts of 10, 20 and 40 on 20 pods, then recovery | Drain time about N s; recovery back to the first step |

A ramp over the budget (R3 in the note) does not fit in one run, because
`SANDBOX_MAX_PODS` is read at start. Run a profile per budget instead.

## Profiles

Every time is an offset from the run's start, written as a Go duration.
`sandbox-load plan -profile P` prints a profile's schedule and load
without running it.

```yaml
name: contention
description: ...
seed: 7                  # the schedule and the simulated tasks repeat with it
mode: simulated          # or real
pods: {budget: 10, warm: 2, start: 5s, hold_timeout: 0s, quota: 0}
manager: {replicas: 2, failover_at: 8m, sync: 5s, reconcile: 30s, env: {}}
sample: 1s
drain: 8m                # how long after the last arrival every task may take to end
max_lag: 5s
workspaces:
  - name: a
    guarantee: 2
    lending_limit: 1     # of the guarantee, what others may use while it has nothing waiting
    weight: 2
    quota: 0
    hold_timeout: 2m     # this workspace's override
    task: {uniform: [20s, 40s]}   # or fixed, exponential (mean), lognormal {median, p95}
    fail_rate: 0
    priority: {high: 1, none: 3}  # mix of issue priorities
    arrivals:
      - poisson: {per_minute: 8, from: 0s, until: 10m}
      - burst: {at: 5m, count: 50, spread: 0s}
      - stairs: {per_minute: [3, 6, 12], step: 3m, from: 0s}
    follow_ups: {probability: 0.5, after: {uniform: [40s, 80s]}, max: 2}
    copies: {count: 32, steps: [4, 8, 16, 32]}  # NAME-01..; with steps they join step by step
phases:
  - {name: contention, from: 1m, until: 10m}
steps: {every: 3m, count: 6, dimension: arrival rate}
checks:
  share: {phases: [contention], settle: 75s, within: 1, fraction: 0.95, mean_within: 0.5}
  starvation: {bound: 90s}
  guarantee_wait: {bound: 30s}
  lent_wait: {bound: 70s}
  waits: {max: 6m, p95: 0s, per_workspace: {e: {max: 10m}}}
  failover_gap: 20s
  order: {fraction: 0.9, ties_fraction: 0.9}
  priority: {max_inversions: 0.05}
  hold_hits: {min: 0.5}
  knee: {completion: 0.95, wait_factor: 2, little_tolerance: 0.1, after_step: 0}
```

Each profile's comment says why its bounds have the values they have.

## Not yet

Soak runs, and Postgres or Multica restarts during load, come later. So do
replays of the company's arrivals (`metrics.sh` 08) and a run per budget.
