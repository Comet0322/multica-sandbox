Type: research
Answers: `issues/01-research.md`
Read: 2026-12-06. Multica at `../multica` branch `security/v0.11.0`, commit 738d38669. Web sources read the same day; versions given where cited.

# What replacing Multica's daemon and CLI takes

## Gist

- Multica stays the source of truth. A task's lifecycle runs through the server's daemon API (`/api/daemon/tasks/{id}/start|messages|usage|session|complete|fail`). The agent's own reads and writes run through the ordinary REST API with the task token `mat_`. Only the daemon and the CLI go. Multica's own `qoder-runtime` already runs agents this way, as a standalone bridge with no daemon and no CLI (`server/cmd/qoder-runtime/README.md:1-8`).
- ACP v1 is stable. Claude Code speaks it only through the adapter `@agentclientprotocol/claude-agent-acp` (v0.115.0, 2026-12-04). The adapter wraps the Agent SDK, which runs the `claude` CLI. ACP defines only stdio as a transport, so the ACP client must run in the pod, next to the agent.
- No Multica MCP for issues exists in v0.11. The server does ship one MCP endpoint, `/api/apps/mcp`, for connected third-party apps. It shows the pattern: an HTTP MCP with a per-task token, injected into every claim's MCP config.
- Recommendation: a small runner of our own replaces the daemon in the pod. It drives the agent over ACP on local stdio. It talks to the manager with the daemon-protocol subset that the qoder bridge uses, which the manager already relays. The Multica MCP lives in the gateway (`gateway/mcp`). It takes the task token as its bearer and forwards to Multica's REST API with that token. The manager decides what runs but never holds the agent's stream. That keeps HA step 2's failover check reachable.

Abbreviations: `D` = `server/internal/daemon`, `E` = `D/execenv`, `A` = `server/pkg/agent`, `CLI` = `server/cmd/multica`. All are paths in `../multica`. Manager paths are relative to this repo.

## 1. What the stock daemon and CLI do for one task

Traced for Claude Code. A subagent read the daemon, and I spot-checked its references (argv, brief, cancel poll, complete, env).

### 1a. Talk to Multica's server

Every `/api/daemon/*` call carries the daemon's bearer (`D/client.go:1457-1496`). In our pods that bearer is the pod token, and the manager maps it to a pod (`internal/multica/daemonapi.go:166-171`).

| Call | Where | Notes |
| --- | --- | --- |
| `POST /api/daemon/tasks/claim` | `D/client.go:325` | Response carries `auth_token` (the `mat_` task token), `prior_session_id`/`prior_work_dir`, and the agent's `instructions`, `skill_refs`, `custom_env`, `custom_args`, `mcp_config` (`D/types.go:92-252`). The manager answers it from its own claim (`internal/multica/daemonapi.go:283-289`). |
| `POST .../tasks/{tid}/prepare-lease` | `D/client.go:468`, `D/daemon.go:7708-7725` | Every 15 s while preparing. |
| `POST .../runtimes/{rid}/tasks/{tid}/skill-bundles/resolve` | `D/client.go:456`, `D/daemon.go:7487-7560` | Only for skill refs missing from the local cache. |
| `GET .../tasks/{tid}/{remote-mcp,plugin-mcp}/{cid}/credential` | `D/client.go:241-256` | Authenticated with `remote_mcp_daemon_token`, not the pod token (`D/daemon.go:8468`). Inferred: the manager refuses it today (`internal/multica/daemonapi.go:166-170`). |
| `POST .../tasks/{tid}/start` | `D/client.go:515-542`, `D/daemon.go:9001` | Sent after the workdir exists. |
| `POST .../tasks/{tid}/progress` | `D/client.go:639` | "Launching claude", "Finishing task". |
| `POST .../tasks/{tid}/context-receipt` | `D/client.go:758`, `D/context_receipt.go:273` | Records which brief, skills and MCP servers the run got. |
| `POST .../tasks/{tid}/messages` | `D/client.go:666`, `D/daemon.go:10379-10392` | Batched every 500 ms. |
| `POST .../tasks/{tid}/session` | `D/client.go:852-863` | Pins the session id and workdir for resume. |
| `POST .../tasks/{tid}/usage` | `D/client.go:699` | A live snapshot every 30 s, and a final one on every exit path. |
| `POST .../tasks/{tid}/rate-limits` | `D/client.go:767`, `A/claude.go:334` | Fed by Claude's `rate_limit_event`. |
| `POST .../supplements/claim`, `.../ack` | `D/client.go:479-494`, `D/task_supplement.go:163-190` | Comments that arrive mid-run, injected into the running turn. |
| `GET .../tasks/{tid}/status` | `D/daemon.go:5951-6007` | Polled every 5 s. A terminal status or a 404 cancels the run. Then `cancel-ack` (`D/client.go:615-635`). |
| `POST .../tasks/{tid}/complete`, `.../fail` | `D/client.go:672-696`, `:817-847` | Carry output, branch, session id and workdir. |

Daemon-wide calls, not per task: register, heartbeat, deregister, token renewal, workspaces, repos, runtime profiles, orphan recovery, and the wake socket (`D/client.go:870-1302`, `D/wakeup.go:539`). The manager already answers or stands in for these (`internal/multica/daemonapi.go:172-187`, `:276-316`).

The CLI uses ordinary REST with `MULTICA_TOKEN=mat_…`. Commands map to REST paths: issues `CLI/cmd_issue.go:993-2150`, statuses `CLI/cmd_issue_status.go:141-369`, chat `CLI/cmd_chat.go:61-73`, attachments `CLI/cmd_attachment.go:146`. The server binds a `mat_` token to (user, agent, task, workspace) and overrides the actor headers with that binding. Human-only endpoints refuse it (`server/internal/middleware/auth.go:100-150`). The manager forwards any `mat_` request outside `/api/daemon/` unchanged (`internal/multica/daemonapi.go:159-164`, `:201-207`).

### 1b. Prepare the workdir

- **Layout.** `workdir/`, `output/`, `logs/`, and a 0700 `multica-config/` for the CLI's profile (`E/execenv.go:439-601`). Each task gets its own TMPDIR (`D/daemon.go:11293`).
- **Brief.** It goes into `CLAUDE.md` for Claude and `AGENTS.md` for the others. The repo's own file is kept (`E/runtime_config.go:186-223`). The agent's `instructions` go under "Agent Identity" (`E/runtime_config_sections.go:78-100`).
- **Skills.** Each is written to `.claude/skills/{name}/SKILL.md` (`E/context.go:177-188`, `:347`). Bundles are fetched over HTTP and cached (`D/daemon.go:7487-7556`). Disabled runtime skills become deny rules in a `--settings` file (`E/runtime_skill_policy.go:32-80`).
- **Task context.** `.multica/daemon_task_context.json` lets the CLI refuse to fall back to a user token (`E/context.go:20`, `:203-235`). `.multica/project/resources.json` lists project resources (`E/context.go:290`).
- **MCP.**
  - The agent's `mcp_config` is merged over `~/.claude.json` (`D/runtime_mcp.go:27-60`).
  - Workspace Remote MCP connections become localhost proxies that inject credentials (`D/remote_mcp_broker.go:56-152`). Plugin hooks become a second local MCP server (`D/plugin_hook_mcp.go:74-141`).
  - The result is written to a temp file and passed as `--strict-mcp-config --mcp-config <file>` (`A/claude.go:80-87`, `:1196-1201`).
- **Repos.** Prepare does not clone. The agent runs `multica repo checkout`. That calls the daemon's local `POST /repo/checkout` with the task token (`D/health.go:180-181`, `:453`). The daemon checks the workspace repo allowlist (`D/daemon.go:4075-4100`) and makes a worktree from a bare-repo cache (`D/repocache/cache.go:391-450`).
- **Agent environment** (`D/daemon.go:9089-9153`):
  - `MULTICA_TOKEN` (always the task token, never the daemon's credential), `MULTICA_SERVER_URL`, `MULTICA_DAEMON_PORT`, `MULTICA_WORKSPACE_ID`, `MULTICA_AGENT_ID`, `MULTICA_TASK_ID`.
  - `MULTICA_CLI_PATH`, prepended to `PATH` (`D/task_cli.go:9-17`).
  - Then the agent's `custom_env` minus a blocklist (`D/daemon.go:11363-11387`).

### 1c. Run and supervise the agent CLI

- **Argv.**
  - Fixed flags: `-p --output-format stream-json --input-format stream-json --verbose --permission-mode bypassPermissions --disallowedTools AskUserQuestion`.
  - Optional: `--strict-mcp-config`, `--model`, `--effort`, `--max-turns`, `--resume <prior session>`, the agent's `custom_args`, `--settings`, `--mcp-config` (`A/claude.go:1181-1238`).
  - There is no `--append-system-prompt`. The brief reaches Claude only through `CLAUDE.md` (`A/claude.go:1215-1218`).
- **Stdin.**
  - The prompt is one stream-json `user` message (`A/claude.go:1241-1262`).
  - Permission `control_request`s are always answered "allow" (`A/claude.go:385-415`).
  - Hooks inject follow-up comments (`A/claude_supplement.go:22-234`).
- **Limits.** An optional absolute timeout (`D/config.go:37`). An idle watchdog, 2 h by default (`D/config.go:66`, `D/daemon.go:10276-10304`).
- **Cancel.** Close stdin, send SIGTERM to the process group, wait 5 s, then SIGKILL (`A/claude.go:272-287`, `A/proc_other.go:57-80`).
- **Resume fallback.** A failed resume is retried once as a fresh session (`D/daemon.go:9519-9570`).

### 1d. Report back

- **Messages.** stream-json events become typed task messages: text, thinking, tool_use, tool_result and error (`A/claude.go:555-645`, `D/daemon.go:10312-10523`).
- **Usage.** Per-model token counts are taken from the `result` event's `modelUsage` (`A/claude.go:343-363`). The wire shape is `{provider, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens}` (`D/types.go:314-319`).
- **Status.** A `result` event means completed; anything else fails (`A/stream_json_result.go:60-140`, `D/daemon.go:6672-6714`).
- **Session.** It is pinned on the first event that carries one, and again on complete/fail (`D/daemon.go:10423-10434`). Resume already does nothing in our pods: Claude Code keeps session state in HOME, and the pod dies with its HOME (`deploy/SANDBOX.md:76-77`).
- **The final result is a comment the agent posts.** The brief says "Final results MUST be delivered via `multica issue comment add` … The user does NOT see your terminal output" (`E/runtime_config_sections.go:959-963`). The server has a fallback for an agent that posts nothing: it turns the `/complete` output into a comment (`server/internal/service/task.go:4990-5008`).
- **The prompt has two parts.**
  - The brief opens "Use the `multica` CLI to interact with the platform" (`E/runtime_config_sections.go:44-51`) and lists the core commands (`:266-281`).
  - The per-turn message starts "Start by running `multica issue get <id>`" (`D/prompt.go:398`). Comment, chat, autopilot and quick-create runs each have their own variant (`D/prompt.go:414-983`).

### What a daemon-less pod must still do, and what it can drop

| Must keep | Can drop (one task per pod; the manager claims) |
| --- | --- |
| start, messages, usage, session, status poll, cancel-ack, complete/fail | register, heartbeat, token renewal, workspace sync, runtime profiles, agent probing, auto update, GC, orphan recovery |
| Brief and per-turn prompt (rewritten for MCP, not the CLI) | Batch claim, wake socket, task slots, the env-root reuse and locking |
| Skills written, MCP config built | The environments supervisor (the manager answers it already, `internal/multica/daemonapi.go:372-379`) |
| Agent spawn with the task's env, cancel, idle watchdog | Resume (nothing survives the pod) |
| Event mapping, usage | Repo cache and `/repo/checkout` (the gateway's git proxy replaces them, `.scratch/full-path-and-gateway/plan.md` PR4) |

What would be lost without a replacement:
- mid-run supplements, which depend on Claude-specific hooks;
- the Remote MCP broker and plugin-hook MCP (inferred: already broken behind the manager, see 1a);
- the rate-limit reports;
- the context receipt (optional).

The qoder bridge runs with only register, heartbeat, claim, start, session, messages, usage, status, cancel-ack and complete/fail (`server/internal/qoderruntime/bridge.go:179-422`, `:498`, `:896`; `events.go:160`; `usage.go:97`). It refuses skills, custom env and MCP outright (`prompt.go:23-30`). That makes it the floor: the server accepts a runner that does only this much.

## 2. ACP and Claude Code

### State of the spec

Read 2026-12-06 from https://github.com/agentclientprotocol/agent-client-protocol and https://agentclientprotocol.com.

- **Releases.** Spec `v1.22.0` and schema `schema-v1.35.0`, both 2026-11-23 (`gh api …/releases`, checked).
- **Versions.** The wire version is v1 (`protocolVersion: 1`). v2 is in Preview at `schema-v2.0.0-beta.4` and is "not frozen" (https://agentclientprotocol.com/protocol/v2/migration). v2 drops client fs/terminal, `session/load` and `session/set_mode`.
- **Transport.** JSON-RPC 2.0, newline-delimited over stdio, with the client spawning the agent (https://agentclientprotocol.com/protocol/v1/transports). HTTP/WebSocket is still a Draft RFD (https://agentclientprotocol.com/rfds/streamable-http-websocket-transport).
- **Governance.** Zed and JetBrains run it jointly (https://agentclientprotocol.com/community/governance). Only a Completed RFD is a stability commitment (https://agentclientprotocol.com/rfds/about).

### What ACP v1 covers of section 1

| Need (section 1) | ACP v1 | Status |
| --- | --- | --- |
| Start with cwd and MCP servers | `session/new {cwd, mcpServers}`; stdio required, `http` and `sse` optional, advertised in `mcpCapabilities` | stable |
| Agent process env (`custom_env`, `MULTICA_*`) | none: `session/new` carries no env. The client must set it when it spawns the agent (inferred from the schema). | gap |
| Workdir files (brief, skills, settings) | none: the client writes them before `session/new` | gap |
| Prompt, streamed messages and tool calls | `session/prompt` → `{stopReason}`; `session/update` (message and thought chunks, `tool_call`, `tool_call_update`, `plan`) | stable |
| Usage | `usage_update {used, size, cost}` (context tokens and cost). Per-turn token counts only in `PromptResponse.usage` (https://agentclientprotocol.com/rfds/end-turn-token-usage, Draft). | partial |
| Cancel | `session/cancel` notification | stable |
| Resume | `session/load` (replays history), `session/resume` | stable |
| Permissions | `session/request_permission`. A headless client answers with an `allow_*` option; there is no auto-approve flag. | stable |
| Model | `session/set_config_option`, category `model` (https://agentclientprotocol.com/protocol/v1/session-config-options) | stable |
| Mid-run follow-up comment | none inside a turn | gap |
| Auth | `initialize.authMethods` + `authenticate` | stable |

### Claude Code's adapter

https://github.com/agentclientprotocol/claude-agent-acp. The old `zed-industries/claude-code-acp` redirects here.

- **Release.** npm `@agentclientprotocol/claude-agent-acp`, v0.115.0, released 2026-12-04T20:42Z (checked with `gh`). It releases every few days.
- **What it is built on.** `@anthropic-ai/claude-agent-sdk` 0.3.333 and `@agentclientprotocol/sdk` 2.12.0. The SDK spawns the `claude` CLI. `CLAUDE_CODE_EXECUTABLE` points it at our own CLI, which must be Claude Code 2.1.328 or newer.
- **Transport.** stdio only. It serves v1, or v2 in Preview.
- **What it implements.** All the stable v1 session methods, plus `loadSession`, `mcpCapabilities {http, sse, acp}`, resume, list and fork. The model is a config option. It reports `usage_update` with `cost = total_cost_usd` and fills the unstable `PromptResponse.usage`.
- **Settings.** It loads settings and CLAUDE.md with `settingSources: ["user","project","local"]`.
- **Open gaps that matter here** (checked open on 2026-12-06):
  - #883: a stdio MCP server passed in `session/new` never reaches the model (last updated 2026-08-19). Not known whether HTTP servers are affected.
  - #1489: no way to choose a session's starting permission mode. Workaround (inferred): `permissions.defaultMode` in a settings file in the image. `bypassPermissions` is refused as root unless `IS_SANDBOX` is set; our pod user is not root (`USER 1001:2000`, `deploy/Dockerfile.pod:153`).
  - #1056: `settings.model` silently overrides the session's model.
  - #390: usage counts are per turn. That is harmless for one task, one turn.
  - #1343: `@` imports in CLAUDE.md are not expanded.

### Other ACP-related facts

- **The CLI has no ACP mode.** Claude Code v2.1.337 (2026-12-04) has no ACP mode, and its CHANGELOG never mentions ACP (https://github.com/anthropics/claude-code/blob/main/CHANGELOG.md).
- **opencode ships an ACP agent in-tree.** The pod's second agent has `packages/opencode/src/acp/` at tag `v1.19.5` of https://github.com/anomalyco/opencode (formerly sst/opencode; tree checked with `gh`). The command name `opencode acp` is inferred. One ACP client would therefore drive both of the pod's agents (`deploy/SANDBOX.md:86-88`).
- **Go.** The only maintained Go SDK is https://github.com/coder/acp-go-sdk v0.20.0 (2026-11-18). It is from Coder, pre-1.0, speaks v1 only at schema 1.34.1, and covers both client and agent roles. The ACP organisation ships no Go SDK.
- **The alternative without ACP.** Drive `claude -p --input-format stream-json --output-format stream-json`, as Multica's daemon does today (`A/claude.go:1181-1238`, https://code.claude.com/docs/en/headless). It has the same capabilities with no Node adapter. It is Claude-only and uses Claude's own wire format.

### Where ACP would run

ACP has only stdio, and `session/new` carries no environment, so the process that spawns the agent must be in the pod and must already hold the task's env. A manager-side ACP client would need two pod-side pieces:
- a relay that dials out (the manager never connects into pods; pods register and call in, ADR 0003);
- a per-task spawn step that takes the env and files.

That relay is most of a runner anyway. The ACP client belongs in the pod.

## 3. An MCP for Multica's operations

- **v0.11 has no issue-tracker MCP.** The only MCP server it serves is the connected-apps gateway at `POST /api/apps/mcp` (`server/cmd/server/router.go:1672-1674`). It serves Streamable HTTP with JSON responses, and its tools are `apps_list`, `apps_search_tools`, `apps_get_tool`, `apps_run_tool` and `apps_request_connection` (`server/internal/connectedapps/gateway.go:20-33`, `:64-120`).
- **That gateway is the pattern to copy.**
  - It authenticates with its own task token `mca_` (HMAC, task id + expiry; `server/internal/connectedapps/token.go:20-60`).
  - At claim time, the server mints the token and merges the gateway's `{type: http, url, headers.Authorization}` into the task's `mcp_config` (`server/internal/connectedapps/service.go:268-300`, `server/internal/handler/daemon.go:3099-3115`).
- **The agents use these operations today.** They come from the brief's command list (`E/runtime_config_sections.go:266-281`) and its sections on handoff and mentions (`:613`, `:671`, `:839-849`):
  - read: `issue get`, `issue comment list` (thread-aware), `issue children`, `chat history/thread`, attachment download;
  - write: `issue comment add` (with parent and attachments), `issue create`, `issue update` (fields, parent, status), `issue status`, `issue assign`, `issue wakeup create`;
  - checkout: `repo checkout`;
  - handoff to another agent has two forms, both server-side effects:
    - `issue assign --to <agent>`, which "can start a run" (`:275`);
    - an `[@Name](mention://agent/<id>)` link in a comment, which "enqueues a new run for that agent" (`:849`).
- **A minimal tool set of nine tools.** Each is one REST call, or two, with the task token:

  | Tool | Replaces |
  | --- | --- |
  | `get_issue` | `issue get` |
  | `list_comments(issue, thread?, roots_only?, since?)` | `issue comment list` |
  | `add_comment(issue, body, parent?)` | `issue comment add`; carries mentions, so also handoff by mention |
  | `create_issue` | `issue create` |
  | `update_issue(id, title?, description?, status?, assignee_id?, parent?)` | `issue update`, `status`, `assign`; handoff by assignment |
  | `list_children` | `issue children` |
  | `list_assignees()` | members and agents with ids, so the agent can name a handoff target. The CLI resolves names on the client side (`CLI/cmd_id_resolver.go`). |
  | `get_attachment(id)` | attachment download |
  | `get_chat_history` | `chat history/thread`; chat tasks only |

  Repos leave the tool set: the gateway's git proxy serves clone and push by project. Wakeups, labels, projects and autopilots wait until an agent needs them.
- **Where it lives.** In the gateway, as `gateway/mcp` next to PR4's merge-request tools (`.scratch/full-path-and-gateway/plan.md` PR4).
  - The gateway plan already makes `mat_` the agent's identity there.
  - These tools need no database read: they forward the bearer to Multica's REST API, and Multica enforces scope (`server/internal/middleware/auth.go:100-150`).
  - Putting it inside Multica, as a sibling of `/api/apps/mcp`, would be cleaner upstream. It would also change the fork for the manager's sake, which AGENTS.md rules out.

## 4. Architectures

All three keep Multica's server as the source of truth. Each uses the daemon API for the lifecycle and the REST API, with `mat_`, for agent operations. All three put the Multica MCP in the gateway.

### A. A runner in the pod drives the agent over local ACP (recommended)

Our own Go binary replaces the stock daemon in the pod. Per task it:
1. claims through the manager, as the daemon does now;
2. writes the brief, skills and settings;
3. spawns the ACP agent with the task's env (`claude-agent-acp` with `CLAUDE_CODE_EXECUTABLE`, or opencode's ACP);
4. runs `session/new {cwd, mcpServers: agent's HTTP servers + gateway MCP with Bearer mat_}` and then `session/prompt`;
5. maps `session/update` to `/messages` and usage to `/usage`;
6. polls `/status` and sends `session/cancel` when the task is cancelled;
7. ends with `/complete` or `/fail`.

The calls it makes to the manager are the qoder bridge's subset.

- **Manager.** Almost no change: `serveTask` already relays start, messages, usage, complete and fail for a leased task (`internal/multica/daemonapi.go:371-386`).
  - The core, the store and the HA plan are untouched.
  - HA step 2's check is "kill the leader with a task running; it finishes and its report reaches Multica" (`.scratch/two-services-with-ha/map.md:75`). It still holds: the runner retries plain HTTP calls against the new leader.
- **Pod image.**
  - Removed: the `multica` binary.
  - Added: the runner, the adapter (Node is already in the image, `deploy/Dockerfile.pod:42-49`), and a settings file with `defaultMode: bypassPermissions` (#1489).
- **Gateway.** `gateway/mcp` gets the nine tools.
- **What it uses of Multica's server.**
  - Daemon API: claim, start, session, messages, usage, status, cancel-ack, complete, fail, and skill-bundles/resolve.
  - REST through the MCP.
  - The completion fallback comment, as a safety net.
- **Cost.**
  - We own the brief and the per-turn prompts. Multica's builders are large and change often (`E/runtime_config_sections.go`, `D/prompt.go`).
  - We lose mid-run supplements.

### B. The manager speaks ACP to an agent in the pod

The pod runs a relay that dials out to the manager over a WebSocket authenticated with the pod token. The relay spawns the ACP agent with the env and files the manager sends, and pipes its stdio. The manager runs the ACP client (`coder/acp-go-sdk`) and makes the daemon API calls itself, as the qoder bridge does.

- **Manager.**
  - A new pool implementation, with an ACP client, a session per task and event mapping.
  - The daemon protocol it serves to pods goes away.
  - It holds a live stream per running task. A leader failover breaks every stream, and only `session/resume` through a reconnecting relay could save them (inferred, untested).
- **Pod image.** Relay, adapter and `claude`.
- **Gateway.** The same as A.
- **Against.**
  - ACP has no remote transport yet.
  - The relay still has to spawn with the env and write the files, so it is a runner without the reporting.
  - HA becomes harder.

### C. A runner in the pod drives `claude -p` stream-json

The same as A, with stream-json in place of ACP. It reuses the argv that is proven in our pods (`deploy/SANDBOX.md:58-77`, `A/claude.go:1181-1238`).
- **For.** No Node adapter, no adapter release churn, and usage straight from `modelUsage`.
- **Against.**
  - Claude-only: opencode needs its own driver, or keeps the stock daemon.
  - Mid-run supplements would still need Claude's hook protocol.

| | A: pod runner + ACP | B: manager + ACP | C: pod runner + stream-json |
| --- | --- | --- | --- |
| Manager change | none to small | large (new pool) | none to small |
| HA step 2 | unaffected | live streams break on failover | unaffected |
| Agents covered | Claude (adapter), opencode (native ACP) | same as A | Claude only |
| New pod parts | runner, adapter | relay, adapter | runner |
| Maturity risk | adapter gaps (#883, #1489, #1056) | adapter gaps plus a remote transport we invent | low (Multica runs this today) |
| Fallback | swap the driver for C behind one interface | none cheap | n/a |

### Recommendation

Take A. Keep C as the fallback behind the same runner interface.

- The manager keeps its shape (ADR 0008's two sides) and its HA plan.
- The runner is the only new long-lived piece in the pod, and it is about the size of the qoder bridge (`server/internal/qoderruntime/*.go`, about 3,000 lines without tests, measured with `wc -l`).
- ACP over local stdio is ACP's stable case, and one client covers both of the pod's agents.
- Build the MCP first and on its own. It is useful with the stock daemon too, and it is the piece the operator named.

Sequence, each step ending in a check:

1. **ACP prototype** (below). It decides between A and C.
2. **The gateway MCP's nine tools.** Check: real Claude Code under the stock daemon calls `get_issue` and `add_comment` through `gateway/mcp`, after the MCP is bound to the agent in Multica. Open question: how the per-task bearer gets into a static agent `mcp_config`. Claude Code's `${VAR}` expansion of `MULTICA_TOKEN` in `--mcp-config` headers is unconfirmed. Otherwise the runner sets the header itself.
3. **The runner for issue tasks only.** Check: an e2e scenario passes with no `multica` binary in the image.
4. **Then** chat, comment-trigger and autopilot prompts; opencode; an ADR that supersedes the daemon-in-the-pod parts of ADR 0003 and SANDBOX.md.

### First verifiable step

Run a throwaway prototype in the kind namespace, from the pod image with `@agentclientprotocol/claude-agent-acp@0.115.0` added. The client is a Go program of about 150 lines on `coder/acp-go-sdk` v0.20.0. It goes through `initialize` → `session/new {cwd, mcpServers: [http mcp-echo]}` (mcp-echo is from gateway PR2) → `session/prompt "call echo with X"` → read `session/update` until `stopReason`. The LLM is a fake Anthropic endpoint that scripts one `tool_use` of `mcp__mcp-echo__echo` and then `end_turn`, or a real key in a manual run.

It passes when all of these hold:
- mcp-echo logs the call;
- a `tool_call` and a `usage_update` arrive;
- a second run cancelled mid-turn ends with `stopReason: cancelled` and leaves no `claude` process;
- all of it runs as the pod's unprivileged user, with a read-only root and no egress except the endpoint.

Run the same prompt through `claude -p` stream-json as the baseline. It answers #883 for HTTP servers, #1489 under the settings workaround, and whether the adapter needs network access of its own.

## Answers to the map's fog

- **What Multica still is.** The source of truth, reached through its server API. The daemon API carries the task lifecycle and the REST API carries the agent's operations, with no change to the server.
- **What the daemon does that we would own.** The lifecycle calls, the workdir (brief, skills, MCP config), spawn, cancel and watchdog, event and usage mapping (section 1). Claim stays with the manager. Resume and the repo cache go.
- **ACP's maturity, and who speaks it.**
  - v1 is stable, but Claude Code speaks it only through a fast-moving adapter with open headless gaps.
  - ACP is stdio-only, so a pod-side runner speaks it, not the manager.

## Biggest unknowns

1. **Whether the adapter works headless in our locked pod:** HTTP MCP from `session/new`, the starting permission mode, the model override, egress. The prototype answers this.
2. **Getting the per-task `mat_` into the MCP config,** and whether every needed operation is open to a task token. Human-only endpoints refuse it (`server/internal/middleware/auth.go:100-109`).
3. **Owning the brief and the prompts in place of Multica's builders,** and the features lost: mid-run supplements, Remote MCP and plugin hooks, rate-limit reports. This decides how close agent behaviour stays to stock Multica.
