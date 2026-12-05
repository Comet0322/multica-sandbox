# Without the Multica CLI: the manager drives the agent itself

Recorded 2026-12-06 (operator). Not started; comes after `.scratch/full-path-and-gateway/`.

## Goal

The pod no longer runs Multica's daemon and CLI. The manager drives Claude Code in the pod directly, through ACP (the Agent Client Protocol) or an implementation of our own, and the agent does what it needs from Multica (issues: read, comment, change status; hand a task to another agent; and the like) through an MCP server instead of the `multica` CLI.

## Notes

- Today the stock daemon in the pod claims through the manager, runs the agent CLI with stream-json, and the agent calls Multica with the `multica` CLI and its task token (`deploy/fake/fake-claude`, `deploy/SANDBOX.md`).
- The gateway of `.scratch/full-path-and-gateway/` already resolves a task token to task, issue, project and member, and serves an MCP; the Multica MCP may belong beside it, not in the manager.

## Decisions so far

- Research (issue 01, [research.md](research.md)): a pod-side runner drives the agent over local ACP and reports through the daemon-protocol subset the manager relays; the Multica MCP lives in the gateway; stream-json is the fallback.

## Fog

- What Multica still is: the source of truth reached through its server API, with only the daemon and CLI replaced, or less than that.
- What the daemon does that the manager would then own (claim, start, messages, usage, cancel, resume, skills and MCP materialization, workdir and repo cache).
- ACP's maturity for Claude Code, and whether a pod-side adapter or the manager speaks it.
