# The gateway holds the LLM and git credentials; the manager still holds none

A locked sandbox reaches no network but a package proxy and one gateway. The agent in it still needs an LLM, and later git and a merge-request MCP, each with credentials it must never see. [ADR 0002](0002-no-git-or-llm-credentials-in-the-manager.md) keeps those credentials out of the manager, and that stays.

The credentials live in the sandbox gateway, a service of its own in `gateway/` (Go module `sandbox-gateway`, which requires neither the manager's module nor Multica's). An agent proves who it is with its Multica task token (`mat_`), which the stock daemon already hands it as `MULTICA_TOKEN`: the gateway hashes it as Multica does, reads Multica's database read-only, and finds the task, its issue and project, and the member Multica authorizes the run as (`agent_task_queue.originator_user_id`; see `.scratch/full-path-and-gateway/identity.md`). A pure policy decides each request from those facts. For an LLM call, the gateway swaps the token for that member's own key, which it keeps in a database of its own, sealed with a key only it holds. Multica is not changed.

The token names one task and dies with it: Multica deletes it when the task ends and it expires after 24 hours. So a sandbox needs no credential of its own, and a token leaked from an ended task opens nothing.

## Considered options

- **Identify the agent by its pod address** (the sandbox service's `GET /v1/resolve`, then the manager's inventory for the task). Works without Multica's database, but chains two services and a pod's address to a task; the token was proved to carry the task by itself, so this stays the fallback.
- **Keep the keys in Multica** (a key per member there). Multica has no such field; adding one changes Multica, which the gateway must not need.
- **Put the gateway in the manager.** Reverses ADR 0002 and gives the dispatcher's process every member's key.

## Consequences

- The gateway needs a read-only role on Multica's database (`task_token`, `agent_task_queue`, `issue`, `"user"`, `project_resource`), and so depends on Multica's schema; the queries are pinned by tests against v0.11.
- A task Multica attributes to no member (a legacy autopilot trigger without a creator, an owner fallback) gets no LLM and no git.
- git reaches only the repositories the project of the task's issue lists, and a push only branches under `agent/`; a task with no issue or no project gets no git. The gateway's GitLab token can reach every project of its group, so GitLab's own protected branches stay on as a second line.
- Every member who uses agents needs a key in the gateway's key source. Changed on 2026-12-06 (`.scratch/company-v0.1.0/plan.md`, decision 3): the source is a table an administrator keeps (email to key), which the gateway only reads; the gateway's own sealed table, its seal key and `sandbox-gateway key set` are gone. The table's protection is the database's grants.
