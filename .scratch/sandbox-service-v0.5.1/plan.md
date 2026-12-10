# The manager on sandbox service v0.5.1 (manager v0.4.0)

Status: ready-for-agent. Branch `sandbox-service-v0.5.1`, off `main` (v0.3.0).

## Why

The sandbox service v0.5.1 moves every snapshot byte itself, through execd:
a sandbox pod no longer reaches the object store. Until now the manager's
locked runtime (`multica-locked`, `multica-company`) kept no `snapshot`,
because its namespace has no egress to the object store; the service then
refuses its pauses (409 `keeps no snapshot`, `internal/api/api.go:785` at
v0.5.1) and the manager loses every held locked pod: the key's next task
starts with no files. With v0.5.1 the locked runtime can keep a snapshot,
and its holds become paused sandboxes as ADR 0011 intends.

v0.5.0 alone is not enough: its restore still fetches a presigned URL from
the pod. Target **v0.5.1**.

## What the manager does not need

- The create body (`internal/sandbox/remote.go`, `create`) sends only
  `extensions.runtime`, `env` and `metadata`: v0.4.0's strict
  `entrypoint`, `resourceLimits` and `image` checks do not touch it.
  `networkPolicy` and `image_override` are not used: the locked runtime
  has no internet by design, and `deploy/strict` refuses `networkPolicy`.
- The pod states stay as they are. `Running` with `PAUSE_FAILED` after a
  pause stays a loss: in workload mode every process is stopped, so a
  failed snapshot is a lasting cause (size), and a retry would stop and tar
  again while holding room. `Paused` with `RESTORE_FAILED` after a resume
  stays a loss: the service already tried three times.

## Work

1. **The dev patch on v0.5.1.** `deploy/locked/sandbox-service.patch`
   against the sandbox-service tag `v0.5.1` (it no longer applies:
   `deploy/dev/up.sh`, `.gitignore`). v0.5.1's `render.sh` refuses
   `OBJECT_STORE_*`; its dev config sets `egress_proxy`, so the locked
   runtimes need a `no_proxy` for the hosts they reach outside `.svc`
   (the e2e manager on the kind network's gateway, `172.16.0.0/12`, as
   v0.5.1's own `multica` runtime), or the namespace is rendered with
   `EGRESS_PROXY=none`. Prefer `EGRESS_PROXY=none` for `sbx-locked`, as
   `deploy/strict` does: the locked pods get no proxy env at all.
   Keep DNS (`DNS_EGRESS` on): the pod templates reach services by name.
2. **Snapshot for the locked runtimes**, in the patch and in
   `deploy/company/sandbox-service/config.yaml`: the daemon's home,
   `workspaces`, `.claude`, `.cache`, `.config`, never `.multica` (ADR
   0011, as `multica` in v0.5.1's dev config). Remove the "No snapshot"
   comments. The company files follow `deploy/strict` (no egress proxy).
3. **A locked hold keeps its files**: a check in `deploy/k8s/e2e/locked.sh`
   (see Acceptance 1).
4. **The resume deadline.** A resume is lost after
   `SANDBOX_POD_START_TIMEOUT` (default 1m, meant for a warm pod), counted
   from the resume call (`followLocked`, `PodResuming`). In v0.5.1 a resume
   is a new pod whose restore container receives the whole snapshot
   streamed by the service, up to three attempts of the runtime's
   `start_timeout` each. Measure first (Acceptance 2); change only if the
   measurement shows the deadline can cut a resume the service would
   complete. The change then is to drop the manager's own resume deadline:
   the service ends every resume in `Running` (new generation), `Paused`
   with a reason, or `Failed`, which the manager already follows.
5. **Docs and version.** `CHANGELOG.md` `[Unreleased]` (to become v0.4.0):
   Compatibility sandbox service v0.5.1; Deploying: the runtime's
   `snapshot`, namespaces rendered again (`EGRESS_PROXY=none`, no
   `OBJECT_STORE_*`), the service's own rollout is `Recreate`; no
   migration. `deploy/locked/README.md`, `deploy/company/README.md`,
   `docs/DEPLOYMENT.md`: v0.3.0 becomes v0.5.1 where it names the service.

## Acceptance

Every item's proof is its `PASS:` lines, exit code and evidence path, from
a run at the commit handed over, against sandbox service v0.5.1 on kind.

1. **A locked hold keeps its files.** `e2e.sh locked`, new check: a key's
   first task writes a file; when its hold pauses, the sandbox is `Paused`
   in the service; the key's next task is resumed on that sandbox and reads
   the file. In the same run, a locked pod cannot open a connection to the
   object store (the real NetworkPolicy, not the config).
   `e2e.sh company` passes, and `deploy/company/check-namespaced.sh`.
2. **A resume is not cut short by the manager.** Measured on kind: the time
   of a resume with a snapshot near `max_size`, and where it goes
   (streaming, sha256, unpacking). If the manager's deadline changes, Go
   tests in `internal/sandbox` with a fake service: a sandbox listed
   `Resuming` past `SANDBOX_POD_START_TIMEOUT` stays `resuming`, then
   `held` once listed `Running` with a new generation; `Paused` with
   `RESTORE_FAILED`, or `Failed`, makes it `lost`.
3. **Nothing regresses.** `go-checks.sh`; `e2e.sh scenarios` (including
   `pause-resume`, `paused-restart`, `resume-fallback`, `linger`,
   `budget`); `e2e.sh failover`; `e2e.sh load contention`. The patch
   applies to the tag: `git apply --check` on a checkout of `v0.5.1`.
   `leftovers` clean after every run.
4. **Handover.** The `security-scan` skill with its findings triaged;
   `/code-review` of the branch against `main`; the CHANGELOG and docs of
   Work 5.
