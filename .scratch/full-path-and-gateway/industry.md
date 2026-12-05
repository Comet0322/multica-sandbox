Type: findings
Status: done (2026-12-06), research only

# How the industry gives sandboxed agents an identity, git and egress

Question: how do hosted coding agents, sandbox products, LLM gateways and
forges handle (a) which task and member a request to a central proxy comes
from and (b) git credentials and egress for a sandboxed agent; and what that
means for our gateway (`gateway/README.md` on `git-gateway`, ADR 0003, ADR
0010, `identity.md`).

Every source below was read on 2026-12-06. Anything not stated by a source
is labelled **inferred**.

## The operator's nine claims

| # | Claim | Verdict |
| --- | --- | --- |
| 1 | Copilot coding agent runs on Actions runners, pushes only to `copilot/*`, firewall with allowlist, workflows on its PRs need approval | **Corrected in part.** Now called "Copilot cloud agent"; it runs in a cloud sandbox, an Actions runner, or a remote environment [G1]. It pushes to a single branch, a new `copilot/` branch, or the PR branch when mentioned on a PR, and "can't run `git push` ... directly" [G2]. Firewall with a recommended allowlist, on by default [G3]. Workflow approval is the default, but since 2026-03-13 an admin can skip it [G4]. |
| 2 | Codex cloud: agent phase offline by default, setup phase online, domain allowlist | **Confirmed**, plus: presets None / Common dependencies / All, custom domains, and HTTP methods limited to GET, HEAD, OPTIONS [O1]. |
| 3 | Claude Code on the web: git proxy holds the credential and restricts push to the current branch; network limited by default via an allowlisting proxy | **Corrected.** The GitHub proxy holds the credential and swaps a scoped one, but "doesn't limit which branches a push can update"; it rejects branch deletions and non-branch pushes (tags), serves only the session's repos, and blocks GraphQL [A2]. Network: Limited by default, through an HTTP/HTTPS proxy, with a default allowlist [A2]. |
| 4 | Devin, Cursor, Jules git and network | See the table; Devin and Cursor use GitHub Apps; Jules's docs name no App and say its VM has internet access [D1, C1, J1-J3]. |
| 5 | E2B, Daytona, Modal, Runloop, OpenSandbox, agent-sandbox | **Confirmed** as products; details in the table. agent-sandbox has `SandboxWarmPool` and `SandboxClaim` in its `extensions` module [K1]. |
| 6 | LiteLLM, Portkey, Cloudflare AI Gateway, Envoy AI Gateway | Confirmed; Portkey's virtual keys are migrated to "Model Catalog" [P1]. |
| 7 | GitHub OIDC, k8s projected tokens, SPIFFE; do 1-4 document sandbox identity at their proxies | Confirmed; only Claude Code documents it, and only as "a scoped credential, which the proxy verifies" [A2]. Not found for the rest. |
| 8 | GitLab tokens, `CI_JOB_TOKEN` allowlist, GitLab MCP | Confirmed; details below. |
| 9 | ACP current version | Protocol version 1 is current; v2 is "in Preview" [ACP2]; latest schema release v1.35.0 [ACP1]. |

## Component, products, how they do it

### Hosted coding agents

| Product | Where it runs | Git access | Egress |
| --- | --- | --- | --- |
| GitHub Copilot cloud agent | Cloud sandbox, Actions runner (59 min), or remote [G1] | Pushes only its one branch (`copilot/...` or the PR's); "can only perform simple push operations", no direct `git push` [G2]; only users with write access can trigger it; token not documented | Firewall, on by default, recommended allowlist (OS and language registries, container registries, CAs); applies to the agent's Bash tool, **not** to setup steps or other MCP servers; "should not be considered a comprehensive security solution" [G3]. Workflows on its PRs wait for "Approve and run workflows" unless an admin opts out [G2, G4] |
| OpenAI Codex cloud | Container per task [O1] | Not covered by the page read | Agent phase offline by default; setup script online; allowlist presets plus custom domains; only GET/HEAD/OPTIONS [O1] |
| Claude Code on the web | Anthropic-managed VM, or a self-hosted environment [A1] | Credentials (GitHub App or the user's `gh` token) "never enter a session's VM"; the VM's git uses "a scoped credential, which the proxy verifies and swaps for your actual GitHub token"; rejects deletions and tags, no branch limit, only attached repos, no GraphQL; `GH_TOKEN` reads `proxy-injected` [A1, A2] | Levels None / Limited (default) / Full through an HTTP/HTTPS security proxy; GitHub, enabled MCP connectors and the Anthropic API bypass the allowlist; "network secrets" are attached by the agent proxy after the request leaves the VM [A2] |
| Devin | Not covered | GitHub App "Devin.ai Integration", all or selected repos, read/write contents and PRs; acts with org-level permissions unless users link their own account; recommends branch protection on main [D1] | Publishes egress IPs for IP allowlisting [D1] |
| Cursor cloud agents | "isolated VMs" on AWS [C1] | Cursor GitHub App with read-write access [C1] | Internet on by default; modes Allow all / Default + allowlist / Allowlist only; optional git egress proxy for narrower IPs [C1]. (The cursor.com page now redirects to docs.grok.com under the "Grok Build" name.) |
| Google Jules | "short-lived" Ubuntu VM per task, setup script with snapshot [J2] | "Connect to GitHub account", all or specific repos, configured as the "Google Labs Jules" application; permissions not listed [J1, J3] | VM "with internet access"; no allowlist documented [J3] |

### Sandbox products

| Product | Isolation | Warm start, pause | Egress |
| --- | --- | --- | --- |
| E2B | One Firecracker microVM per sandbox, own cgroup and netns [E2] | Pause saves filesystem and memory (about 4 s per GiB), resume about 1 s, kept until killed or a retention you set [E1] | Per-sandbox domain allow and deny lists [E2] |
| Daytona | Linux containers by default, or full VMs [DY1] | Warm pools per snapshot and region, refilled on claim; only for plain creates (no custom env, volumes, secrets) [DY2] | Deny-by-default domain firewall, IP and domain allowlists; TLS terminated with a Daytona CA for domain allowlists (search summary, docs page not opened) [DY3] |
| Modal Sandboxes | "primitives like gVisor or microVMs" [M1] | Filesystem snapshots [M2] | Any public IP by default, private ranges dropped; `block_network`; outbound policies by domain and CIDR, changeable at run time, DNS filtered [M3] |
| Runloop | "virtual machine technology" [R1] | Snapshot, suspend, resume [R1] | Network Policies [R1] |
| alibaba/OpenSandbox | Containers, Kata, PeerPods; Firecracker "Fast Sandbox" on Kubernetes [OS1] | Snapshots, idle auto-pause with wake on access [OS1] | Per-sandbox outbound policy; a Credential Vault injects credentials on outbound TLS so workloads "never see the real secrets" [OS1] |
| kubernetes-sigs/agent-sandbox | Delegates to gVisor or Kata via `RuntimeClass` [K1] | `Sandbox` core; `SandboxTemplate`, `SandboxClaim`, `SandboxWarmPool` in `extensions` [K1] | Not covered by the README |

### LLM gateways

| Product | One line |
| --- | --- |
| LiteLLM proxy | Virtual keys with `user_id` / `team_id`, budgets, rpm/tpm limits and a `models` list; provider keys live in the proxy's `model_list` and the client only holds the virtual key [L1]. End users are named by the `user` field or `x-litellm-end-user-id` / `x-litellm-customer-id` (legacy), or `x-litellm-customer-org-alias` + `x-litellm-customer-member-id` (from v1.111) for attribution and budgets; the `user` field "does not authenticate" [L2]. |
| Portkey | Virtual keys migrated to Model Catalog: stored provider credentials called by slug (`@openai-prod/gpt-4o`), budgets, rate limits, model allow-lists [P1]. |
| Cloudflare AI Gateway | Caching, rate limits, logging [CF1]; BYOK stores provider keys in Secrets Store and substitutes them only when the request has no provider auth header; callers still send `cf-aig-authorization` [CF2]. |
| Envoy AI Gateway | Envoy-based control plane keeping "credentials, routing, quotas, failover, and usage attribution in one place", `BackendSecurityPolicy` CRD [EV1]. (Its docs site now redirects off-project; the GitHub README is the source.) |

### Workload identity

| Mechanism | What it gives a relying party |
| --- | --- |
| GitHub Actions OIDC | A JWT from `https://token.actions.githubusercontent.com`; `sub` like `repo:org/repo:ref:refs/heads/main`, plus `repository`, `ref`, `sha`, `environment`, `job_workflow_ref`, `run_id`, `actor`, `jti`; `aud` defaults to the owner URL, custom via `getIDToken(audience)`; needs `id-token: write`. The relying party validates the JWT and checks claims against trust conditions, then issues its own short-lived credential [GH1, GH2]. Sample `exp - iat` is 300 s; the lifetime is not stated. |
| Kubernetes projected ServiceAccount token | `audience` (recipient must reject otherwise), `expirationSeconds` default 1 h, minimum 10 min; kubelet rotates at 80% of TTL [K8a, K8b]. Pod-bound: carries pod name and uid (and node); "invalid ... when either the Pod or the ServiceAccount is deleted"; verify with TokenReview or offline via `/.well-known/openid-configuration` and `/openid/v1/jwks` [K8b, K8c]. |
| SPIFFE / SPIRE | Short-lived X.509 or JWT SVIDs over a Workload API with rotation; SPIRE issues them after node and workload attestation, Kubernetes selectors such as `k8s:ns` [SP1, SP2]. |
| In products 1-4 | Only Claude Code says the VM holds "a scoped credential" its proxy verifies [A2]; the format is not published. Copilot, Codex, Devin, Cursor and Jules: not found. |

### GitLab

- Project access tokens: one project, a bot user per token, a role and
  scopes; default and maximum expiry 365 days (400 with a flag, admin-set
  from 17.6); any license on self-managed [GL1]. Group access tokens: the
  same, and the bot inherits every project in the group and its subgroups
  [GL2].
- `CI_JOB_TOKEN`: valid only while the job runs (JWT form: job timeout +
  5 min); the triggering user's access over a short list of endpoints;
  inbound allowlist ("CI/CD job token allowlist", renamed in 17.3), default
  only the project itself, up to 200 groups and 200 projects; git push off
  by default, GA in 18.4, cross-project push GA in 19.1 [GL3].
- GitLab MCP server: introduced 18.3 as an experiment, GA in 19.5, all
  tiers; `https://<host>/api/v4/mcp`, HTTP or stdio via `mcp-remote`; OAuth
  with the `mcp` scope or a fine-grained PAT; "legacy personal, project, and
  group access tokens are rejected" [GL4]. Tools include
  `save_merge_request`, `get_merge_request`, `list_merge_requests`,
  `get_pipeline`, `list_pipelines`, `get_job` (no `create_merge_request`)
  [GL5].

## What this means for us

### (a) How the gateway knows the task and the member

Industry pattern: the sandbox holds a credential that is worthless outside
the proxy, and the proxy swaps it for the real one (Claude Code's scoped
credential [A2], LiteLLM virtual keys [L1], Cloudflare BYOK [CF2],
OpenSandbox's vault [OS1]). Nobody among products 1-4 documents source-IP
binding or a signed per-task JWT at its proxy.

Where we match: `mat_` is exactly that kind of credential. It names one
task, Multica stores only its hash, deletes it when the task ends and
expires it after 24 h (`identity.md`). The gateway re-reads live state on
every call, so an ended task is denied at once; a JWT would need a lookup or
a denylist to match that.

Where we are weaker:

- The token sits in the agent's environment, so anything the agent runs can
  read it. The same holds for Claude Code's scoped credential (inferred from
  "the git client inside the VM uses a scoped credential"). Our egress lock
  is what keeps it from leaving.
- The same token also opens Multica's API for that task, so the gateway is
  one more place that sees it.
- The gateway depends on Multica's schema (ADR 0010 accepts this).

Options:

- **Bind to the pod address: no.** ADR 0003 already records that the
  company's Istio mesh rewrites source addresses, and no product binds this
  way.
- **Manager-signed per-task JWT (GitHub OIDC style): not now.** Its gains
  are offline verification and an audience; its costs are a signing key in
  the manager (close to what ADR 0002 keeps out), the manager learning the
  member and project (the core deliberately knows only opaque tasks, AGENTS
  boundaries), and revocation. GitHub uses its OIDC token to *obtain* a
  credential from a relying party, not as the per-request credential.
- **If a second factor is ever wanted** (inferred design, not proven): mount
  a projected ServiceAccount token with `audience: sandbox-gateway`, 10 min,
  in the sandbox pod. The gateway verifies it by TokenReview or JWKS, reads
  the pod uid, and checks that the pod runs the task the `mat_` names (the
  sandbox service and the manager's inventory). Kubernetes signs and
  revokes it with the pod, so no key enters the manager, and it survives
  Istio. It stops a stolen `mat_` being used from another pod, not from the
  same one.

**Recommendation (a):** keep `mat_` as the only credential. Do not bind to
the address. Record the projected-token second factor as the upgrade path in
ADR 0010's considered options; build it only if a leaked token from a live
task becomes a real threat.

### (b) Git credentials and egress

Where we match or exceed:

- The forge token never enters the sandbox; the gateway attaches it, as
  Claude Code's GitHub proxy does [A2].
- Push only under `agent/`, no deletes, no tags: equal to Copilot's single
  `copilot/` branch [G2] and stricter than Claude Code, which limits no
  branch [A2].
- Repos limited to the task's project: like Claude Code's "repositories
  attached to the session" [A2].
- Egress deny-by-default with a package proxy, enforced by NetworkPolicy on
  the whole pod. Copilot's firewall does not cover setup steps or other MCP
  servers [G3]; ours covers every process (inferred from NetworkPolicy
  semantics; the sandbox service's per-runtime egress is proven on kind,
  `plan.md` "What is known").

Where we are weaker:

- One group access token (Developer, `api`, `read_repository`,
  `write_repository`) covers every project in the group [GL2]; the gateway's
  policy is the only line. Copilot and Claude both tell customers to add
  branch protection or rulesets too [G1, A2], as our README does.
- No CI gate. Copilot holds workflows on agent PRs for human approval by
  default [G2, G4]; pipelines on `agent/` branches run at once. GitLab keeps
  protected CI variables off unprotected branches (general GitLab
  behaviour, not re-read this session), so keep deploy secrets protected.
- The package proxy is an exfiltration path. Codex allows only GET, HEAD and
  OPTIONS through its allowlist [O1]; our squid plan allows registries but
  says nothing of methods.

**Recommendation (b):** keep the design. For PR5 add: squid allowing only
GET/HEAD/CONNECT to the listed registries (no POST, so `npm publish` and
uploads fail), protected default branches and protected CI variables in the
seeded GitLab, and a note in the README that the company should prefer one
project access token per project or a GitLab push rule over one group token
when the group holds more than agent projects. Keep our own MCP:
GitLab's MCP needs 18.3+ (GA 19.5) and rejects project and group access
tokens [GL4], so the gateway could not front it with its token today.
Revisit proxying it when the company's GitLab is 19.5+.

## Sources (all read 2026-12-06)

- [G1] https://docs.github.com/en/copilot/concepts/agents/coding-agent/about-coding-agent
- [G2] https://docs.github.com/en/enterprise-cloud@latest/copilot/concepts/security-governance-and-network-settings/risks-and-mitigations
- [G3] https://docs.github.com/en/copilot/how-tos/use-copilot-agents/coding-agent/customize-the-agent-firewall
- [G4] https://github.blog/changelog/2026-03-13-optionally-skip-approval-for-copilot-coding-agent-actions-workflows/
- [O1] https://developers.openai.com/codex/cloud/internet-access (redirects to learn.chatgpt.com/docs/cloud/internet-access)
- [A1] https://code.claude.com/docs/en/claude-code-on-the-web
- [A2] https://code.claude.com/docs/en/cloud-environments
- [D1] https://docs.devin.ai/integrations/gh
- [C1] https://cursor.com/docs/cloud-agent/security-network (redirects to docs.grok.com/build/agents-window/cloud-agent/security-network)
- [J1] https://jules.google/docs/ [J2] https://jules.google/docs/environment/ [J3] https://jules.google/docs/faq/
- [E1] https://docs.e2b.dev/sandbox/persistence [E2] https://github.com/e2b-dev/infra
- [DY1] https://www.daytona.io/docs/en/sandboxes [DY2] https://www.daytona.io/docs/en/warm-pools [DY3] https://www.daytona.io/docs/en/network-limits (search result only)
- [M1] https://modal.com/docs/guide/security [M2] https://modal.com/docs/guide/sandbox [M3] https://modal.com/docs/guide/sandbox-networking
- [R1] https://docs.runloop.ai/docs/devboxes/overview
- [OS1] https://github.com/alibaba/OpenSandbox
- [K1] https://github.com/kubernetes-sigs/agent-sandbox
- [L1] https://docs.litellm.ai/docs/proxy/virtual_keys [L2] https://docs.litellm.ai/docs/proxy/customers
- [P1] https://portkey.ai/docs/product/ai-gateway/virtual-keys
- [CF1] https://developers.cloudflare.com/ai-gateway/ [CF2] https://developers.cloudflare.com/ai-gateway/configuration/bring-your-own-keys/
- [EV1] https://github.com/envoyproxy/ai-gateway
- [GH1] https://docs.github.com/en/actions/concepts/security/openid-connect [GH2] https://docs.github.com/en/actions/reference/security/oidc
- [K8a] https://kubernetes.io/docs/concepts/storage/projected-volumes/ [K8b] https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/ [K8c] https://kubernetes.io/docs/reference/access-authn-authz/service-accounts-admin/
- [SP1] https://spiffe.io/docs/latest/spiffe-about/overview/ [SP2] https://spiffe.io/docs/latest/deploying/registering/
- [GL1] https://docs.gitlab.com/user/project/settings/project_access_tokens/ [GL2] https://docs.gitlab.com/user/group/settings/group_access_tokens/ [GL3] https://docs.gitlab.com/ci/jobs/ci_job_token/ [GL4] https://docs.gitlab.com/user/gitlab_duo/model_context_protocol/mcp_server/ [GL5] https://docs.gitlab.com/user/model_context_protocol/mcp_server_tools/
- [ACP1] https://github.com/agentclientprotocol/agent-client-protocol/releases [ACP2] https://agentclientprotocol.com/protocol/v2/migration
