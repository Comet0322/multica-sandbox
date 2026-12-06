# Changelog

The sandbox gateway is versioned on its own (`gateway/vX.Y.Z`), apart from
the manager.

## Unreleased

## v0.1.0 - 2026-12-06

Released with sandbox-manager v0.1.0, the first version taken into the
company. (A `gateway/v0.1.0` cut earlier the same day with a manager v0.2.0
that was never deployed was withdrawn; this is not it.)

- Fixed: a push's options (`git push -o`) reached GitLab unchecked, so
  `-o merge_request.create -o merge_request.target=<branch>
  -o merge_request.merge_when_pipeline_succeeds` had GitLab, as the
  gateway's user, open a merge request into any branch and merge it once
  its pipeline passed. The gateway now reads them with the ref updates and
  refuses every push that carries one (`[remote rejected] … (sandbox
  gateway: push options (git push -o) are refused: …)`); merge requests go
  through the MCP.

- The members' keys come from a table an administrator keeps (email to
  LiteLLM key), which the gateway reads read-only on every LLM call:
  `GATEWAY_KEYS_DATABASE_URL_FILE`, `GATEWAY_KEYS_TABLE`,
  `GATEWAY_KEYS_EMAIL_COLUMN`, `GATEWAY_KEYS_KEY_COLUMN`. Removed: the
  gateway's own sealed key table and its migration, `GATEWAY_DATABASE_URL_FILE`,
  `GATEWAY_SEAL_KEY_FILE`, and `sandbox-gateway key set` / `key delete`
  (README, "The members' keys"). Nothing to migrate: no gateway was deployed.
- An LLM call's audit line carries `content_type`, the answer's media type:
  `text/event-stream` shows a streamed answer.
- `deploy/locked` maps members to GitLab users by username
  (`GATEWAY_GITLAB_USER_MATCH=username@dev.test`), as the company's GitLab
  does (usernames are the emails' local parts); the `locked` scenario's
  GitLab users have no public email, so it proves that mapping.

- An agent's Multica task token (`mat_`) identifies its task, issue, project
  and the member behind it, read from Multica v0.11's database read-only.
- The policy: an unknown token, an ended task, a task with no member, and a
  member whose key the gateway does not hold are denied, each with its
  reason.
- `/llm/…` forwards, path-transparent, to the one LLM upstream
  (`GATEWAY_LLM_UPSTREAM`, LiteLLM) with the member's virtual key as the
  bearer in place of the token, streaming the answer; one JSON audit line
  per call (`path`, `model`, `status`). The per-provider routes
  `/llm/anthropic/` and `/llm/openai/` and their settings
  `GATEWAY_ANTHROPIC_UPSTREAM`, `GATEWAY_OPENAI_UPSTREAM` are gone
  (`.scratch/full-path-and-gateway/llm-gateway.md`).
- The key database of its own, one key per member email (the member's
  LiteLLM virtual key), sealed with AES-256-GCM, migrated at start;
  `sandbox-gateway key set -email E -key-file F` and `key delete -email E`.
  The table changed in place from one key per member and provider: no key
  database was ever kept, so there is nothing to migrate.
- A project's repositories (`project_resource` rows of type `github_repo`)
  are read into the task's facts; the policy lets a task clone and fetch
  only those of its issue's project, push only branches under `agent/` (no
  deletes, no tags), and gives a task with no issue or no project no git.
- `/git/<project path>.git/…`: git smart-HTTP proxied to GitLab with the
  gateway's token, the task token as the HTTP password; a push's ref
  updates are decided before it is forwarded and a refusal shows as
  `[remote rejected] <ref> (<reason>)`. One audit line per call.
- `/mcp`: an MCP server (Streamable HTTP, JSON) with
  `create_merge_request`, `get_merge_request` and `get_pipeline_status`,
  under the same repository rule. One audit line per tool call.
- New settings `GATEWAY_GITLAB_URL`, `GATEWAY_GITLAB_TOKEN_FILE`,
  `GATEWAY_GITLAB_REPO_HOST`; the Multica role needs `SELECT` on
  `project_resource` too.
- CI no longer lets an agent out: the projects' CI config comes from a
  protected project of its own (`ci_config_path`), whose jobs on `agent/`
  branches and their merge requests wait for a member's manual start; the
  new setting `GATEWAY_GITLAB_CI_CONFIG_PROJECTS` names those projects, and
  the gateway refuses every push and merge request to them (README, "CI").
- Git needs the member's own rights in GitLab as well as the repository in
  the issue's project: Reporter or higher to clone, fetch and read MRs and
  pipelines, Developer or higher to push and open an MR. Looked up for every
  request with the gateway's token, never cached; the member's GitLab user
  is found by public email or by `username@<domain>`
  (`GATEWAY_GITLAB_USER_MATCH`). The token is one non-admin user's personal
  access token (dev: `sandbox-gateway-bot`, Maintainer) in place of the
  group access token; default branches: no one may push.
- A merge request's description ends with the requester (name and email)
  and the Multica issue, linked with `GATEWAY_MULTICA_APP_URL`. The Multica
  role needs `SELECT` on `workspace` too.
- The MCP audits every request of a known task, not only tool calls: one
  line with its `method` (`initialize`, `tools/list`, …), so an agent CLI
  that connects and lists the tools without calling one shows too.
- Compatibility: Multica v0.11 (`security/v0.11.0`), Go 1.27.4, Postgres for
  the key database, GitLab CE 19.5.8 (`deploy/gitlab/`), LiteLLM v1.110.2
  (`ghcr.io/berriai/litellm-database`, `deploy/locked/`).
