# Locked sandbox (kind)

What a locked sandbox reaches, deployed into the kind cluster `sandbox-dev`
for the e2e scenario `locked` (`deploy/k8s/e2e/locked.sh`). The sandbox has
no network but these, no forward proxy, and its agent gets everything through
them:

| Way out | What it gives | Where |
| --- | --- | --- |
| The manager | the daemon protocol (on the host, `:8796`) | `E2E_MANAGER_URL` |
| The sandbox gateway (`gateway/`) | the LLM with the member's LiteLLM key (`/llm/`), git on the task's project (`/git/`), merge requests and CI (`/mcp`) | `multica-sandbox-gateway.sandbox-locked.svc:8080` |
| The package mirror | npm packages, read only: Verdaccio, a proxy of npmjs, the stand-in for the company's Nexus (below, "The package mirror") | `package-mirror.sandbox-locked.svc:4873` |
| DNS | kube-dns | |

Behind the gateway, out of the sandbox's reach: LiteLLM
(`ghcr.io/berriai/litellm-database:v1.110.2`, the models `mock-gpt` and `claude-haiku-5-5` answered by
`mock_response`, so no provider is called; and `claude-haiku-5-5-live`,
Anthropic's real Haiku, whose key exists only while the opt-in scenario
`locked-live` runs, `deploy/k8s/e2e/README.md`, "A real model"), one Postgres (databases `llm_keys`
with the administrator's key table the gateway reads, and `litellm` for virtual keys and spend), Multica's
database (read-only role `sandbox_gateway`) and the dev GitLab
(`deploy/gitlab`, `http://sandbox-dev-gitlab` on the kind network; kind pods
resolve that name, checked with a busybox pod).

The gateway is what the company deploys: `deploy/company/base/gateway`
through the kind overlay `gateway/` (kind's image and addresses in
`gateway/gateway.env`), two replicas behind the Service
`multica-sandbox-gateway`. `up.sh` makes its Secret as
`deploy/company/README.md` names it and runs the company's SQL as kind's
administrator: the key table in the database `llm_keys`
(`deploy/company/sql/llm-keys.sql`, read by the role
`sandbox_gateway_keys`), and the read-only role on Multica's database
(`multica-readonly-role.sql`).

## The package mirror

The pod has no proxy, so no tunnel to an arbitrary registry: its package
managers name the mirror (`npm_config_registry`, `PIP_INDEX_URL` in the
runtime's pod template), and the mirror is the only host that serves them
packages. Because it is the registry itself, it sees every request's method
and refuses a write: an `npm publish` is answered 401 by the mirror, which
the scenario `locked` reads from its log. A forward proxy could not do that
for HTTPS without a CA every sandbox trusts.

Here the mirror is Verdaccio (`package-mirror.yaml`, `verdaccio/verdaccio:6.11.2`),
a proxy of `https://registry.npmjs.org/`: anyone may read any package
(`access: $all`), nobody may publish or unpublish (`publish` and `unpublish`
name a group no one is in, `max_users: -1` turns registration off), no web UI,
no audit endpoint. It is the one pod of the namespace that reaches the
internet. It proxies npm only: pip's index in the template names a path it
does not serve, which is the shape of the company's template, not a working
PyPI.

### What the company's Nexus needs

The company's pods use Nexus where kind uses Verdaccio. The company's Nexus is
one site serving every language, one repository per ecosystem under
`https://<nexus>/repository/<name>/`, so a locked pod reaches one host for
all its packages. Nexus needs, for each package ecosystem the agents use:

- **npm**: an npm *proxy* repository of `https://registry.npmjs.org` (or a
  *group* repository whose members are proxy repositories only, never a
  hosted one).
- **PyPI**: a PyPI *proxy* repository of `https://pypi.org` (or a group of
  proxies).
- Go, if agents build Go: a Go proxy repository of `https://proxy.golang.org`.
  The image sets `GOPROXY` to its own mirror URL; override it in the template
  to the repository's URL.
- **Anonymous read**: anonymous access enabled (Security, Anonymous Access)
  and the anonymous role holding only `read` and `browse` on those
  repositories (privileges `nx-repository-view-npm-<repository>-read` and
  `-browse`, likewise `pypi`). The pods carry no credential. A credential in
  the template would be one more secret an agent can read.
- **No deploy rights**: the anonymous role holds no `add`, `edit` or `delete`
  privilege on any repository, so a publish is refused (401 or 403) even where
  a repository would take uploads. A proxy repository takes none at all
  (inferred from Nexus's documentation; kind runs Verdaccio, not Nexus).
- The pods reach Nexus by network, that one host and nothing else for
  packages. Nexus is outside the cluster, and a NetworkPolicy names no DNS
  name: the runtime's `RUNTIME_EGRESS` gets Nexus's address as an `ipBlock`
  (its IPs, or the load balancer's, with the port), checked by
  `deploy/company/sandbox-service/check-nexus-egress.py`. Allowing it by
  hostname, fail-closed, is the sandbox service's to offer (an egress
  gateway; `deploy/company/README.md`, step 2).

The URLs go in the locked runtime's pod template, the same two lines in kind
(`sandbox-service.patch`, `multica-locked-pod.yaml.in`) with Verdaccio's:

| Variable | Kind | Company |
| --- | --- | --- |
| `npm_config_registry` | `http://package-mirror.sandbox-locked.svc:4873/` | `https://<nexus>/repository/<npm proxy or group>/` |
| `PIP_INDEX_URL` | `http://package-mirror.sandbox-locked.svc:4873/pypi/simple` (not served) | `https://<nexus>/repository/<pypi proxy or group>/simple` |
| `PIP_TRUSTED_HOST` | the mirror's host (it is plain HTTP) | drop it when Nexus is HTTPS with a certificate the image trusts |
| `npm_config_update_notifier` | `false` | `false` |

The template carries no `HTTP_PROXY`, `HTTPS_PROXY` or `NO_PROXY`.

`npm_config_update_notifier=false` matters: on every run npm fetches the
packument of `npm` itself (26 MB of JSON) to look for a newer npm, through the
registry it is configured with. A few of those at once ran Verdaccio out of
its default Node heap (it restarted mid-run); the template switches the check
off, and the pod gives Verdaccio a 512 MiB heap for the clients that ask
anyway. Nexus gets the same request when the template leaves the check on.

## Up and down

```sh
deploy/gitlab/up.sh                      # the dev GitLab, seeded (minutes the first time)
deploy/locked/up.sh                      # this; reruns keep data and secrets
# the sandbox service's runtime multica-locked (below), then:
kubectl --context kind-sandbox-dev get pods -n sandbox-locked
deploy/locked/down.sh                    # the namespace and the Multica role; `purge` also the secrets
```

Secrets are in `~/.local/state/sandbox-dev-locked/` (mode 700, outside any
checkout). LiteLLM's admin API answers the host on the node's port 30400 with
the master key there; the sandbox pods cannot reach it.

## The runtime in the sandbox service

The sandbox service (v0.5.1) runs the pods. `sandbox-service.patch` (against
its tag v0.5.1, commit 2058678, `deploy/dev/`) adds:

- the runtime `multica-locked` for the client `manager`, in a namespace of its
  own, `sbx-locked`, with a `snapshot` of the daemon's home (`workspaces`,
  `.claude`, `.cache`, `.config`; never `.multica`): a held pod is a paused
  sandbox, and the service moves the archive through execd, so the pods need
  no route to the object store and have none;
- no `egress_proxy` in the service's dev config, as its `deploy/strict`: it is
  one setting for every runtime, and a locked pod carries no proxy variable.
  Every sandbox namespace is rendered with `EGRESS_PROXY=none`; DNS stays;
- its egress (`RUNTIME_EGRESS`, and the runtime's `infra_egress`, which the
  service checks the namespace's NetworkPolicies against): the host's
  `:8796`, the gateway's pods (8080) and `app=package-mirror` (4873) in
  `sandbox-locked`, nothing else; the base policy adds DNS;
- its pod template `multica-locked-pod.yaml.in`: the multica runtime's pod
  with no proxy variable, `npm_config_registry`, `PIP_INDEX_URL` and
  `PIP_TRUSTED_HOST` (the package mirror), `OPENAI_BASE_URL` (the gateway's `/llm/v1`),
  `SANDBOX_GATEWAY_URL`, `OPENCODE_CONFIG` and `MULTICA_CLAUDE_PATH` (below,
  "The agent's credential"), and git config in the environment
  (`GIT_CONFIG_COUNT`): `url.<gateway>/git/.insteadOf
  http://sandbox-dev-gitlab/`, so the URL a Multica project lists goes to the
  gateway, and the image's credential helper `multica-task`; its image is
  `multica-sandbox-pod:kube-fake-agents`;
- the MCP echo port 8798 in the `multica` runtime's egress (the
  skills-and-mcp scenario);
- the runtime `multica-company`, the same locked pod for the manager that
  runs in the cluster from the company's base (the e2e scenario `company`,
  namespace `sandbox-manager-company`): its template names that manager's
  Service, `http://sandbox-manager.sandbox-manager-company.svc:8080`, and its
  egress that manager's pods (8790) instead of the host; no warm pod; the
  same snapshot.

Apply it to a checkout of sandbox-service v0.5.1 (a git worktree at the tag
will do) and run its `deploy/dev/up.sh`
(`KIND=<this repo>/.claude/skills/verify-sandbox-manager/scripts/kind`
without kind). Its secrets are in that checkout's `deploy/dev/.state`: give
it to this directory's `up.sh` as `SANDBOX_SERVICE_STATE` (the gateway's
resolver key), and the e2e its `client-manager`.

## The agent's credential

The task token (`MULTICA_TOKEN`, which the daemon puts in each task's
environment and Multica deletes when the task ends) is the agent's only
credential. A CLI reads its key and its MCP servers from fixed places, so the
image carries what hands it the token, and the runtime's template names it:

| Who | How the token reaches it |
| --- | --- |
| opencode | `OPENCODE_CONFIG` names the image's `deploy/home/.config/opencode/opencode-gateway.json`: the provider `llm` at `{env:SANDBOX_GATEWAY_URL}/llm/v1` with the key `{env:MULTICA_TOKEN}`, and the remote MCP server `gateway` (`{env:SANDBOX_GATEWAY_URL}/mcp`) with `Authorization: Bearer {env:MULTICA_TOKEN}`. opencode fills both from its environment when it starts. |
| Claude Code | `MULTICA_CLAUDE_PATH` names the image's wrapper `deploy/pod/claude-gateway`. In a task it sets `ANTHROPIC_BASE_URL` (the gateway's `/llm`) and `ANTHROPIC_AUTH_TOKEN` (the token), and adds an `--mcp-config` with the gateway's MCP, its header `Bearer ${MULTICA_TOKEN}`: Claude Code expands it (checked with 2.1.330), so the token is in no argument. Multica's own `--mcp-config` still applies beside it. |
| git, the agent's and the daemon's | the credential helper `multica-task` (`deploy/pod/git-credential-multica-task`) answers with `MULTICA_TOKEN`, else with the token of a process of the task the pod runs now (its `TMPDIR`, which the daemon gives each task, still holds the lock the daemon keeps there while the task runs), waiting up to 30 s for one; a process a finished task left behind is never asked. The daemon has none, yet it clones the task's repositories itself, in the background as the task starts (before the agent runs), for `multica repo checkout` to use: without the token that clone fails, and the checkout does not clone a project's repository again (it syncs only the workspace's). A pod runs one task at a time. |
| the fake agent | reads `MULTICA_TOKEN` itself |

The e2e scenario proves opencode (its LLM calls, its MCP session and a tool
call, `multica repo checkout` through its shell) and Claude Code (its LLM
calls and MCP session) with LiteLLM's mock model, which makes opencode's tool
calls itself (`litellm.yaml`, `mock_tools.py`). The image there,
`multica-sandbox-pod:kube-fake-agents` (`pod-image.sh fake-agents`), has the
fake as `claude` and real Claude Code as `claude-real`, which an agent
reaches with `SANDBOX_FAKE_EXEC` in its custom environment.

## Plugins and Connected Apps

A locked pod reaches the manager, the gateway and the package mirror only, so
two Multica features that dial out from the pod do not work in it. Plugin MCP
servers (`plugins_v1`) are dialed by the pod's daemon and must be public HTTPS
(or listed in `MULTICA_PLUGIN_DEV_ORIGINS` on the pod). Connected Apps
(`composio_mcp_apps`) are called by the agent at Multica's public URL. Both need
egress the runtime does not grant; the credential and hook calls the daemon
makes for plugins go through the manager and work.

## What stays open

- A real model, proven only by the opt-in `locked-live`
  (`deploy/k8s/e2e/README.md`, "A real model"): Haiku through LiteLLM made
  opencode and Claude Code call the gateway's MCP tool on their own and
  answer from it, and Claude Code's `/v1/messages` streamed (the gateway's
  audit, `content_type` `text/event-stream`). Still unproven with one: either
  CLI using git through the gateway on its own, and Claude Code without
  `ENABLE_TOOL_SEARCH=false` and `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1`.
- With the mock, LiteLLM answers Claude Code's streaming `/v1/messages`
  with one JSON body and logs no spend for it; Claude Code 2.1.330 then asks
  again without streaming. The real model streams, and each call is logged.
- The helper's fallback trusts that a pod runs one task at a time (one daemon
  task slot, `MULTICA_DAEMON_MAX_CONCURRENT_TASKS=1`): with two, the daemon's
  clone could carry the other task's token.
