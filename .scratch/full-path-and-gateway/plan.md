Type: plan
Note (2026-12-06): the tags v0.1.0, v0.2.0 and gateway/v0.1.0 that PR1 and PR6 cut were withdrawn; none was ever deployed. The company runs v0.0.1; the next version taken into the company is v0.1.0 (CHANGELOG.md, Unreleased).
Status: ready, the four questions decided (see Decisions); waiting for the operator's go

# Full path tested, then a locked sandbox behind an LLM and git gateway

## Goal

1. Multica, the manager and the sandbox service are tested end to end as
   one path, including what Multica binds to an agent: its skills and its
   MCP servers must reach the agent inside the sandbox and work there.
2. Then a second scenario: the sandbox has no network except a package
   proxy and one central gateway. The gateway gives the agent an LLM with the
   key of the member behind the task, and git clone and push only on the
   repos of the project the task's issue belongs to. It also serves an MCP
   server for opening merge requests and reading CI status.
3. The manager gets versions.

The gateway is new code in its own folder and Go module (`gateway/`), not in
the manager. The manager stays free of git and LLM credentials (ADR 0002).

## What is known (2026-12-06)

- The manager on `sandbox-service-client` (0e14cfc + the harness change in
  PR 0) passes smoke and scenarios against sandbox-service v0.3.0 in kind
  (evidence `/tmp/verify-sandbox-manager/20261205T162123Z-scenarios`).
- Skills and MCP: Multica v0.11 sends an agent's skills and MCP config in
  the claim response (`task.Agent.Skills`, `mcp_config`); the stock daemon
  writes them and starts Claude Code with `--strict-mcp-config --mcp-config
  <file>`. The manager relays the claim response to the pod. No test has ever
  checked that a skill or an MCP server bound in Multica reaches the agent:
  `fake-claude` lists only the image's own skills.
- Multica records, per task: the issue (and through it `issue.project_id`),
  `initiator_user_id` (filled for chat tasks only), and a task token
  (`mat_`, migration 108) that the agent uses to call Multica. Per project:
  `project_resource` (repos, a free-form `resource_type`/`resource_ref`). Per
  workspace: `vcs_connection` (forgejo, gitea or gitlab; token encrypted with
  Multica's key).
- Multica records **no LLM key per member**: decision 1.
- The sandbox service has egress per runtime (`RUNTIME_EGRESS`,
  NetworkPolicy, ADR 0003; proven on kind) and `GET /v1/resolve` (pod
  address to sandbox) made for a git gateway.

## Design in one paragraph

The agent's identity at the gateway is its Multica task token: the daemon
already gives it to the agent, it names exactly one task, and it ends with
the task. The gateway reads Multica's database read-only: token, then task,
then issue, project and initiator, then the project's repos. A pure function
`decide(task facts, request) -> allow | deny(reason)` holds the policy; the
HTTP shell around it is thin (LLM reverse proxy, git smart-HTTP proxy, an MCP
endpoint). The pod's config points `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`
and a git credential helper at the gateway, with the task token as the
secret. Pod-address resolution (`/v1/resolve`) is the fallback if the token
does not prove out in PR 3's prototype.

## PRs in landing order

```
PR0 harness-remote ──► PR2 skills-and-mcp ──► PR5 locked-sandbox ──► PR6 v0.2.0
PR1 versions (independent, from the stack top)        ▲
PR3 gateway-core ──► PR4 git-gateway-and-mcp ─────────┘
```

PR0, PR1 and PR3 are independent. PR2 needs PR0. PR4 needs PR3. PR5 needs
PR2 and PR4. Review-gated (operator reviews before merge): PR3 (identity and
policy) and PR5 (what a locked sandbox can reach).

Every PR is a branch on top of the stack (`sandbox-service-client`), local
only; nothing is pushed.

### PR0 harness-remote: scenarios against the sandbox service

- [ ] Depends on: nothing.
- [ ] Files: `deploy/k8s/e2e/lib.sh`, `deploy/k8s/e2e/scenarios.sh`, `deploy/k8s/e2e/README.md` (already changed, uncommitted).
- [ ] Change: in remote mode, pods are checked and deleted through the service; owner and cannot-start are skipped.
- [ ] Result: `e2e.sh scenarios` runs in both modes.
- [ ] Verify: scenarios against the service (done, exit 0) and scenarios without it (only smoke so far: run scenarios too).

### PR1 versions: the manager gets semver and a CHANGELOG

- [x] Depends on: nothing.
- [x] Files: `CHANGELOG.md`, `docs/RELEASE.md`, `cmd/sandbox-manager` (a `-version` flag from `-ldflags`), `deploy/Dockerfile.manager`, `deploy/Dockerfile.pod` (image tags).
- [x] Change: the same scheme as sandbox-service: `vX.Y.Z` git tags, images tagged with the version, each version lists its pins (the Multica fork commit the pod image is built from, Go), the sandbox-service versions it was tested with, migrations, and compatibility. `v0.1.0` is the stack top once PR0 lands: everything up to taking pods from the sandbox service.
- [x] Result: `sandbox-manager -version` prints `v0.1.0 (<commit>)`; the image `multica-sandbox-pod:v0.1.0` and the manager image share the tag.
- [x] Verify: build both images at the tag and run `e2e.sh smoke` on them. The tag stays local. Done 2026-12-06 at cb88bb3: smoke exit 0 without the service (`/tmp/verify-sandbox-manager/20261205T174503Z-smoke`) and with v0.3.0 (`20261205T174511Z-smoke`); PR0 scenarios exit 0 in both modes (`20261205T162123Z-scenarios`, `20261205T173942Z-scenarios`); manager image `multica-sandbox-manager:v0.1.0` prints `sandbox-manager v0.1.0 (commit 2971632)`.

### PR2 skills-and-mcp: what Multica binds to an agent works in the pod

- [ ] Depends on: PR0.
- [ ] Files: `deploy/fake/fake-claude`, `deploy/fake/mcp-echo/` (a tiny HTTP MCP server, one tool `echo`, run in the kind namespace), `deploy/k8s/e2e/scenarios.sh` (one scenario), `deploy/k8s/e2e/lib.sh` (create a skill and an MCP server in Multica through its API, bind them to an agent).
- [ ] Change: `fake-claude` reports the skills the daemon gave the task (by name, and a marker line read from one skill's file) and, from `--mcp-config`, calls `tools/list` and `tools/call echo` on each HTTP server, putting the answers in its comment.
- [ ] Result: the comment says `skill e2e-skill (marker <run>)` and `mcp mcp-echo: echo <run>`.
- [ ] Verify (live): scenario `skills-and-mcp`, in both modes. Pass = both markers in the comment, and the privacy check still passes (the MCP server's header secret must not appear in Multica's task output). Unproven: real Claude Code loading a Multica skill (SANDBOX.md checked MCP with real Claude Code, not skills); a manual run with a real key is listed in the report.

### PR3 gateway-core: identity, policy, and the LLM proxy

- [x] Depends on: nothing. Prototype first (one script, against the kind Multica): from a live task's `mat_` token, read task, issue, project and initiator through a read-only Postgres role. If the token is stored only hashed, hash and look up; if that fails, switch to `/v1/resolve` plus the manager's inventory and say so. Done: `identity.md` and `identity-proto.sh`; the token is stored hashed and leads to the task for every kind; the member is `originator_user_id`, not the chat-only initiator. Read-only is enforced on the connection; the role is documented in `gateway/README.md`, not created in kind.
- [x] Files: `gateway/` only: its own `go.mod` (`sandbox-gateway`, must not import `sandbox-manager`, enforced by a test like `module_test.go`), `gateway/policy` (pure: facts in, decision out, table tests), `gateway/multica` (the read-only queries), `gateway/llm` (reverse proxy), `gateway/cmd`, `gateway/Dockerfile`, `gateway/README.md`. A new ADR 0010 (the gateway holds the credentials; the manager still holds none, ADR 0002 stays). Also `gateway/keys`, `gateway/cmd/fake-llm`, `gateway/scripts/live-check.sh`, `gateway/CHANGELOG.md`.
- [x] Change: `POST /llm/anthropic/v1/messages` and `/llm/openai/v1/...` with the task token as the bearer: resolve the initiator, swap in that member's key (decision 1: the gateway's key database, email to key), forward upstream, audit one line per call (task, member, model, status; no body).
- [x] Result: a request with a live task's token reaches the upstream with the member's key; an ended task's token, a random token, and a member with no key get 401/403 with a reason. An ended task's token gets 401 "the token names no task": Multica deletes it at the end; 403 "the task has ended" is for a row Multica failed to delete.
- [x] Verify: unit (policy table, query tests against Postgres); live: `fake-claude` calls the gateway with its token against a fake LLM upstream that echoes the key's ID, and the comment carries it. Perf: none needed beyond a note of p50 added latency on 100 calls, trunk baseline = direct to the fake upstream. Done from the host with a live task's token read from its pod (`gateway/scripts/live-check.sh`), not from `fake-claude`: that change is outside `gateway/` and lands with PR5. p50 on the host, 100 calls: direct 0.49 ms, through the gateway 0.77 to 1.44 ms (two Postgres reads per call).

### PR4 git-gateway-and-mcp: clone and push by project, MRs and CI

- [x] Depends on: PR3.
- [x] Files: `gateway/git` (smart-HTTP proxy: `info/refs`, `git-upload-pack`, `git-receive-pack`), `gateway/forge` (GitLab only; the forge token is the gateway's own, from a secret), `gateway/mcp` (Streamable HTTP MCP: `create_merge_request`, `get_pipeline_status`, `get_merge_request`), `deploy/gitlab/` (start a GitLab CE container on the kind network with a fixed version and a named volume, seed it idempotently: a group, two projects with a CI file and a runner, the gateway's token). Also `gateway/scripts/git-live-check.sh`.
- [x] Change: policy gains repo rules: clone and push only to repos in the task's project's `project_resource`; push only to branches under `agent/` (decision 4); no project, no git. MCP tools obey the same rule (an MR only on an allowed repo). Repos are `project_resource` rows of type `github_repo` (Multica's only repo type, any forge), `resource_ref.url` read as host and path; a task not on an issue (chat, run-only autopilot) gets no git even when its chat or autopilot names a project.
- [x] Result: from a task on an issue in project P, `git clone http://gateway/git/<repo of P>` works, a push to `agent/<issue>` works, a push to `main` and a clone of a repo outside P are refused with the reason; the MCP opens an MR and reads its pipeline status.
- [x] Verify: unit (policy table rows for each rule; real `git` through the proxy against `git http-backend`); live in PR5's scenario. Done from the host 2026-12-06 with `gateway/scripts/git-live-check.sh` against `sandbox-dev-gitlab` (GitLab CE 19.5.8) and the kind Multica, with two live tasks' tokens read from their pods: clone of app-a and pushes to `agent/live-…` (one 2 MB, chunked) pass; push to `main` gets `[remote rejected] HEAD -> main (sandbox gateway: only branches under agent/ may be pushed, not refs/heads/main)`; clone of app-b and a clone by the task whose issue has no project get 403 with the reason; the MCP opened !1 and read its pipeline to `success` (evidence `/tmp/verify-sandbox-manager/20261205T181650Z-pr4-live`). Unproven: the company's GitLab version and its CI runners; pods reaching `sandbox-dev-gitlab` by name (PR5).

### PR5 locked-sandbox: no network but the proxy and the gateway

- [x] Depends on: PR2, PR4.
- [x] Files: `deploy/k8s/e2e/` (scenario `locked`), kind deploy of the gateway and a package proxy (squid allowing only the registries the image uses: npm, PyPI, the distro mirror), the sandbox service's dev config gets a runtime `multica-locked` with an egress file listing only the manager, the gateway and the proxy (a change in `../sandbox-service/deploy/dev`, kept as a patch file here if that repo should not change), and the pod env (`HTTPS_PROXY`, the base URLs, the git credential helper) in that runtime's template. Done as `deploy/locked/` (gateway, LiteLLM with a mock model, squid, their Postgres; `sandbox-service.patch`) and `deploy/k8s/e2e/locked.sh`. squid allows npm only, the one registry the fake agent uses; the LLM path became one LiteLLM upstream (`llm-gateway.md`).
- [x] Change: none in the manager; it runs with `SANDBOX_SERVICE_RUNTIME=multica-locked`.
- [x] Result, one task on an issue in project P, as the comment and the gateway's audit show: direct `curl https://example.com` fails; `npm install` of one small package through the proxy works; the LLM call goes through the gateway with the initiator's key; clone and push as in PR4; the MR is opened and its CI status read through the MCP; the skill and MCP checks of PR2 still pass. A second task on an issue with no project gets no git. Also proven: LiteLLM records the calls on the member's virtual key; a pipeline on `agent/` does not get the protected `DEPLOY_SECRET`, one on `main` does. The PR2 MCP check is replaced in `locked` by the gateway's MCP (the echo server is not in the locked egress); the skill check stays.
- [x] Verify: scenario `locked` exit 0 with those PASS lines, plus the gateway's audit log in the evidence. Perf: none. Done 2026-12-06 (evidence paths in the PR's report). Then, on branch `real-agent`: real agent CLIs in a locked pod, the token handed on by the pod image (opencode's `opencode-gateway.json`, Claude Code's wrapper `claude-gateway`, the credential helper `multica-task`, which also serves the daemon's clone behind `multica repo checkout`); `locked` proves opencode (LLM, MCP session with a tool call, `multica repo checkout`) and Claude Code (LLM, MCP session) with LiteLLM's mock model (evidence `/tmp/verify-sandbox-manager/20261205T220335Z-locked`). Unproven: either CLI with a real model (`deploy/locked/README.md`, "What stays open").

### PR6 v0.2.0

- [x] Depends on: PR5.
- [x] Files: `CHANGELOG.md`, `gateway/CHANGELOG.md` (the gateway versions on its own, starting at v0.1.0).
- [x] Change: the CHANGELOG entry; tag locally.
- [x] Verify: `e2e.sh scenarios` (both modes) and `locked` at the tag. Done at 73090de: scenarios local exit 0 (`/tmp/verify-sandbox-manager/20261205T224228Z-scenarios`, 11 PASS), remote exit 0 (`20261205T224714Z-scenarios`, 9 PASS), locked exit 0 (`20261205T225038Z-locked`, 17 PASS); go-checks and gateway tests pass. Security scan and /code-review not run (operator: not yet).

## Decisions (operator, 2026-12-06)

1. **LLM keys**: a database of the gateway's own (not Multica's), one row per member: email to key. Multica stays unchanged; the gateway joins on the member's email from Multica's `user` table.
2. **Initiator**: every task has a task ID, and from it Multica's records name the member behind the request. PR3's prototype finds the query for each kind of task (issue assignment, comment, chat, autopilot) and the policy table gets a row per kind; a task with no member found gets no LLM and no git.
3. **Forge**: a real GitLab CE started with Docker (`sandbox-dev-gitlab`, on the kind network, fixed version, data kept in a named volume) and used for every test; no stub.
4. **Push rule**: only branches under `agent/`.

## What stays unproven after all PRs

- Real Claude Code with a Multica-bound skill and a real LLM key through the gateway (manual run, listed in the v0.2.0 entry).
- The company's GitLab (its version, protected branches and runners); kind tests one fixed GitLab CE.
- The company's own package mirror in place of the kind squid.
