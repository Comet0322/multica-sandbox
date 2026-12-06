Status: open

# How schedulers are tested under contention and load, and a test for the manager

Question from the operator (2026-12-06): before v0.1.0 goes into the company, how does the manager schedule under contention and under rising load, and how do enterprises and open-source projects test schedulers like it? This note collects what they do, from primary sources, and proposes the test we build next. Every source was read on 2026-12-06. "Inferred" marks a claim drawn from our code or docs rather than from a source.

## What we are testing (from our docs and code)

- Every dispatch tick (`SANDBOX_POOL_WAKE_INTERVAL`, 1 s) the core reads the pending list of every runtime of every served workspace, then claims **at most one task** (docs/DEPLOYMENT.md, "Known limits": filling pods after a burst takes about a second per task).
- The reads are **sequential**: `readPending` loops workspaces × kinds (`internal/core/dispatch.go:186`), and `Runtimes.Pending` loops the runtime IDs (`internal/multica/runtimes.go:279`). Tick duration therefore grows with workspaces × kinds × runtimes × Multica's GET latency (inferred).
- Fair share counts whole pods a workspace **occupies** (running, held, idle). Pick: fewest pods beyond guarantee per unit of weight, then longest wait. Guarantees are reserved even when unused. Quota counts running tasks and claims in flight. Nothing running is preempted; holds and idle pods are deleted for the budget from the workspace furthest over its share, never inside another's guarantee.
- `/v1/inventory` already exposes per workspace `occupied_pods`, `target_pods`, `queued`, and per pod phase and workspace. `/v1/leases` and the audit log give claim and end times. There is no `/metrics` yet (two-services-with-ha issue 08).
- `cmd/sandbox-devpods` runs the real core and policy on simulated pods against a real Multica, but with an in-memory store (`forgetful{}`) and one replica. It therefore does **not** exercise the Postgres writes or the leader election, which `.scratch/rollout-evaluation/plan.md` step 1 assumes it does.
- `deploy/devpods/run.sh` already drives open-loop arrivals (timed bursts, independent of completions), but it has fixed shapes, no seed, and no measurement or pass criteria.

## 1. Kubernetes

| Project | What it tests | How | Metrics | Source |
| --- | --- | --- | --- | --- |
| scheduler_perf | Scheduler throughput regressions per workload topic | Integration test that runs only the scheduling components, without booting a cluster. YAML templates set initial and measured pods and node counts. Labels pick `performance`, `integration-test` or `short` (presubmit) | `SchedulingThroughput` average against a threshold. Thresholds come from history: the minimum average of recent runs, recalculated at 20% below the median (40% for noisy workloads). JSON plus gnuplot `.dat`, CPU, heap, mutex and trace profiles. Profiling costs about 8-10% throughput, so only runs with the same flags are compared | https://github.com/kubernetes/kubernetes/blob/master/test/integration/scheduler_perf/README.md |
| Scalability SLOs | What "fast enough" means for a cluster | SLI per 5-minute window. The SLO is the share of good minutes per cluster-day | Pod startup: creation to all containers started, observed by watch, excluding image pull and init containers, **p99 ≤ 5 s**. API mutating calls p99 ≤ 1 s. Valid only while churn ≤ 20 requests/s | https://github.com/kubernetes/community/blob/master/sig-scalability/slos/slos.md |
| clusterloader2 | The SLOs above at scale, in CI | Declarative test of desired cluster states plus a tuning set that paces how they are reached: `qpsLoad`, `randomizedLoad`, `steppedLoad` (bursts every X s), `timeLimitedLoad`, `parallelismLimitedLoad`, `poissonLoad` (Poisson arrivals at rate λ) | `PodStartupLatency` (checks the SLO), `APIResponsivenessPrometheus`, `SchedulingThroughput`, `ResourceUsageSummary` (fails on a resource constraint). A barrier timeout fails the test | https://github.com/kubernetes/perf-tests/blob/master/clusterloader2/README.md, https://github.com/kubernetes/perf-tests/blob/master/clusterloader2/api/types.go |
| kwok | Control planes at scale without kubelets | Fake nodes and pods whose lifecycle is scripted (Stages) | About 1k nodes and 100k pods on one machine. It cannot run workloads: pods do nothing | https://kwok.sigs.k8s.io/ |
| kube-scheduler-simulator | Why the scheduler chose a node | kwok-backed fake cluster; each pod is annotated with every filter and score plugin's result; snapshots, record and replay | Per-plugin decisions, not load | https://github.com/kubernetes-sigs/kube-scheduler-simulator |
| agent-sandbox (SIG Apps) | Sandbox and claim startup under load, the closest project to ours | clusterloader2 recipes: rapid burst (1000 claims × 10 bursts against a 1000 warm pool), high-volume ramp up then down, steady-state churn, throughput, warm-pool burst. Runs on GKE or kind | Claim startup (API receipt to Ready) **p50/p90 ≤ 1 s, p99 ≤ 5 s** as defaults. Controller-side latency measured separately, so API and network time is the difference. Refill ceiling about 70-85 sandboxes/s per pool | https://agent-sandbox.sigs.k8s.io/docs/performance-assessment/ |

## 2. Batch and queue schedulers with fair sharing

| Project | What it tests | How | Metrics | Source |
| --- | --- | --- | --- | --- |
| Kueue scheduler perf | Admission scheduling regressions, including fair sharing (AFS) | A generator config of cohorts, ClusterQueues, LocalQueues, workloads and their creation interval. A runner creates the objects and mimics execution. MinimalKueue runs only the core controllers and scheduler, so CPU profiles stay clean. Variants: baseline, TAS, AFS (2 cohorts × 10 queues) | Execution statistics from watched events, metrics dumps, CPU profiles. A checker compares against per-variant `rangespec.yaml`. AFS ranges stay "provisional until CI history exists" | https://raw.githubusercontent.com/kubernetes-sigs/kueue/main/test/performance/scheduler/README.md |
| Kueue fair sharing | What "fair" means there | Preemption fair sharing by Dominant Resource Share among cohort members. Admission fair sharing orders by decayed historical usage (`usageHalfLifeTime`, sampled every `usageSamplingInterval`), divided by LocalQueue weight, plus an **entry penalty** added at once so a burst cannot jump ahead before usage updates | A proof that two workloads cannot preempt each other in a cycle | https://kueue.sigs.k8s.io/docs/concepts/fair_sharing/, https://raw.githubusercontent.com/kubernetes-sigs/kueue/main/site/content/en/docs/concepts/admission_fair_sharing.md |
| Volcano tuning study | Where throughput is lost at 10k pods | kind on one 8-core machine (and a 24-core one). The same 10k pods split as 10000×1, 500×20, 20×500, 1×10000. Timestamps from API server audit logs | **Cumulative created vs scheduled pods over time**; the slope is throughput and the gap is the backlog. Found webhook timeouts and a V-shaped curve over worker threads ("not the higher the better") | https://volcano.sh/en/docs/user-guide/how_to_tune_volcano_performance |
| kube-scheduling-perf | Kueue vs Volcano vs YuniKorn on one harness | kind, cluster recreated per run so each scheduler starts equal. Parameters: nodes, queues, jobs per queue, pods per job, gang | Audit-log timestamps, Grafana dashboard | https://github.com/wzshiming/kube-scheduling-perf |
| YuniKorn (kubemark) | Throughput at 2k-4k nodes | Hollow kubelets; 10 deployments × 5000 replicas; the scheduler held at 0 replicas until the backlog is created, then started | Pods/s from pod start times: 204 vs 49 (default scheduler) at 2k nodes. Internal sort and scheduling latencies (`scheduling_latency_seconds`, `queue_sorting_latency_seconds`, ...). Throughput, node fairness and e2e test types | https://yunikorn.apache.org/docs/performance/evaluate_perf_function_with_kubemark/, https://yunikorn.apache.org/docs/performance/performance_tutorial/ |
| YuniKorn (kwok) | The same with kwok | 5000 pods at 1 s intervals: 1×5000, 5×1000, 25×200 applications | `count(kube_pod_status_scheduled_time)`, makespan. The API server was the limit (about 131 pods/s) | https://yunikorn.apache.org/docs/performance/evaluate_perf_function_with_kwok |
| Slurm | Fair-share correctness and policy effect | Unit-style checks of Fair Tree (test24.4 links the algorithm into a test program) and `sshare` output. Many `slurmd` per host to emulate a large cluster (`--enable-multiple-slurmd`). The UB Slurm simulator **replays historical job traces** about 100× faster (20 days in 5 hours) to compare parameters | Level FS = shares / usage (above 1 under-served); wait time and makespan of the replayed trace (a parameter change cost 45% in time to finish the same workload) | https://slurm.schedmd.com/fair_tree.html, https://slurm.schedmd.com/faq.html, https://third-party-mirror.googlesource.com/SchedMD/slurm/+/refs/heads/master/testsuite/expect/test24.4.prog.c, https://www.dcs.warwick.ac.uk/pmbs/pmbs17/PMBS17/abstracts/paper12.html |

HTCondor not consulted: nothing above suggested it adds a technique the others lack.

## 3. CI and job dispatchers close to ours

| Project | What it tests | How | Metrics | Source |
| --- | --- | --- | --- | --- |
| GitHub ARC | No published load test found | Listener long-polls GitHub for job messages and scales a runner set | `gha_job_startup_duration_seconds` (waiting for the job to start on a runner), `gha_assigned_jobs`, `gha_running_jobs`, `gha_desired_runners` | https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/deploy-runner-scale-sets |
| GitLab (runners, GitLab.com) | Queue duration as an SLO in production, not a pre-release test | `job_queue_duration_seconds`: job creation to runner assignment | Apdex: shared runners satisfied at **1 s, 90%**; non-shared at **30 s, 95%**. Runner side `gitlab_runner_job_queue_duration_seconds` and machine creation duration, to tell queueing from scale-out | https://runbooks.gitlab.com/ci-orchestration/alerts/CiOrchestrationServiceJobQueueDurationApdexSLOViolation/ |
| Buildkite agent-stack-k8s | No published load test found | Controller with a bounded work queue | Prometheus `/metrics` | https://buildkite.com/docs/agent/v3/agent-stack-k8s/prometheus-metrics |
| Argo Workflows | Controller under 10k workflows | `go run ./test/stress/tool -n 10000` on a dedicated cluster | Judge by the **expected Kubernetes API call pattern per reconciliation** ("anything else might be a problem"), error log rate, pprof profiles; queue depth, queue latency, busy workers | https://argo-workflows.readthedocs.io/en/latest/stress-testing/ |
| Temporal omes | Release validation and standing load | Scenarios over executors. Separate controls for `--max-concurrent` and `--max-iterations-per-second`, `--duration` or `--iterations`, a hard `--timeout`. `throughput_stress` mixes every feature, and its **retry probes** deliberately fail a first attempt that must succeed on the second | Worker CPU and RSS sidecar; a scenario fails only on an error | https://raw.githubusercontent.com/temporalio/omes/main/README.md, https://raw.githubusercontent.com/temporalio/omes/main/docs/running.md, https://raw.githubusercontent.com/temporalio/omes/main/docs/throughput-stress.md |
| Temporal stress (blog) | Correctness under burst and sustained load | "Rabbit": a tree of child workflows (burst). "Reactor": 1M signals to 10k workflows over 10 h (soak). Same workloads meant to run under fault injection | **Conservation check**: the sum of 500 counters must equal the 1M signals sent; scan every tree node for its final state | https://temporal.io/blog/temporal-deep-dive-stress-testing |

## 4. Methodology

| Topic | What the sources say | Use for us | Source |
| --- | --- | --- | --- |
| Open vs closed load | Closed: a new request waits for the last (fixed users). Open: arrivals on a schedule regardless of the system. "For a given load, mean response times are significantly lower in closed systems"; variability and **scheduling policy matter much more in open systems**. A session of 5 or fewer requests behaves open | Multica members file tasks regardless of how busy the pods are, so arrivals are open. A closed driver would hide exactly the queueing and fairness effects we want to see | https://www.usenix.org/legacy/events/nsdi06/tech/full_papers/schroeder/schroeder_html/ |
| Coordinated omission | A closed generator sends less when the system slows, so results understate latency. wrk2 measures from the **intended** send time at a constant rate; HdrHistogram can back-fill missed samples | Measure wait from the task's queued time in Multica (server clock), and log each arrival's intended vs actual creation time. A lagging driver is a failed run, not data | https://grafana.com/docs/k6/latest/using-k6/scenarios/concepts/open-vs-closed/, https://github.com/giltene/wrk2, https://raw.githubusercontent.com/HdrHistogram/HdrHistogram/master/README.md |
| Arrival shapes | Poisson (`poissonLoad`, Locust `poisson`), uniform-random, stepped bursts (`steppedLoad`), stairs of rate levels for capacity tests (Gatling `incrementUsersPerSec`) | Poisson per tenant for steady load, bursts for contention, stairs for the ramp | clusterloader2 types.go above; https://docs.gatling.io/concepts/injection/; https://docs.locust.io/en/stable/writing-a-locustfile.html |
| Queue wait and percentiles | Every project reports a latency distribution against thresholds (p50/p90/p99, or apdex at a threshold) | p50/p95/p99 and max per tenant; with small samples report max and the count, not only p99 | SLOs, agent-sandbox, GitLab above |
| Fairness metrics | Jain's index J = (Σxᵢ)² / (n·Σxᵢ²), between 1/n and 1, independent of scale, on allocations normalised by each one's fair amount. Max-min / water-filling defines the fair amount. Slurm uses shares / usage; Kueue decays usage with a half-life | J summarises but hides who loses. Gate on the worst tenant's deviation from its entitlement; report J | https://www.cse.wustl.edu/~jain/papers/fairness.htm (Jain, Chiu, Hawe, DEC TR-301, 1984); Slurm and Kueue above |
| Share over time windows | Kueue's decay and entry penalty, Volcano's cumulative curves: fairness is judged over a window, not at one instant | Sample shares every second; judge windows after convergence; plot cumulative served per tenant | Kueue, Volcano above |
| Little's law | L = λW for any stable system, as a theorem on sample paths | Cross-check every run: mean queued tasks ≈ arrival rate × mean wait, and mean running ≈ throughput × mean task time. A mismatch means the measurement is wrong | https://people.cs.umass.edu/~emery/classes/cmpsci691st/readings/OS/Littles-Law-50-Years-Later.pdf (Little, Operations Research 59(3), 2011) |
| Finding the knee | "Test until failure and beyond"; gradual and sudden increases behave differently, so test both; check recovery without humans and how far load must drop to recover. Thresholds from history, with a margin | Stairs and a burst; a recovery step at the end | https://sre.google/sre-book/addressing-cascading-failures/; scheduler_perf above |
| Soak | Reactor: constant rate for 10 h, conservation checked at the end | Hours at 70-80% of the knee | Temporal blog above |
| Faults during load | Jepsen: generators drive concurrent clients while a nemesis injects faults; every operation's start and end goes to a history; a checker judges the history afterwards | Kill the leader, fail Postgres over, restart Multica during load; check the history (every task ended exactly once) | https://raw.githubusercontent.com/jepsen-io/jepsen/main/README.md |

## 5. Tools to drive and report

| Tool | Model | Fit for us | Source |
| --- | --- | --- | --- |
| k6 | Open (`constant-arrival-rate`, `ramping-arrival-rate` with stages) and closed (`constant-vus`) | Could create Multica issues at a scheduled rate. Its HTTP latencies measure Multica, not the manager | https://grafana.com/docs/k6/latest/using-k6/scenarios/executors/ramping-arrival-rate/ |
| Gatling | `injectOpen` / `injectClosed`, stairs | Same as k6; JVM | https://docs.gatling.io/concepts/injection/ |
| Locust | Users with `wait_time`, including `constant_throughput` and `poisson` | Python; closed by default | https://docs.locust.io/en/stable/writing-a-locustfile.html |
| Custom driver | What Kueue, Argo, Temporal and clusterloader2 do: generator from a config, then a checker | Our choice: arrivals are issues and comments in Multica, the measurements come from the manager and Multica | above |
| HdrHistogram | Fixed-precision histogram, constant memory, coordinated-omission back-fill | Overkill for thousands of tasks; exact percentiles suffice. Useful once `/metrics` histograms exist | above |
| Timelines | Volcano's cumulative curves; scheduler_perf `.dat` and gnuplot | Per tenant: arrived, claimed, ended over time; occupancy vs entitlement over time | above |

## 6. Guarantees, lending and reclaim (verified 2026-12-07)

Read on 2026-12-07 for `.scratch/v0.2.0-sandbox-service/guarantee-lending.md`. Quotes are the docs' words.

| System | The guaranteed amount | Others use its idle part | How it comes back | Default | Source |
| --- | --- | --- | --- | --- | --- |
| Kueue | `nominalQuota` of a ClusterQueue. Queues in one cohort "can borrow unused quota from each other" | `lendingLimit`: "the maximum amount of unused quota ... this ClusterQueue can lend". The queue "reserves for its exclusive use ... nominalQuota - lendingLimit". `borrowingLimit` caps what a queue borrows | `reclaimWithinCohort`: `Never` (default), "do not preempt Workloads in the cohort"; `LowerPriority`; `Any`. Only those two preempt a borrower | `lendingLimit` null: "all the nominalQuota can be borrowed". `borrowingLimit` null: no limit. Reclaim: `Never` | https://kueue.sigs.k8s.io/docs/concepts/cluster_queue/, https://kueue.sigs.k8s.io/docs/reference/kueue.v1beta2/ |
| YARN Capacity Scheduler | `capacity`: a queue's "minimum capacity" | Elasticity: "Free resources can be allocated to any queue beyond its capacity", up to `maximum-capacity`, which "limits the elasticity" | As containers on them finish, resources go to queues below capacity. Preemption (`ProportionalCapacityPreemptionPolicy`) needs `yarn.resourcemanager.scheduler.monitor.enable`; per queue `disable_preemption` | Monitor (so preemption) `false`: lend everything, take back as tasks end | https://hadoop.apache.org/docs/stable/hadoop-yarn/hadoop-yarn-site/CapacityScheduler.html |
| YuniKorn | Queue `guaranteed`: "used in calculating the share of the queue and during allocation"; `max` is a hard limit | Yes, up to `max` | Preemption, "to get the usage of a queue to at least its guaranteed resource capacity". "A task cannot be preempted unless its queue is over its guaranteed capacity". A queue waits `preemption.delay` first. Per queue `preemption.policy` `default`, `fence` or `disabled` | Partition `preemption.enabled` true; `preemption.delay` 30s | https://yunikorn.apache.org/docs/user_guide/queue_config/, https://yunikorn.apache.org/docs/design/preemption/ |
| Volcano | Queue `guarantee`: "the resources reserved for all PodGroups in this queue" (the reclaim docs never take it back; inferred). With the capacity plugin, `deserved`: "the expected resource amount" | Yes: a queue may use more than its deserved amount, up to `capability` | The `reclaim` action takes resources from "other reclaimable queues" for a queue that "is not overused" (evicts). `reclaimable` per queue | `reclaimable` true | https://volcano.sh/en/docs/queue/, https://volcano.sh/en/docs/actions/ |
| Slurm | No guaranteed share. Fair share is a priority factor: it "influences the order in which a user's queued jobs are scheduled to run" | Not applicable (QOS limits cap use) | Only by preemption (`PreemptType` `preempt/partition_prio` or `preempt/qos`; `PreemptMode` `CANCEL`, `REQUEUE`, `SUSPEND`, `GANG`) | `preempt/none` and `OFF`: "Job preemption is disabled (default)" | https://slurm.schedmd.com/preempt.html, https://slurm.schedmd.com/priority_multifactor.html |

Corrections to what the operator was told:

- **"Kueue's reclaim can be set to wait instead of preempt."** Right in effect, wrong in framing. `reclaimWithinCohort: Never` is the default, not an option to opt into, and the docs describe it only as "do not preempt Workloads in the cohort". They name no wait mode. The wait follows because a workload is admitted only into free quota, so the lender's workload stays pending until a borrower finishes (inferred from the admission rules, not stated in the docs).
- **"A setting like Kueue's `lendingLimit`, defaulting to lend nothing."** Kueue's default is the opposite: a null `lendingLimit` lends the whole `nominalQuota`. YARN's default also lends everything (elasticity, preemption off). Our `lending_limit` keeps Kueue's name and meaning but defaults to 0, to keep v0.1.0's behaviour. The docs must say so where they define it.
- **No preemption is the common default, not an exception.** YARN (monitor off), Kueue (`Never`) and Slurm (`preempt/none`) do not preempt unless configured. YuniKorn preempts by default, after a 30 s delay, and never below a queue's guarantee. Volcano reclaims by default (`reclaimable` true) but never touches a queue's `guarantee`.
- Kueue's `borrowingLimit` has no counterpart in our design: the workspace quota already caps what a borrower occupies.

## Recommended design for the manager

### Shared harness

- **Driver**: a seeded, open-loop generator from a scenario file (tenants with guarantee, weight, quota, hold; per tenant an arrival process: Poisson λ, bursts of N every T, or a replayed trace; share of follow-ups on the same issue). It extends what `deploy/devpods/run.sh` does. It logs each arrival's intended and actual time. Later, replay the company's arrivals from `metrics.sh` 08-arrivals.csv, as the Slurm simulator replays traces.
- **Task duration** is the simulator's: fixed for share scenarios (the oracle stays simple), lognormal for the ramp.
- **Sampler**: poll `/v1/inventory` every second (per workspace `occupied_pods`, `target_pods`, `queued`; pods by phase), and keep the audit log and `/v1/leases`. After the run, read Multica's task timestamps (`metrics.sh` 02) for queued → started.
- **Oracle**: an entitlement computed independently of `internal/policy` (weighted water-filling with guarantees reserved and scaled when oversubscribed, caps by quota, among backlogged tenants only, in whole pods). Comparing against the manager's own `target_pods` alone would be a tautology; also report where `target_pods` and the oracle disagree.
- **Checker**, Jepsen-style, on the recorded history: invariants first, then shares, then waits.
- **devpods needs the real store** (a `-database` flag using `internal/store`) for the Postgres writes to count, and two devpods processes for leader kills. Until then those parts run only on kind.

### (a) Scheduling correctness under contention

Budget saturated throughout (offered load at least 1.5× what the pods can run). Holds off (`hold_timeout: 0`) except in S6, so occupancy equals running tasks. Each scenario on 3 seeds; report the spread.

| # | Profile | Expectation |
| --- | --- | --- |
| S1 | 4 tenants, weight 1, Poisson, all backlogged | Each near B/4 |
| S2 | Weights 1:1:2:4 | Pods beyond guarantees in proportion to weight |
| S3 | Tenant G with guarantee 3, idle for 10 min, then a burst of 10 | G's 3 pods never go to others; on the burst G runs 3 within a tick plus pod start |
| S4 | Tenant Q with quota 2 and a backlog of 100 | Q never above 2; the rest of the budget used by others (work-conserving) |
| S5 | Elephant: 200 tasks at t=0; 6 mice with Poisson trickles | Mice reach their share; their max wait bounded (below) |
| S6 | Holds on, follow-ups on the same issue, budget full | Hold hits while under share; evictions from the tenant furthest over share, never inside a guarantee |
| S7 | Equal shares, staggered arrivals | Ties go to the longest-waiting task |
| S8 | Priorities mixed within and across tenants | Priority orders only within a tenant |

Pass criteria and their justification:

- **Invariants, zero tolerance**: quota never exceeded; a guarantee never taken by another tenant; budget never exceeded; no running task stopped to rebalance; every arrival ends exactly once (count arrivals vs ended leases vs Multica terminal states, as Temporal sums its counters).
- **Share**: after a convergence window, |occupied − entitled| ≤ 1 pod for every backlogged tenant in at least 95% of 1-second samples, and the window mean within 0.5 pod. Why ±1: pods are whole, so B/n is generally fractional (10 pods over 3 tenants cannot split evenly) and one pod is the irreducible error. Why 95% and not 100%: nothing is preempted, so a tenant gives pods back only as tasks end, and a tick claims one task, so short excursions are correct behaviour.
- **Convergence window**: the longest task duration + pod start p99 + n ticks for n pods to refill. A tenant still off after it is a failure.
- **Jain's index** on occupied/entitled per backlogged tenant, reported, not gated. One pod off with 4 tenants at 2.5 each (3, 3, 2, 2) gives J ≈ 0.96, so ≥ 0.95 is the ±1-pod rule in another form.
- **Starvation bound**: a backlogged tenant under its entitlement gets its next claim within the time to the next pod release (at most the longest task, or a hold eviction) + 2 ticks + pod start p99. Gate on the max, not a percentile.
- **Wait per tenant**: p50/p95/p99/max of queued → claimed (manager) and queued → started (Multica), with counts. Mice in S5 should wait about as they would without the elephant, plus at most one task duration.

### (b) The stress ramp

Before running, write the expected ceiling (Explain the Number): sustainable claims/s = min(1 / max(tick interval, tick duration), B / mean task time). Tick duration ≈ workspaces × kinds × runtimes × Multica GET latency, since the reads are sequential (inferred). With 100 simulated pods and 30-second tasks the pods allow 3.3/s, so the 1 claim/s tick should be the knee. Each ramp moves one dimension:

| Ramp | Steps | Expected knee |
| --- | --- | --- |
| R1 arrival rate | Poisson total 0.1, 0.2, 0.4, 0.6, 0.8, 1.0, 1.2, 1.5 tasks/s; each step 10 min (≥ 10 task durations) | About 1/s (one claim per tick) |
| R2 tenants | 4, 8, 16, 32, 64 workspaces at a fixed 0.5 tasks/s | Where tick duration passes 1 s |
| R3 pods | Budget 10, 25, 50, 100, 200 at a rate below the knee | Tick cost of the policy and record writes per pod |
| R4 burst | N = B/2, B, 2B at once (rollout plan) | Drain time ≈ N seconds; then a recovery step at low rate |

What to watch: tick duration (needs a timer around `DispatchOnce`; issue 08's metrics would carry it), claims/s, Multica latency per call (pending, claim) and errors or 429s, store write latency, queued tasks per tenant, wait p50/p95/p99, pods by phase, the manager's CPU, RSS, goroutines and GC; Multica's and Postgres's CPU.

Calling the knee: the first step where any of these holds; the step before it is the sustainable rate.

1. Completed rate stays below 95% of offered.
2. Queued tasks rise steadily through the second half of the step (no steady state).
3. p95 wait exceeds 2× its value at the lowest step.

Every step must also pass Little's law (queued ≈ λ × mean wait, within 10%) or its data is discarded. Then:

- **Soak**: 2-4 h at 70-80% of the knee with holds and follow-ups on. Watch RSS, goroutines, record table size, and the conservation check at the end.
- **Faults during load**: at 50-70% of the knee, kill the leader outright (`kill -9`, `--force` delete), stop it gracefully, fail Postgres over, restart Multica. Pass: every task ends exactly once. Gap ≤ the 15 s lease (kill) or about 1 s (stop). The backlog λ·gap drains at (1/s − λ) to the pre-fault wait within a computed time.

### Where each run belongs

| Shows | devpods (no Kubernetes) | kind on one workstation | Company cluster |
| --- | --- | --- | --- |
| Policy correctness, (a) | Yes, cheapest; fast pods let scenarios run in minutes | Yes, slower | Not needed |
| Dispatch-rate knee, R1 | Yes | Yes | Confirm once |
| Tenant scaling, R2 | Shape only: local Multica latency is lower than the company's | Same | The real Multica latency, rate limits and DB size decide the real knee |
| Postgres writes, R3 | Only with the real store added | Yes, local Postgres | Real Postgres, network and failover |
| Leader failover under load | Only with two devpods processes on the real store | Yes (`e2e.sh failover` exists) | Yes |
| Pod start, image pull, Istio sidecar, API throttling, quota, node pressure | No | Partly: no pull from a registry, one node, no mesh | Only here |
| Absolute numbers | No: the workstation shares CPU between Multica, Postgres, kind and the manager | No, same | Yes, baseline first |

kind and devpods show behaviour and shape (which knee, which invariant breaks). Thresholds for production come from the company runs, set from history with a margin as scheduler_perf does.

## Three practices most worth copying

1. **Open-loop, seeded arrivals measured from the server's queued time** (Schroeder et al.; wrk2; k6). Fairness and queueing only show under open load, and the measurement must not depend on the driver keeping up.
2. **A history plus an independent checker** (Jepsen, Temporal's counter sum, Kueue's rangespec). Record every arrival, claim and end, then check invariants, conservation and shares against an oracle that does not reuse `internal/policy`.
3. **Cumulative curves and stairs to find the knee, with Little's law as a sanity check** (Volcano, Gatling stairs, clusterloader2 `steppedLoad`). One plot per tenant of arrived, claimed and ended shows backlog, throughput and unfairness at once.
