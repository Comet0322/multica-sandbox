# Locked sandbox (kind)

What a locked sandbox reaches, deployed into the kind cluster `sandbox-dev`
for the e2e scenario `locked` (`deploy/k8s/e2e/locked.sh`). The sandbox has
no network but these, and its agent gets everything through them:

| Way out | What it gives | Where |
| --- | --- | --- |
| The manager | the daemon protocol (on the host, `:8796`) | `E2E_MANAGER_URL` |
| The sandbox gateway (`gateway/`) | the LLM with the member's LiteLLM key (`/llm/`), git on the task's project (`/git/`), merge requests and CI (`/mcp`) | `gateway.sandbox-locked.svc:8080` |
| squid | `CONNECT` to `registry.npmjs.org:443`; plain HTTP `GET`/`HEAD` to it; nothing else | `squid.sandbox-locked.svc:3128` |
| DNS | kube-dns | |

Behind the gateway, out of the sandbox's reach: LiteLLM
(`ghcr.io/berriai/litellm-database:v1.110.2`, the models `mock-gpt` and `claude-haiku-5-5` answered by
`mock_response`, so no provider is called; and `claude-haiku-5-5-live`,
Anthropic's real Haiku, whose key exists only while the opt-in scenario
`locked-live` runs, `deploy/k8s/e2e/README.md`, "A real model"), one Postgres (databases `gateway`
for the members' keys and `litellm` for virtual keys and spend), Multica's
database (read-only role `sandbox_gateway`) and the dev GitLab
(`deploy/gitlab`, `http://sandbox-dev-gitlab` on the kind network; kind pods
resolve that name, checked with a busybox pod).

squid sees a `CONNECT` tunnel's host and port, not the requests inside it:
without TLS interception (`ssl_bump` and a CA every sandbox trusts) a `POST`
through the tunnel to the registry (an `npm publish`) is not stopped here.
Plain-HTTP methods other than `GET` and `HEAD` are refused.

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

The sandbox service (v0.3.0) runs the pods. `sandbox-service.patch` (against
its tag v0.3.0, commit 387d994, `deploy/dev/`) adds:

- the runtime `multica-locked` for the client `manager`, in a namespace of its
  own, `sbx-locked`, rendered without the object store, no snapshot;
- its egress (`RUNTIME_EGRESS`): the host's `:8796`, the pods `app=gateway`
  (8080) and `app=squid` (3128) in `sandbox-locked`, nothing else; the base
  policy adds DNS;
- its pod template `multica-locked-pod.yaml.in`: the multica runtime's pod
  with `HTTP(S)_PROXY` (squid), `NO_PROXY` (the manager, the gateway),
  `npm_config_registry`, `OPENAI_BASE_URL` (the gateway's `/llm/v1`),
  `SANDBOX_GATEWAY_URL`, `OPENCODE_CONFIG` and `MULTICA_CLAUDE_PATH` (below,
  "The agent's credential"), and git config in the environment
  (`GIT_CONFIG_COUNT`): `url.<gateway>/git/.insteadOf
  http://sandbox-dev-gitlab/`, so the URL a Multica project lists goes to the
  gateway, and the image's credential helper `multica-task`; its image is
  `multica-sandbox-pod:kube-fake-agents`;
- the MCP echo port 8798 in the `multica` runtime's egress (the
  skills-and-mcp scenario).

Apply it to a checkout of sandbox-service v0.3.0 and run its
`deploy/dev/up.sh` (`KIND=<this repo>/.claude/skills/verify-sandbox-manager/scripts/kind`
without kind).

## The agent's credential

The task token (`MULTICA_TOKEN`, which the daemon puts in each task's
environment and Multica deletes when the task ends) is the agent's only
credential. A CLI reads its key and its MCP servers from fixed places, so the
image carries what hands it the token, and the runtime's template names it:

| Who | How the token reaches it |
| --- | --- |
| opencode | `OPENCODE_CONFIG` names the image's `deploy/home/.config/opencode/opencode-gateway.json`: the provider `llm` at `{env:SANDBOX_GATEWAY_URL}/llm/v1` with the key `{env:MULTICA_TOKEN}`, and the remote MCP server `gateway` (`{env:SANDBOX_GATEWAY_URL}/mcp`) with `Authorization: Bearer {env:MULTICA_TOKEN}`. opencode fills both from its environment when it starts. |
| Claude Code | `MULTICA_CLAUDE_PATH` names the image's wrapper `deploy/pod/claude-gateway`. In a task it sets `ANTHROPIC_BASE_URL` (the gateway's `/llm`) and `ANTHROPIC_AUTH_TOKEN` (the token), and adds an `--mcp-config` with the gateway's MCP, its header `Bearer ${MULTICA_TOKEN}`: Claude Code expands it (checked with 2.1.330), so the token is in no argument. Multica's own `--mcp-config` still applies beside it. |
| git, the agent's and the daemon's | the credential helper `multica-task` (`deploy/pod/git-credential-multica-task`) answers with `MULTICA_TOKEN`, else with the token of the newest process in the pod that has it, waiting up to 30 s for one. The daemon has none, yet it clones the task's repositories itself, in the background as the task starts (before the agent runs), for `multica repo checkout` to use: without the token that clone fails, and the checkout does not clone a project's repository again (it syncs only the workspace's). A pod runs one task at a time. |
| the fake agent | reads `MULTICA_TOKEN` itself |

The e2e scenario proves opencode (its LLM calls, its MCP session and a tool
call, `multica repo checkout` through its shell) and Claude Code (its LLM
calls and MCP session) with LiteLLM's mock model, which makes opencode's tool
calls itself (`litellm.yaml`, `mock_tools.py`). The image there,
`multica-sandbox-pod:kube-fake-agents` (`pod-image.sh fake-agents`), has the
fake as `claude` and real Claude Code as `claude-real`, which an agent
reaches with `SANDBOX_FAKE_EXEC` in its custom environment.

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
