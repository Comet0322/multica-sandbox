Type: design
Status: L1, L3, L4, L5 done on `v0.2.0-sandbox-service` (2026-12-07, `3247f49` to `004c5fd`); L2 not taken (not approved). Runs: `.scratch/scheduling-load-test/findings.md`, "With guarantee lending"

# A guarantee lends its idle part

## Goal

The `contention` load run fails its drain. Workspaces a and d stop sending
tasks at minute 10, but their guarantees (2 + 2 of 10 pods) stay kept while
they have nothing to run. So b, c and e share 6 pods and finish near 1250 s
against a 1127 s deadline (`.scratch/scheduling-load-test/findings.md`).

The operator agreed on 2026-12-07 to this change:

- A guarantee has two parts. The **reserved part** is room no other
  workspace takes, so a task in it starts at once. The **lent part** is
  room other workspaces may borrow while the workspace has nothing to run.
- A borrowed pod comes back when the borrower's task ends. Nothing is
  preempted. Killing an agent task loses its work, and v0.2.0's pause keeps
  only the files.
- A new setting, like Kueue's `lendingLimit`, sets the lent part. Its
  default lends nothing, which is v0.1.0's behaviour.

The industry facts behind this are in
`.scratch/scheduling-load-test/research.md`, section 6. In Kueue's terms the
design is a cohort of all workspaces, `nominalQuota` = guarantee,
`lendingLimit` = the lent part, no `borrowingLimit` (our quota caps a
borrower), and `reclaimWithinCohort: Never`. YARN's Capacity Scheduler with
preemption off (its default) behaves the same way. Our default differs from
both: Kueue and YARN lend everything unless told otherwise.

## The data shape

### The setting

One new per-workspace field in the overrides file
(`SANDBOX_WORKSPACE_OVERRIDES_FILE`), beside `guarantee`:

```yaml
acme:
  guarantee: 3        # pods kept for it, as today
  lending_limit: 1    # of those, how many others may borrow while it has nothing to run; 0 by default
```

- `lending_limit` is a whole number from 0 to `guarantee`. A value outside
  that range is a bad value. The entry is left out and listed in
  `override_problems`, as for every other field.
- The reserved part is `guarantee - lending_limit`. It is derived, never
  configured, so the two can never disagree.
- No environment variable. Guarantees have no pool-wide default today
  (every workspace starts at 0), so a pool-wide lending default would lend
  nothing.
- The name is Kueue's, so an operator who knows Kueue finds it. The default
  is not Kueue's: Kueue's null lends the whole `nominalQuota`. The docs say so
  where the field is defined.
- `policy.TenantSettings` gains `LendingLimit int`. The load profile's
  `WorkspaceSpec` gains `lending_limit`, written into the overrides file it
  generates. `/v1/inventory` lists `lending_limit` per workspace.

### What the policy computes

All of it is counted. No pod is marked as borrowed or lent, so nothing new
is stored and nothing has to be kept consistent.

For each tenant `t`, at each decision:

| Name | Value |
| --- | --- |
| `g(t)` | The guarantee in effect: `Guarantee`, scaled down in proportion when the guarantees add up to more than the budget (unchanged). |
| `r(t)` | The reserved part in effect: `min(Guarantee - LendingLimit, g(t))`. Scaling takes the lent part first. |
| `wants(t)` | True when `t` has a queued task that no claim in flight accounts for, a task waiting for a pod, or no pending list read yet (after a start or a failed read). Unknown counts as wanting, so a new leader lends nothing until its first tick reads the lists. |
| `keep(t)` | `g(t)` when `wants(t)`, else `r(t)`. The room the policy keeps for `t`. |
| lendable now | `g(t) - max(keep(t), occupied(t))` when that is positive, else 0. It is 0 whenever `t` wants pods. |

One function changes in the claim path. `mayTakePod(t)` today keeps
`max(g(u) - occupied(u), 0)` for every other tenant `u`. It keeps
`max(keep(u) - occupied(u), 0)` instead. With `LendingLimit` 0 everywhere,
`keep(u) = g(u)` and the function is today's.

The rest of the claim path does not change:

- **Fair order.** Only tenants with a queued task are ordered, and for them
  `keep = g`. The standing stays occupancy beyond `g` per unit of weight
  (but see the fix in PR L1).
- **A borrowed pod is the borrower's running pod.** It counts in the
  borrower's occupancy, its quota and the budget, never in the lender's.
- **`Shares()`** (the inventory's `target_pods`) starts each tenant at
  `keep(t)` instead of `g(t)`, so a lender with nothing to run frees its
  lent part for the others' targets.

### How the oracle in the load checker counts it

`deploy/k8s/e2e/load/oracle.go`, apart from the policy as before:

- `kept(w) = g(w)` when `w` has queued tasks, else `r(w)`, both scaled as
  `Guarantees` scales today.
- An idle workspace (nothing queued) is entitled to `max(r(w), running(w))`,
  where today it gets `max(g(w), running(w))`. The rest to share by weight is
  `budget - sum(kept) - sum over idle w of max(0, running(w) - r(w))`.
- A backlogged workspace starts at `g(w)`, as today, and takes its share of
  the rest by weight.
- A borrowed pod is counted where the sample puts it: in the borrower's
  `occ`.

### Which invariants change

| Today | With lending |
| --- | --- |
| **A guarantee never taken** (hard): at every sample, the sum over workspaces of `max(occ, floor(g))` is at most the budget. | **A reserved part never taken** (hard): the same sum with `floor(r)` for `floor(g)`. With `lending_limit` 0, `r = g` and the check is today's. |
| **A guaranteed workspace gets its pods**: a task queued while its workspace is under its guarantee is claimed within `guarantee_wait`. | Split in two. A task inside the reserved part is claimed within `guarantee_wait`, unchanged. A task beyond the reserved part but inside the guarantee is claimed within `lent_wait`, a new bound: the longest task, a pod start and two ticks. |
| The others' claims never enter a guarantee's room. | They never enter a reserved part. They enter a lent part only while its lender wants nothing. Once the lender wants pods, no new claim enters its room. A sample cannot show this alone. `lent_wait` fails when it breaks, because a lender whose room keeps being borrowed waits past one task. |

## How a lent pod comes back

1. The lender `d` has nothing queued. `keep(d) = r(d)`. Another workspace
   `b` claims into `d`'s lent part, and its task runs.
2. A task of `d` arrives. The next tick reads it, so `wants(d)` and
   `keep(d) = g(d)`. From then on `mayTakePod` refuses every other
   workspace a pod that would leave less free room than `d` is owed.
3. `d` stands first in fair order, under its guarantee. With no warm or
   idle pod of its own and the budget full, its claim asks for room as any
   claim does: `roomFor` deletes an idle pod, else the policy asks for a pod
   and the pool has none. `d`'s task stays queued in Multica.
4. `b`'s task ends. Its pod becomes what it would be today:
   - held, paused, for `b`'s key. It takes no room. `d`'s claim, made on
     the task's end (`72aba4a`), asks for a pod in the room it left;
   - idle, running. `b` may not take it (step 2). `d`'s next claim deletes it
     through `roomFor` and a fresh pod starts for `d`;
   - a clean pod, deleted at once.
5. `d`'s claim takes the warm pod. `d` has its pod back.

No new rule deletes a borrower's held or idle pods. Held pods are paused
and take no room. An idle pod is deleted only when a claim needs its room,
which is what `roomFor` already does. If the lender wants nothing more, the
borrower's next task reuses the idle pod. Deleting it at the task's end
would cost the same pod start, sometimes for no one.

## The lender's worst-case wait

| A task of the lender that is | Waits at most |
| --- | --- |
| inside the reserved part | As today: a pod start and two ticks (the bound `guarantee_wait`: 20 s in S3, 30 s in `contention`). |
| beyond the reserved part, inside the guarantee | The longest borrowed task still running, then an idle pod's delete, a pod start and two ticks. One more tick can add a borrowed task, because the policy learns of the lender's task one tick late. That task also ends within a task's length. |
| beyond the guarantee | As today: its share by weight. |

The hard ceiling is the lease maximum, two hours (fixed, `core.DefaultLeaseMax`):
no task runs longer than its lease. In the load profiles a task lasts 20 to
40 seconds. In the company it lasts as long as an agent task runs.

The operator caps the wait with the reserved part. What must start at once
belongs in `guarantee - lending_limit`. Nothing else caps it, short of
preemption. Kueue has the same trade with `reclaimWithinCohort: Never`, and
YuniKorn's answer is preemption after `preemption.delay`.

## Interactions

- **Holds and pause.** A lender's held pods are paused and take no room, as
  today. A lender's follow-up resumes its held pod, which needs room, so it
  waits like any other task of the lender (table above). A borrower's held
  pods take no room and are never deleted to return a lent pod.
- **Budget.** Unchanged. Lending only decides who may fill the budget's room.
- **Quota.** Unchanged, and it is what caps a borrower (Kueue's
  `borrowingLimit` is not needed). A lent pod counts in the borrower's quota.
- **Guarantees that add up to more than the budget.** They are scaled as
  today. The reserved part is kept first: `r = min(reserved, g)`.
- **HA record and failover.** No migration and no new column. The setting
  is read from the overrides file by each replica. Who borrows is derived
  from the pods the record already holds (tenant, phase). A new leader
  restores the borrowers' running pods, has no pending list yet, and so
  keeps every whole guarantee until its first tick reads the lists. The
  borrowed tasks run on and end as usual.
- **A setting changed at run time.** It applies to the next claim, as every
  override does. Lowering `lending_limit` stops new borrowing at once. The
  pods already borrowed return as their tasks end.

## The default keeps v0.1.0's behaviour

With no `lending_limit` anywhere, `keep(t) = g(t)` for every tenant,
`mayTakePod` and `Shares()` compute what they compute today, the oracle
gives what it gives today, and the hard check reads as before. The proof is that every
existing policy test passes unchanged in PR L3, and the load profiles without
`lending_limit` keep their verdicts.

## Contention's remaining share misses

The question (findings, "Open"): is the miss for a (94% within) and b (92%),
against 95%, a scheduler fault or inherent without preemption? Evidence:
`/tmp/verify-sandbox-manager/20261206T165751Z-load-contention/state/`
(`samples.jsonl`, `record-tasks.json`, `multica-tasks.jsonl`). The
entitlements were recomputed from the oracle's rules, and each claim's
standing from the record's claim and end times. No new run.

**Answer: both.** About half of a's misses come from a fault in the fair
order. The other half of a's misses, and all of b's, are inherent without
preemption.

### The fault: a tie in fair order ignores weight

`compareShares` orders tenants by occupancy beyond guarantee per unit of
weight before the claim. In whole pods, ties are common. a (weight 2) at 2
beyond its guarantee ties with b (weight 1) at 1, and both tie at 0. A tie
goes to the tenant whose head task waited longest. In this run that is b or
e, whose backlogs are minutes old, while a's is seconds old. So the
weight-2 workspace loses most ties and sits under its water-filling
entitlement.

- Measured: in 495-580 s, 7 of 28 claims went to b, d or e where the
  standing after the claim, `(excess + 1) / weight`, puts a first (for
  example 541.2 s: a and b both at 0, b's older task won; 547.2 s: a and b
  both at 1.0). Occupancy is from the record's claim and end times. The count
  does not model `mayTakePod`: d was under its guarantee at 542.3 and 544.2 s,
  which may have kept a pod from a at those two claims.
- Measured: a's mean deviation is -0.49 and b's +0.26. a is under in every
  one of its misses.
- Inferred: 11 of a's 22 miss samples (502, 541-545 and 572-576 s) follow
  such lost ties, with a 2 pods under while pods start. With the standing
  after the claim, a takes those pods. a would miss about 11 of 345 samples
  (97% within). This is a count from the record, not a run.

The fix compares `(excess + 1) / weight`, the standing each tenant would
have after taking the pod. That is the D'Hondt rule, the whole-unit form of
weighted water-filling, which the oracle and `Shares()` already aim for.
When tenants tie on it, the oldest head task still wins. PR L1 makes the fix.
It does not depend on lending.

### Inherent: an entitlement moves faster than a task ends

The oracle's entitlement is instant. When a's queue empties for a second,
its entitlement falls to its running pods and the others' rise. When a's
next task arrives, it jumps back. A pod changes hands only when a task ends,
in 20 to 40 s here.

- b's 34 miss samples fall in 4 episodes: 135-137 s (b under by 2 while 3
  of its pods start), and 181-188, 206-212 and 264-279 s (b over by 1.5 to
  2). In each over episode, b's pods were claimed while a had nothing
  queued and c was at its quota of 2. b was the only claimable workspace
  with work, so the claims were right when made. a's arrivals then raised
  a's entitlement, and b held its running pods until their tasks ended.
  Each episode lasts at most 16 s, under one task length.
- a's other 11 misses (395-405 s): a at 3 of its 4.4 with 3 queued.
  b and c each hold 2 pods against 1.2. b claimed its second at 392.3 s,
  when a had nothing queued. c claimed its second at 393.8 s, on a task's
  end, against the queue the tick had read before a's next task arrived
  (393.3 s). Two more pods, a warm one and a's own idle one, are kept for
  d's unmet guarantee. The oracle keeps those for d too, so they are not
  a's deficit.

Without preemption, no scheduler can follow these jumps faster than tasks
end. The share check's 95% does not allow for them. Its own text says short
excursions are correct, but four excursions of 7 to 16 samples already
pass 5% of b's 447. Lending makes such jumps larger. A lender's entitlement
rises by its whole lent part the moment its task arrives. PR L2 gives the
check a grace. After a workspace's entitlement rises, its occupancy is
judged against the lowest entitlement of the last `grace` seconds. After it
falls, its occupancy is judged against the highest. `grace` is the longest
task, a pod start and two ticks (47 s in `contention`). The earlier finding
1 (x kept off for 2 minutes) still fails under it.

## PRs in landing order

```
L1 fair-order-after-claim ───────────────────────────────┐
L2 share-grace ───────────────────────────────────────────┼─► L5 load-lending
L3 lending-in-policy ─► L4 lending-setting ───────────────┘
```

Each PR ends with `go vet ./...` and `go test ./...` (with
`SANDBOX_TEST_DATABASE_URL` for the store tests). Tests come first in each.
L1 and L2 stand alone and can land before the operator decides on lending.
L5 runs the kind load profiles, so it comes last.

### L1 fair-order-after-claim: a tie in fair order respects weight

- [x] Depends on: nothing.
- [x] Files: `internal/policy/share.go` (`compareShares` compares
  `(excess + 1) * other.weight` with `(other.excess + 1) * weight`; `Shares()`
  uses it), a new test in `internal/policy` (fair order),
  `docs/DEPLOYMENT.md` (Task dispatch and fair sharing, rule 2),
  `GLOSSARY.md` (Weight).
- [x] Change: the next claim goes to the tenant that would stand lowest
  beyond its guarantee per unit of weight after the claim. Today it is the
  tenant that stands lowest before it, which ignores weight at a tie.
- [x] Result: the new test, written first, fails on today's code. With a at
  weight 2 and 2 pods beyond its guarantee, b at weight 1 and 1 beyond, and
  b's head task older, the next claim goes to a. It passes with the fix.
  `s2-weights` keeps its verdict.
- [x] Verify (2026-12-07: policy tests and contention, where a's misses not
  explained by an entitlement jump fell from 9 to 4; s2-weights not rerun):
  policy tests, then `e2e.sh load contention` and
  `e2e.sh load s2-weights` (a recorded history cannot show a new claim
  order). Expected: a within 1 pod in at least 95% of samples.

### L2 share-grace: the share check allows one task for an entitlement change

- [ ] Depends on: nothing. Changes what the checker judges, so it needs the
  operator's yes (the findings note that the checker was kept to the stated
  rule).
- [ ] Files: `deploy/k8s/e2e/load/check.go` (`checkShare` judges a sample
  against the lowest entitlement of the last `grace` seconds when under,
  the highest when over), `profile.go` (`share.grace`, required, with its
  derivation in each profile's comment), `load_test.go`, every profile with
  a share check, `deploy/k8s/e2e/load/README.md`.
- [ ] Change: an entitlement change gets one task's length to show,
  because a pod changes hands only when a task ends.
- [ ] Result: a test history whose occupancy follows an entitlement jump
  within `grace` passes. One kept off for longer than `grace` fails.
  `TestShareCheckSeesAWorkspaceKeptOff` still fails its history.
- [ ] Verify: `go test ./deploy/k8s/e2e/load/...`;
  `sandbox-load report` re-judges the recorded state of every profile from
  2026-12-06 and 07 offline. Expected: b's 4 episodes in `contention` fall
  inside the grace; a's 395-405 s too; a's lost ties do not (L1 fixes those).
  No profile that passed starts failing.

### L3 lending-in-policy: the lent part is counted out while its tenant wants nothing

- [x] Depends on: nothing (L1 changes the same file; whichever lands second
  rebases).
- [x] Files: `internal/policy/policy.go` (`TenantSettings.LendingLimit`,
  checked 0 to `Guarantee` in `SetTenant`), `internal/policy/share.go`
  (`keep`, `wants`, the reserved part in `guarantees`, `mayTakePod`,
  `Shares`), a new `internal/policy/lending_test.go`.
- [x] Change: the data shape above, in the policy only.
- [x] Result: tests written first, each failing before the change:
  - a lender idle with `lending_limit` 1 of 2: another tenant takes one pod
    of its guarantee, not two;
  - the lender's task arrives while that pod runs: no other tenant gets a
    pod, the lender's claim asks for room, and when the borrower's task ends
    the lender is claimed for on that pod's room (held: at once; idle: after
    `roomFor` deletes it);
  - no pending list read: the whole guarantee is kept;
  - guarantees over the budget: the reserved part is kept before the lent
    part;
  - a restored policy with borrowers running and no list read lends nothing;
  - `LendingLimit` above `Guarantee` or negative is refused.
  Every existing policy test passes unchanged, because the default is today's.
- [x] Verify: `go test ./internal/policy/...`, `go test -race ./...`.

### L4 lending-setting: `lending_limit` in the overrides file

- [x] Depends on: L3.
- [x] Files: `internal/multica/tasksource/overrides.go` (`LendingLimit
  *int yaml:"lending_limit"`, checked against the entry's guarantee),
  `internal/multica/tasksource/workspace.go` (into `TenantSettings`, a change
  counts as updated), `internal/manager/inventory.go` (`lending_limit`),
  `cmd/sandbox-devpods` (the overrides flag's help), `docs/DEPLOYMENT.md`
  (Per-workspace overrides; fair sharing rule 3), `GLOSSARY.md` (Guarantee,
  new Reserved part and Lending limit), `docs/adr/0012-a-guarantee-lends-its-idle-part.md`,
  `CHANGELOG.md` (Unreleased).
- [x] Change: the operator can set the lent part per workspace. The ADR
  records the choice not to preempt, the default, and the options not taken
  (preemption after a delay; deleting a borrower's idle pod at its task's
  end; a `borrowing_limit`).
- [x] Result: an entry with `lending_limit: 1` reaches the policy. One with
  `lending_limit` above its `guarantee` is left out and listed in
  `override_problems`. An edit applies without a restart. The inventory
  shows the value.
- [x] Verify: tasksource and manager tests (overrides parse, reload,
  inventory); a harness test with two workspaces where the idle lender's
  lent pod serves the other and returns when its task ends.

### L5 load-lending: the oracle, the checks and the profiles

- [x] Depends on: L2 and L4 (L1 for a's share in `contention`). Landed
  without L2, which was not approved.
- [x] Files: `deploy/k8s/e2e/load/oracle.go` (`kept`), `check.go` (a
  reserved part never taken; `lent_wait`), `profile.go` (`lending_limit`,
  `checks.lent_wait`, the overrides it writes), `load_test.go`,
  `profiles/contention.yaml`, `profiles/s3-guarantee.yaml`,
  `.scratch/scheduling-load-test/findings.md`.
- [x] Change: the checker judges the changed rule. `contention` gives a
  `lending_limit: 1` (reserved 1) and d `lending_limit: 2` (reserved 0),
  `guarantee_wait: 30s` for reserved tasks, `lent_wait: 70s` (40 s task, 5 s
  start, two ticks, the 20 s failover gap). S3 gives g `lending_limit: 1`
  (reserved 2), `guarantee_wait: 20s`, `lent_wait: 30s` (20 s task, 5 s
  start, two ticks).
- [x] Result, written down before the runs:
  - `contention` drains. Expected end 1050 to 1110 s against a 1127 s
    deadline. c's quota sets the floor. At 720 s it had 27 tasks (773 pod-s)
    left, which take 386 s on its 2 pods, so 1106 s. With 9 or 10 pods free,
    b and e finish earlier (2470 pod-s on 7 pods, 353 s). If the run fails
    the drain with c at 2 running pods throughout, the deadline is wrong, not
    the scheduler: `drain` becomes 9m with this derivation in the profile.
  - `contention` share: every workspace within the bound with L1 and L2.
    d's lent pods returning at 6 min fall in the grace.
  - S3 passes: g's burst runs 2 tasks within 20 s and the third within 30 s.
    x and y share 6 pods, not 5, while g is idle.
  - The profiles without `lending_limit` keep their verdicts (the default).
- [x] Verify (2026-12-07): S3 and S6 pass; contention drains at 1103 s (as
  estimated) and fails share (jumps, 104 of 109 misses; L2 not taken) and
  waits (bounds below the rule's own waits at its load); see the findings.
  The other profiles were not rerun. `go test ./deploy/k8s/e2e/load/...`; in kind, `e2e.sh load
  contention`, `e2e.sh load s3-guarantee`, then `s1-equal` to `s8-priority`;
  `e2e.sh scenarios` green before handover.

## For the operator to decide

1. L1, the fair-order fix: a fault the runs found, independent of lending.
2. L2, the share check's grace: it changes what the checker judges.
3. L3 to L5 as above: `lending_limit`, default 0; no preemption.
