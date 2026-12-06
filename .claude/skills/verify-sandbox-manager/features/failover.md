# Failover

The manager runs as two replicas that elect one leader in its database. Only the leader talks to Multica, runs the pods, serves them and is Ready; the follower answers 503. Killing the leader outright with a task running costs a gap bounded by the 15-second lease: the follower takes over, the task completes and reaches Multica once. Stopping the leader (SIGTERM) hands over within a second. Every write of the dispatch record is fenced by the leader's term, so a deposed leader writes nothing.

## Sub-features

- `election` one leader at a time, renewal, release, a replica back under its name taking over at once (store tests against Postgres).
- `fencing` a deposed leader's write writes nothing; an acquisition waits for a write in flight (store tests); a fenced write deposes the core (core tests with fakes).
- `state machine` a follower serves nothing; Ready only once taken over; stops on its own clock before the TTL; SIGTERM flushes then releases (`internal/manager/leader_test.go`).
- `failover` the leader killed with a task running, the gap measured against one replica's restart.
- `rolling restart` each replica stopped and started in turn with tasks queued.
- `one leader` the leaderships in both replicas' logs never overlap.

## How to get to it (user POV)

- An operator deletes the leader's pod, its node goes away, or a rollout replaces the replicas while members' tasks run or wait; members see their tasks complete, after a pause of up to about 15 seconds.

## Driving it with e2e.sh

Preconditions: `doctor.sh` is ready, and ports 8801 to 8804 are free beside 8796 and 8797.

- **Go.** `../scripts/go-checks.sh` runs the store's election and fencing tests against Postgres.
- **Live.** `../scripts/e2e.sh failover` (about 4 minutes; with `E2E_SANDBOX_SERVICE_URL` and `E2E_SANDBOX_SERVICE_KEY_FILE` against the sandbox service). `run.log` shows `PASS: baseline: ...`, `PASS: failover: ... the follower was Ready <gap> s later (baseline <b> s, target 20 s) ...`, `PASS: rolling restart: ...` and `PASS: one leader: ...`.
- **Side effects.** `state/manager-a.log` and `state/manager-b.log` hold each replica's runs; `state/leaderships` lists every leadership and claim; `state/service-proxy.log` shows which replica was Ready when.

## Gotchas

- The replicas run on this host behind `deploy/fake/service-proxy`, a stand-in for the Service and the readiness probes; the in-cluster Service and a kubelet restart are not exercised.
- Two replicas on one host need distinct `SANDBOX_MANAGER_REPLICA` names: under the same name, each start takes the leadership from the other.
- The gap after a kill depends on when the leader last renewed: between 13 and 17 seconds.
