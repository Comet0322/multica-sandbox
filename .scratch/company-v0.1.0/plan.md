Type: plan
Status: in progress (operator's go for PR1 and PR2, 2026-12-06)

# v0.1.0: the first version taken into the company

## Goal

The company runs v0.0.1 with its own patch that moves the manager's
interfaces to the backend and to the pods' daemon onto Multica v0.11.0. The
next version it takes in keeps the Multica CLI and adds: high availability
(two manager replicas), the sandbox gateway (the member's LLM key, git by
project within the member's own GitLab rights, an MCP for merge requests and
CI), the platform's skills and MCP servers reaching the sandbox through the
manager, and the models the agents may pick, written in the manager's
settings. v0.2.0 puts the manager on the sandbox service's pause and
resume; v0.3.0 drops the Multica CLI (last section).

Already done on the stack (CHANGELOG.md, Unreleased): Multica v0.11.0, the
dispatch record in Postgres (HA step 1), pods from the sandbox service, the
gateway, skills and MCP passing through (scenario `skills-and-mcp`), the
models from `SANDBOX_MODELS`, the locked sandbox with real agent CLIs.

## The company's environment (operator, 2026-12-06)

- Multica v0.11.0 (`security/v0.11.0`); the company runs v0.0.1 plus an
  interface update to v0.11.0, the same change as our `multica-v0.11-compat`
  branch, which stands in for it in the rehearsal (PR4).
- sandbox service v0.3.0 is deployed: the manager runs with
  `SANDBOX_SERVICE_URL`, and a locked runtime is a runtime of the service
  with its own egress (NetworkPolicy, rendered by the service per runtime).
- A Nexus repository manager: the locked sandbox reaches packages only
  through it; squid goes.
- No cluster-admin rights: namespace-scoped resources only (Deployments,
  Services, NetworkPolicy, Secrets; no Lease RBAC, no RuntimeClass).
- LiteLLM (OpenAI format), one GitLab with one non-admin high-privilege
  token, GitLab usernames are the emails' local parts.

## PRs in landing order

```
PR1 ha-leader ───────────────────────────────┐
PR2 package-mirror ──► PR3 company-deploy ───┼──► PR5 release v0.1.0
                       PR4 upgrade-rehearsal ┘ (needs PR1)
```

PR1 and PR2 are independent and branch from the stack's top. PR3 needs PR2
(the locked runtime's egress). PR4 needs PR1 (the manifests change to two
replicas). PR5 needs all. Review-gated: PR1 (failover and fencing), PR3
(what the company deploys and with which rights).

### PR1 ha-leader: two manager replicas, one leader

- [ ] Depends on: nothing. Proposal in `.scratch/two-services-with-ha/issues/01-manager-failover.md`; write its brief first.
- [ ] Files: `internal/store` (a leader table and its migration), `internal/core` or `internal/manager` (the leader loop; the core still knows no Postgres, through its `Store` port), `cmd/sandbox-manager` (settings), `deploy/k8s/manager.yaml` (2 replicas, RollingUpdate, readiness on `/readyz`), `deploy/k8s/e2e` (a failover scenario), docs.
- [ ] Change: one leader elected in Postgres (`UPDATE … WHERE expires_at < now() OR holder = $me RETURNING generation`, TTL 15 s, renew 2 s, the leader stops on its own clock at 10 s without a renewal); every dispatch write checks the generation, so a deposed leader's writes fail and it exits; only the leader is Ready, so the Service sends pods and relays to it; taking over loads the record and reconciles before Ready; SIGTERM hands over at once. Orphan recovery upstream stays removed.
- [ ] Result: kill the leader with `kubectl delete pod --grace-period=0` during a task: the task finishes and reaches Multica; a rolling restart of both replicas with tasks queued fails none.
- [ ] Verify: unit (election and fencing with a real Postgres in the store tests; the core with fakes); live: scenario `failover` in both modes, the gap from kill to the new leader Ready measured and printed, target under 20 s; scenarios green. Perf: the failover gap, baseline = one replica's restart time today (measured first).
- [x] Follow-up `follower-forwards` (operator, 2026-12-06): only the leader Ready left `kubectl rollout status` unfinished and Argo CD showing the manager degraded. Both replicas are now Ready; the follower forwards every request to the leader at the address recorded with the leadership (`.scratch/two-services-with-ha/step-2.md`, "Follow-up").

### PR2 package-mirror: the locked sandbox reaches packages through a mirror

- [ ] Depends on: nothing.
- [ ] Files: `deploy/locked/` (squid out; a Verdaccio proxy of npmjs standing in for Nexus's npm proxy repository, light enough for this host), `deploy/locked/sandbox-service.patch` (the locked runtime's egress: manager, gateway, mirror, DNS), the locked runtime's pod template (`npm_config_registry`, no HTTP(S)_PROXY), `deploy/k8s/e2e/locked.sh`, `deploy/locked/README.md` (the Nexus settings the company needs: npm and PyPI proxy or group repositories, anonymous read only, no deploy permission).
- [ ] Change: the pod has no forward proxy at all; package managers point at the mirror; publishing is refused by the mirror.
- [ ] Result: `npm install` works through the mirror; a direct request anywhere else fails; `npm publish` to the mirror is refused; no CONNECT tunnel exists any more.
- [ ] Verify: `e2e.sh locked` and `locked-live` exit 0 with the mirror's log as evidence; a PASS line for the refused publish.

### PR3 company-deploy: what the company applies

- [ ] Depends on: PR2.
- [ ] Files: `deploy/company/` (a kustomize base and an example overlay with PLACEHOLDERs: the manager with `SANDBOX_SERVICE_URL`, `SANDBOX_MODELS` naming the LiteLLM models, 2 replicas; the gateway with 2 replicas, a PodDisruptionBudget, its secrets (GitLab token, LiteLLM, seal key, key database), `GATEWAY_GITLAB_USER_MATCH=username@<domain>`, the CI-config projects; the Multica read-only role's SQL; the sandbox service's `multica-locked` runtime and egress as an example for its operators), `deploy/company/README.md` (the order to apply, the administrator-owned key table the gateway reads, decision 3), and kind's `deploy/locked` rebased on the same base.
- [ ] Change: one set of manifests, deployed in kind by the same base the company uses, so kind tests what the company applies.
- [ ] Result: `deploy/locked/up.sh` builds from `deploy/company/` base; the gateway runs two replicas.
- [ ] Verify: `e2e.sh locked` exit 0 on the base; one gateway replica deleted mid-run and the run still passes; `kubectl auth can-i` lists only namespace-scoped rights in the manifests.

### PR4 upgrade-rehearsal: from the company's v0.0.1 to v0.1.0

Replaced (operator, 2026-12-06): hardly anyone uses v0.0.1 and the sandbox service runs, so v0.1.0 replaces it outright (deploy/RUNBOOK.md, "Replacing v0.0.1 with v0.1.0"). The rehearsal was run and passed (`upgrade-rehearsal`, local, not merged); its findings are in that section.


- [ ] Depends on: PR1.
- [ ] Files: `deploy/RUNBOOK.md` (an "Upgrading from v0.0.1" section), `deploy/k8s/e2e/upgrade.sh` (the rehearsal), CHANGELOG.
- [ ] Change: the procedure: drain v0.0.1 (stop it taking tasks, let running ones finish), create the manager's database and its secrets, rebuild the pod image, switch to v0.1.0 with the sandbox service; what happens to v0.0.1's pods (adopted or deleted) and to Multica's runtimes (same IDs or new). Zero-downtime is not a goal: a drain window is accepted (decision 1).
- [ ] Result: in kind, the stand-in for the company's version (`multica-v0.11-compat`, `3452d9c`) runs tasks; the procedure is applied; v0.1.0 runs new tasks; no task is lost or run twice, no pod is left over.
- [ ] Verify: `upgrade.sh` exit 0 with those checks as PASS lines.

### PR5 release v0.1.0

- [ ] Depends on: PR1 to PR4.
- [ ] Files: `CHANGELOG.md`, `gateway/CHANGELOG.md`, `AGENTS.md`.
- [ ] Change: the security scan (working tree, as the company's scan) with findings triaged, `/code-review` of the stack against `main`, the CHANGELOG entry, tags `v0.1.0` and `gateway/v0.1.0`, images built with the tag.
- [ ] Verify: `docs/RELEASE.md` in full: go checks, gateway tests, scenarios in both modes, `failover`, `locked`, `upgrade`, at the tag.

## Decisions (operator, 2026-12-06)

1. The upgrade may stop the service: a drain window is accepted (PR4).
2. `SANDBOX_MODELS` starts with Claude's three official models, for both
   CLIs: `claude=claude-sonnet-5-5,claude-opus-5-5,claude-haiku-5-5;opencode=claude-sonnet-5-5,claude-opus-5-5,claude-haiku-5-5`
   (Sonnet first, the default); the company replaces them later (PR3's
   overlay).
3. Members' LiteLLM keys: an administrator keeps a table of email to key,
   and the gateway reads it. PR3 makes the gateway's key source that
   administrator-owned table, read-only to the gateway (its connection,
   table and columns in settings), in place of the gateway writing its own
   sealed table through `sandbox-gateway key set`; the table's protection is
   the database's grants.

4. Nexus is one site for every language, reached by URL; whether its
   addresses are stable is unknown (operator, 2026-12-06). The locked
   runtime allows it by `ipBlock`, in or out of the Istio mesh, with a check
   script that resolves the URL's host and fails, naming the new addresses,
   when the allowed blocks no longer cover them. Allowing it by hostname is
   the sandbox service's to offer, fail-closed through an egress gateway
   (operator, 2026-12-06: a sandbox service question); PR3's mesh variant,
   a NetworkPolicy open on 443 with the sidecar as the only guard, failed
   open and was removed.

## After v0.1.0

### v0.2.0: the manager on the sandbox service it is built for

Plan: `.scratch/v0.2.0-sandbox-service/plan.md` (operator, 2026-12-06). A
key's sandbox is paused when its task ends and resumed for its next task, in
place of holding a running pod; `paused_ttl`, `/v1/resolve`, the service's
warm pools and per-runtime egress are used.

### v0.3.0: without the Multica CLI

Outline only; a plan of its own once v0.2.0 is in the company.
`.scratch/without-multica-cli/research.md` is the starting point.

1. An ACP prototype: a runner in the pod drives Claude Code
   (`claude-agent-acp`) and opencode; baseline `claude -p` stream-json.
2. The runner replaces the daemon in the pod; the manager talks to it with
   the calls it relays today.
3. A Multica MCP in the gateway (issues, comments, status, handing work to
   another agent), forwarding with the task token to Multica's API.
4. The token out of the agent's reach: the runner holds it; the agent
   reaches the gateway through the runner.
5. The models from LiteLLM (`/models` with the member's key) instead of
   `SANDBOX_MODELS`.
