Type: research
Status: resolved

# What replacing Multica's daemon and CLI takes

Research only, no code. Answer in `.scratch/without-multica-cli/research.md`:

1. Everything the stock v0.11.0 daemon and the `multica` CLI do for a task, with file references in `../multica` (`security/v0.11.0`), grouped into: talk to Multica's server, prepare the workdir (skills, MCP config, repos), run and supervise the agent CLI, report back (messages, usage, status, session resume).
2. ACP (Agent Client Protocol): the spec's state, what it covers of item 1, how Claude Code speaks it today (the adapter, its version and gaps), and where it would run (in the pod beside Claude Code, the manager speaking ACP over a connection to it).
3. The MCP for Multica's operations: does Multica v0.11 already ship an MCP server or an API surface for it; which operations the agents use today (from the CLI's commands and the daemon's prompt); what a minimal tool set is.
4. Two or three architectures with what each changes in the manager, the pod image, and the gateway, and what of Multica's server it still relies on; a recommendation and the first verifiable step.

## Answer

Multica's server stays the source of truth: the task lifecycle through its daemon API, the agent's operations through REST with the `mat_` task token. Only the daemon and CLI go. Recommended: our own runner in the pod replaces the daemon and drives the agent over ACP on local stdio (Claude Code through `claude-agent-acp` v0.115.0; opencode has ACP built in). It reports through the daemon-protocol subset the manager already relays, so the manager and the HA plan keep their shape. Fallback: `claude -p` stream-json behind the same runner. The Multica MCP (nine tools, task token as bearer, forwarded to REST) lives in the gateway. First step: an ACP prototype in kind against an HTTP MCP and a fake LLM endpoint. Full answer: [research.md](../research.md).
