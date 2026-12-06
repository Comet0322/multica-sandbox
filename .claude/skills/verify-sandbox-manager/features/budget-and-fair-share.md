# Budget and fair sharing

The manager never runs more pods than its budget (`SANDBOX_MAX_PODS`). Held pods are paused and take no room. Idle pods run and count; one is deleted when queued work needs its room. A running pod is never deleted for the budget: a budget full of running tasks waits for one to end. Departments (Multica workspaces) share the pods by guarantee and weight, set per workspace slug in the overrides file and reloaded on `SIGHUP`.

## Sub-features

- `budget-paused` with the budget full of paused sandboxes, new tasks of both departments run and no paused sandbox is deleted (sandbox service only).
- `fair-share-load` under sustained load across workspaces, the queue drains and each workspace's pods follow its guarantee and weight (simulated pods).

## How to get to it (user POV)

- Members of several departments queue more tasks than the budget allows; the operator sets guarantees and weights in the overrides file and watches the dispatch page.

## Driving it with e2e.sh

Preconditions:

- `doctor.sh` is ready.

- **Paused pods take no room.** Run `../scripts/e2e.sh scenarios` against the sandbox service (`deploy/k8s/e2e/README.md`). `run.log` shows `PASS: budget: with … and … paused, b2 ran on … and a2 on … within a budget of 2; no paused sandbox was deleted`. With pod templates the scenario is skipped: nothing is held there.
- **Fair share under load.** Run `deploy/devpods/run.sh` (no Kubernetes pods; simulated pods report tasks completed after a random while) and open `http://127.0.0.1:8791/dispatch`. Workspaces `devpods-acme` (weight 2), `devpods-beta` (guarantee 1) and `devpods-gamma` (guarantee 2) show their pods against their targets. Stop it with Ctrl-C, or `kill` the PID you started it with; its cleanup stops `sandbox-devpods`.

## Gotchas

- `deploy/devpods/run.sh` keeps opening issues until stopped, and its workspaces and agents stay in Multica (it reuses them on the next run). Its state is `${TMPDIR:-/tmp}/devpods-state`.
- The dispatch rate is about one task a second; a burst takes that long to fill pods (docs/DEPLOYMENT.md, "Known limits").
