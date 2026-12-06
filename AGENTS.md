# Sandbox Manager Instructions

This repository is our sandbox manager: the program that runs Multica tasks one at a time on pods, which it creates itself through the Kubernetes API or takes from the sandbox service (`../sandbox-service`, its own repository, with `SANDBOX_SERVICE_URL`). It also holds the sandbox gateway (`gateway/`, its own Go module), which gives a task in a locked sandbox its member's LLM key and git by project. Multica itself is a separate checkout next to it (`../multica`, on the company fork's branch `security/v0.11.0`), used only to build the stock daemon into the pod image; do not change it for the manager's sake.

## Where the work stands

The work is a linear stack of branches on `main`, merged bottom first. New work branches from the top. `main` is v0.0.1, tagged afterwards: the version the company runs (with its own Multica v0.11.0 patch). The stack is unreleased; it becomes v0.1.0, the first version taken into the company, once it has HA and the company's deployment (`CHANGELOG.md`, `gateway/CHANGELOG.md`, cut with `docs/RELEASE.md`). Local branches not listed here are merged into the stack or stale.

| Branch | Holds |
| --- | --- |
| `pod-failure-handling` | Pod failures classified, the broken state, the pods' owner Deployment; ADRs and `.scratch/` in git |
| `multica-v0.11-compat` | Multica v0.11.0 only: environment reports answered, a wake socket with an Origin refused |
| `models-from-env` | The model picker answered from `SANDBOX_MODELS` |
| `rename-pod-image` | `deploy/Dockerfile.pod`, the image `multica-sandbox-pod`; simulated pods named devpods |
| `two-services-ha-step1` | The dispatch record in Postgres (`internal/store`), one daemon task slot per pod |
| `sandbox-service-client` | Pods from the sandbox service (`internal/sandbox/remote.go`) |
| `e2e-remote-scenarios` | The scenarios against the sandbox service |
| `versions` | `CHANGELOG.md`, `docs/RELEASE.md`, `-version` |
| `verify-in-worktrees` | The verify skill from a git worktree (`deploy/k8s/dev/state-dir.sh`) |
| `gateway-core-stack` | The gateway: task token to task, member and project; the LLM proxy; ADR 0010 |
| `skills-and-mcp` | The `skills-and-mcp` scenario; the remote task-slot fix |
| `git-gateway-stack` | The gateway's git proxy and MCP (merge requests, CI); the dev GitLab |
| `locked-sandbox` | The `locked` scenario: `deploy/locked` (gateway, LiteLLM, squid), runtime `multica-locked` |
| `gitlab-slim` | The dev GitLab sized for a workstation |
| `git-access` | CI from a protected project, gated on `agent/`; git needs the member's own GitLab rights |
| `real-agent` | Real opencode and Claude Code in the locked sandbox; `multica repo checkout` there |
| `restart-flake` | A claim gets a task only for a runtime it names |
| `release-v0.2.0` | The full release check at `73090de` (its tags were withdrawn) |
| `gitlab-username` | GitLab users found by username (`username@<domain>`); `.env` ignored |
| `live-haiku` | `e2e.sh locked-live`: a real model (opt-in, the operator's key in `.env`) |
| `changelog-v0.0.1` | Tag `v0.0.1` on `main`; the stack's changelog as one Unreleased entry |
| `release-v0.1.0-final` | v0.1.0 as released |
| `v0.2.0-sandbox-service` (top) | v0.2.0: holds are paused sandboxes, warm pods bound for the queue, tokens bound to their sandbox (`.scratch/v0.2.0-sandbox-service/plan.md`) |

- Done: `.scratch/full-path-and-gateway/` (plan.md, every PR ticked). Not yet run on the stack: the `security-scan` skill and `/code-review`, which a handover needs.
- HA: `.scratch/two-services-with-ha/`, read `map.md` first. Steps 1 and 2 are done: the manager runs two replicas, one leader elected in Postgres (`step-2.md`, branch `ha-leader`, PR1 of `.scratch/company-v0.1.0/plan.md`).
- Later: `.scratch/without-multica-cli/` (the manager drives the agent through ACP, Multica operations through an MCP; research done). `.scratch/rollout-evaluation/plan.md` once deployed in the company.

## Boundaries

- The Go module `sandbox-manager` must not require a Multica module; `module_test.go` enforces it. Daemon protocol types we exchange with Multica live in `internal/multica/daemonwire`, pinned to the v0.11.0 wire format by its fixtures.
- `internal/core` decides which pod runs which task and keeps the record of every task dispatched. It knows tenants, opaque tasks and pod IDs, and imports only the policy, `internal/policy` (`internal/core/imports_test.go`). It reaches the rest through its `TaskSource`, `Pool` and `Store` interfaces (`internal/core/ports.go`); test it with fakes of them.
- Everything Multica-specific lives under `internal/multica`. The package itself imports only the policy (`internal/multica/imports_test.go`). `internal/multica/tasksource` (the daemon Multica sees) and `internal/multica/pool` (the sandbox service plus the daemon protocol served to the pods) are the core's two sides; neither imports the other, and what passes between them directly (registrations, model list requests, workspace hints) never touches the policy. `internal/manager` wires them together.
- `internal/policy` imports nothing else of this module and knows no Kubernetes or Multica: a workspace is a tenant, and a task's key (its issue, else its chat session) comes from the caller (`internal/policy/imports_test.go`).
- `internal/sandbox` imports nothing else of this module (`internal/sandbox/imports_test.go`).
- `internal/store` keeps the core's dispatch record in Postgres (`core.Store`) and the replicas' one leadership (`manager.Elector`, by its methods; every write fenced by the term), and imports only the core and the policy (`internal/store/imports_test.go`).
- `gateway/` is the Go module `sandbox-gateway`, apart from the manager: it requires neither `sandbox-manager` nor a Multica module (`gateway/module_test.go`), and the root module never builds it. Its policy is a pure table over the facts read at its boundaries (`gateway/multica`, `gateway/forge`). The manager holds no git or LLM credential (ADR 0002); the gateway does (ADR 0010).

## Checks

- Prove every change with the `verify-sandbox-manager` skill (`.claude/skills/verify-sandbox-manager/`) before calling it done. Its table names the check each change needs, from the Go checks to the end-to-end scenarios on real pods in the local kind namespace, and its prerequisites: the kind namespace, the pod image built from `security/v0.11.0`, and `SANDBOX_TEST_DATABASE_URL` for the store tests.
- Before handing a branch over: the skill's `e2e.sh scenarios` green at its head, the `security-scan` skill (user-level, not in this repo) with its findings triaged, and `/code-review` of the branch against its base.
- Leave no pod, manager or watcher running after a manual run.

## Agent skills

### Issue tracker

Issues and specs live as markdown under `.scratch/`, committed with the code so the next agent finds them (see `docs/agents/issue-tracker.md`).

### Triage labels

Default five roles: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`. The glossary, the ADRs and `.scratch/` are all committed.
