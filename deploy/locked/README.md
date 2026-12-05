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
(`ghcr.io/berriai/litellm-database:v1.110.2`, one model `mock-gpt` answered by
`mock_response`, so no provider is called), one Postgres (databases `gateway`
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
  `SANDBOX_GATEWAY_URL`, and git config in the environment
  (`GIT_CONFIG_COUNT`): `url.<gateway>/git/.insteadOf
  http://sandbox-dev-gitlab/`, so the URL a Multica project lists goes to the
  gateway, and a credential helper that answers with `MULTICA_TOKEN`, the
  task token the daemon gives the agent;
- the MCP echo port 8798 in the `multica` runtime's egress (the
  skills-and-mcp scenario).

Apply it to a checkout of sandbox-service v0.3.0 and run its
`deploy/dev/up.sh` (`KIND=<this repo>/.claude/skills/verify-sandbox-manager/scripts/kind`
without kind).

## What stays open

- Real Claude Code: the pod sets the base URL, not the key. The key is the
  per-task `MULTICA_TOKEN`, so a real CLI needs it at run time (Claude Code's
  `apiKeyHelper`, or the daemon passing it); and the gateway's MCP would have
  to be bound in Multica with the task token as a header, which Multica's MCP
  config cannot fill per task today
  (`.scratch/without-multica-cli/research.md`). The fake agent calls `/mcp`
  with its token directly.
- `multica repo checkout`, which Multica tells agents to use for a project's
  repositories, clones through the daemon's repo cache. The daemon holds no
  task token, so in a locked sandbox its clone through the gateway is
  refused (inferred from the daemon's code, `registerTaskRepos`; the
  gateway's audit shows clones with no token answered 401, not checked in
  the daemon's log). The fake agent runs `git clone` itself.
