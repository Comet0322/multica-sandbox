# Changelog

All notable changes to the manager. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html): before 1.0.0 a
minor version may change the configuration, the database or the deployment,
and says so here.

Every version lists what it is built from, what deploying it takes, and what
it was checked with:

- **Pins**: the Multica fork commit the pod image's daemon is built from
  (`security/v0.11.0` of the company fork, the `multica` build context of
  `deploy/Dockerfile.pod`) and the Go version (`go.mod` and the Dockerfiles).
- **Migration**: whether the migrations under `internal/store/migrations`
  change. The manager applies them itself at start; a version with a
  migration cannot be rolled back by redeploying the older image alone.
- **Compatibility**: the Multica server version the manager serves and the
  sandbox service versions it was tested with.
- **Deploying**: what an operator changes to roll it out.

Versions before v0.1.0: v0.0.1 only, tagged afterwards (see below).

Images are tagged with the version: `multica-sandbox-manager:vX.Y.Z` and
`multica-sandbox-pod:vX.Y.Z` (docs/DEPLOYMENT.md, "The images").
`sandbox-manager -version` prints the version and commit of the binary.

## [Unreleased]

## [v0.2.0] - 2026-12-06

The whole path Multica, manager, sandbox service and pod tested end to end,
with what Multica binds to an agent; a locked sandbox behind the sandbox
gateway (`gateway/`, versioned on its own, `gateway/v0.1.0`), with real
agent CLIs; and two fixes of the remote and restart paths.

### Fixed

- **With the sandbox service, a task handed again after a restart could run
  more than once.** The remote client did not ask for one daemon task slot
  per pod (`MULTICA_DAEMON_MAX_CONCURRENT_TASKS=1`, which the manager's own
  pods always had), so a daemon with free slots claimed the re-handed task
  several times at once. v0.1.0 with `SANDBOX_SERVICE_URL` is affected; its
  scenarios passed by chance.
- **A task placed on a pod before a restart could fail with "runtime went
  offline before the run started".** Until a pod registers again, the
  restarted manager answers its heartbeat with "runtime not found"; the
  daemon drops that runtime and claims at once for the ones left, and the
  manager handed it the task of the dropped runtime anyway. A claim now gets
  a task only when it names the task's runtime, as from Multica; the pod gets
  the task once its daemon has registered again. This made the
  `restart before start` scenario fail now and then, in both modes.

### Added

- The `skills-and-mcp` scenario: a skill and an MCP server bound to an agent
  in Multica reach the agent in the pod and work there, in both modes.
- The `locked` scenario (`deploy/k8s/e2e/locked.sh`, against the sandbox
  service's runtime `multica-locked`): a task in a sandbox that reaches only
  the manager, the sandbox gateway, squid and DNS gets the LLM with its
  member's LiteLLM key, clones and pushes its project's repository under
  `agent/`, opens a merge request and reads its CI through the gateway's
  MCP; the internet, other registries, `main` and git for an issue in no
  project are refused. `deploy/locked/` deploys the gateway, LiteLLM and
  squid in kind; the fake agent gains `SANDBOX_FAKE_LOCKED`. The manager is
  unchanged: it runs with `SANDBOX_SERVICE_RUNTIME=multica-locked`.
- Real agent CLIs in a locked sandbox. The pod image carries what hands the
  task token to them, for a locked runtime's template to name: opencode's
  `opencode-gateway.json` (`OPENCODE_CONFIG`), Claude Code's wrapper
  `claude-gateway` (`MULTICA_CLAUDE_PATH`) and the git credential helper
  `multica-task`, which also serves the daemon's clone behind `multica repo
  checkout` (`deploy/locked/README.md`, "The agent's credential"). The
  `locked` scenario runs opencode and Claude Code against LiteLLM's mock
  model on the image `multica-sandbox-pod:kube-fake-agents`
  (`pod-image.sh fake-agents`).

### Pins

- Multica fork: `738d38669` (`security/v0.11.0`), unchanged.
- Go: `go 1.26.10`, toolchain `go1.27.4`, unchanged.
- The locked scenario's test pieces: GitLab CE `19.5.8-ce.0` and runner
  `v19.5.2` (`deploy/gitlab/`), LiteLLM `v1.110.2`
  (`ghcr.io/berriai/litellm-database`), squid `ubuntu/squid:6.13-25.04_beta`
  (`deploy/locked/`); Claude Code `2.1.330` in the image
  `multica-sandbox-pod:kube-fake-agents`.

### Migration

- None: `internal/store/migrations` is unchanged from v0.1.0.

### Compatibility

- Multica v0.11.0 backend.
- sandbox service **v0.3.0**: smoke, scenarios and skills-and-mcp pass
  against it. The `locked` scenario needs its runtime `multica-locked`,
  carried as `deploy/locked/sandbox-service.patch` against v0.3.0.
- sandbox gateway `gateway/v0.1.0`.

### Deploying

- From v0.1.0: redeploy both images. With `SANDBOX_SERVICE_URL`, take this
  version for the task-slot fix.
- A locked runtime is opt-in: its template names the image's gateway
  wiring (`deploy/locked/README.md`, "The agent's credential").

## [v0.1.0] - 2026-12-06

The first release cut as one (v0.0.1 was tagged afterwards): the manager as it runs today, in the pod
stack up to taking pods from the sandbox service.

### Added

- The manager: the Multica runtimes of every workspace of a bot account, a
  pool and a clean one each (docs/DEPLOYMENT.md, "Runtime kinds"). Tasks run
  one at a time on pods it creates through the Kubernetes API, each pod
  running the stock Multica daemon with one task slot. Fair sharing, a pod
  budget (`SANDBOX_MAX_PODS`), warm pods, drains and lease reconciliation
  (docs/ARCHITECTURE.md).
- Pod failures classified; when pods cannot start the manager stops claiming
  and reports the pods as broken (`SANDBOX_POD_START_FAILURES`); pods owned
  by a Deployment for Argo CD and cleanup (docs/DEPLOYMENT.md, "Pods and their
  failures", "Pod owner and Argo CD").
- Multica v0.11.0 compatibility: the manager answers the pods' environment
  reports itself and refuses a wake socket handshake that carries an Origin.
  The model picker is answered from `SANDBOX_MODELS`.
- The dispatch record in Postgres (`SANDBOX_DATABASE_URL`, payloads encrypted
  with `SANDBOX_PAYLOAD_KEY_FILE`): a restarted manager knows every task it
  dispatched and its pods; tasks are no longer recovered upstream.
- Pods from the sandbox service (`SANDBOX_SERVICE_URL`,
  `SANDBOX_SERVICE_KEY`, `SANDBOX_SERVICE_RUNTIME`, `SANDBOX_SERVICE_INSTANCE`)
  as an alternative to creating them from `SANDBOX_POD_TEMPLATE`. The two
  modes are exclusive.
- The pod image `multica-sandbox-pod` (`deploy/Dockerfile.pod`, targets
  `agents` and `fake`) and the manager image `multica-sandbox-manager`
  (`deploy/Dockerfile.manager`).
- End-to-end scenarios on real pods in kind, in both modes
  (`.claude/skills/verify-sandbox-manager`, `deploy/k8s/e2e`).
- This changelog, `docs/RELEASE.md`, and `sandbox-manager -version`.

### Pins

- Multica fork: `738d38669` (`security/v0.11.0`, Multica v0.11.0 with the
  company's hardening), the daemon the pod image is built from.
- Go: `go 1.26.10`, toolchain `go1.27.4`; images built with
  `golang:1.27.4-alpine`.

### Migration

- `internal/store/migrations`: **00001** (`dispatch_record`: the pods and
  tasks tables), applied at start under an advisory lock. The manager needs
  its own Postgres database and a role that owns it.

### Compatibility

- Multica v0.11.0 backend, and no migration newer than it.
- sandbox service **v0.3.0**, with `SANDBOX_SERVICE_URL`: smoke and
  scenarios pass against it in kind (evidence
  `/tmp/verify-sandbox-manager/20261205T161809Z-smoke` and
  `20261205T162123Z-scenarios`, run on `0e14cfc` with the harness change
  committed since as `2319d50`). Other versions of the service are untested.

### Deploying

- First deployment: docs/DEPLOYMENT.md, "One namespace: Multica, the manager
  and its pods"; the manager runs as one replica with strategy `Recreate`.
- Build both images from the tag with the same tag (docs/RELEASE.md, step 5).

## [v0.0.1] - 2026-11-16

Tagged after the fact (2026-12-06) on `733d37f`, the head of `main` before
the stack that became v0.1.0, so the first design has a name. The manager
and the pods' sandbox service were one program, with no database and no
high availability.

### What it was

- One process: the manager claims Multica tasks as the one daemon Multica
  sees, and its in-process sandbox service (`internal/sandbox`) creates the
  pods through the Kubernetes API from a pod template (ADR 0009), watches
  them and deletes them. One task per pod; pool and clean runtimes; fair
  sharing, a pod budget, warm pods and idle lifetime in the policy.
- No database: a restarted manager rebuilt its state from the pods
  themselves.
- One replica (`replicas: 1`, `Recreate`): no failover.
- Multica **v0.6.4**, the daemon protocol pinned to it.
- Pod image `multica-sandbox-pool` (`deploy/Dockerfile.pool`); manager image
  `multica-sandbox-manager`; a simulated pod side `devpool` for development.
- Earlier designs (inside the Multica repository, with per-task LiteLLM keys,
  a git/MCP gateway in the manager, GitOps pods and a supervisor) are not in
  this repository's history (ADR 0002, 0005, 0006).

### Pins

- Multica `v0.6.4`; Go `go 1.26.10`, images built with
  `golang:1.27.3-alpine`.

### Upgrading to v0.1.0

- Multica: the backend must be **v0.11.0** (the company fork
  `security/v0.11.0`); v0.6.4 is no longer supported.
- A Postgres database for the dispatch record: `SANDBOX_DATABASE_URL` and
  `SANDBOX_PAYLOAD_KEY_FILE` (new, required). Migrations run at start.
- The pod image is now `multica-sandbox-pod` (`deploy/Dockerfile.pod`),
  built from the Multica fork; rebuild it and point the pod template at it.
- New optional settings: `SANDBOX_POD_OWNER`, `SANDBOX_POD_START_FAILURES`,
  `SANDBOX_MODELS`, and the sandbox service client (`SANDBOX_SERVICE_URL`,
  `SANDBOX_SERVICE_KEY`, `SANDBOX_SERVICE_RUNTIME`,
  `SANDBOX_SERVICE_INSTANCE`). No setting was removed. docs/DEPLOYMENT.md
  has each.
- Still one replica with `Recreate`.

[Unreleased]: https://github.com/Comet0322/multica-sandbox/compare/v0.2.0...HEAD
[v0.2.0]: https://github.com/Comet0322/multica-sandbox/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/Comet0322/multica-sandbox/compare/v0.0.1...v0.1.0
[v0.0.1]: https://github.com/Comet0322/multica-sandbox/releases/tag/v0.0.1
