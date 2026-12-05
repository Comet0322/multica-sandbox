Type: findings
Status: done (2026-12-06), PR3 prototype

# From a task token to the member behind the task

Question (plan, PR3): can the gateway find, from the agent's Multica task
token, (a) the task, (b) its issue and the issue's project, and (c) the
member behind the task, for every kind of task Multica v0.11 queues?

Answer: yes, with one read-only query for every kind. No fallback to the pod
address (`/v1/resolve`) is needed.

## How the token works (Multica `security/v0.11.0`)

- At claim, the server mints `mat_` + 40 hex characters
  (`internal/auth/jwt.go`, `GenerateAgentTaskToken`) and stores only its
  SHA-256 in hex: `task_token.token_hash` (migration 108), bound to
  `task_id`, `agent_id`, `workspace_id`, `user_id` and `expires_at` (claim +
  24 h). The claim response carries the token to the daemon.
- The daemon puts it in the agent's environment as `MULTICA_TOKEN`, next to
  `MULTICA_TASK_ID` (`internal/daemon/daemon.go`,
  `taskMulticaEnvironment`). The agent sends it as `Authorization: Bearer`.
- The server checks it by hashing and looking up an unexpired row
  (`internal/middleware/auth.go`, `GetTaskTokenByHash`).
- When a task completes, fails or is cancelled the server deletes its tokens
  (`DeleteTaskTokensByTask`, best effort). The kind database held 5 stale
  rows of failed tasks whose tokens were not deleted, all expired.

`task_token.user_id` is the runtime's owner (the pool bot here), **not** the
member behind the task. The gateway must not use it.

## The member behind a task

Multica stamps the member on the task at enqueue, for every kind, through its
attribution resolver (`internal/attribution`, MUL-4302 and MUL-6951):

| Column | Meaning |
| --- | --- |
| `originator_user_id` | The human Multica authorizes the run as. NULL when no human authorized it. |
| `accountable_user_id` | The human accountable for audit; equals the originator when that is set (a CHECK enforces it), and may name the rule publisher or the agent owner when it is NULL. Multica: "never consulted for authorization". |
| `originator_source` | How it was resolved: `direct_human`, `delegation`, `comment_source`, `trigger_owner`, `rule_owner`, `owner_fallback`, `unattributed`. |
| `initiator_user_id` | Chat only: who sent the message (may be an agent in a fan-out). |

The gateway uses `originator_user_id`: spending a member's key is an
authorization, and Multica's own authorization reads only that column. Kinds:

| Kind of task | `originator_source` | Member | Proved live |
| --- | --- | --- | --- |
| Issue assignment by a member | `direct_human` | the member who assigned it | yes |
| Comment by a member (reply or @mention) | `direct_human` | the commenter | yes |
| Chat | `direct_human` | the sender | yes |
| Autopilot run now | `direct_human` | the member who clicked | yes |
| Autopilot schedule or webhook | `trigger_owner` | the trigger's `created_by` | yes (webhook) |
| Agent mentions agent, sub-issue, stage wakeup | `delegation` | copied from the parent task | no: code only |
| Assignee reacts to an agent's comment | `comment_source` | through `comment.source_task_id` | no: code only |
| Retry | as the original | inherited | no: code only |
| Rerun, quick-create | `direct_human` | the member who acted | no: code only |
| Legacy autopilot trigger without `created_by` | `rule_owner` | **none** (accountable = rule publisher) | no: code only |
| Nothing resolved | `owner_fallback` or `unattributed` | **none** (accountable = agent owner) | no: code only |

The last two rows give no member, so the gateway denies them (decision 2: no
member, no LLM and no git). Using `accountable_user_id` instead would serve
them with the rule publisher's or the agent owner's key; that is a choice for
the operator, not made here.

## The query (gateway/multica)

```sql
SELECT q.id, tt.workspace_id, q.status, tt.expires_at > now(),
       q.issue_id, i.project_id, u.email
FROM task_token tt
JOIN agent_task_queue q ON q.id = tt.task_id
LEFT JOIN issue i ON i.id = q.issue_id
LEFT JOIN "user" u ON u.id = q.originator_user_id
WHERE tt.token_hash = encode(sha256('mat_…'), 'hex')   -- hashed by the gateway
```

- No row: the token names no task (random, or the task ended and its token
  was deleted).
- Live: `status` in (`dispatched`, `running`) and the token unexpired.
  Anything else is ended.
- Project: the issue's `project_id`. A chat session and an autopilot also
  carry a `project_id` (`chat_session.project_id`, `autopilot.project_id`);
  a run-only autopilot or a chat has no issue and so no project here. Whether
  those should count for git is PR4's call.
- The connection sets `default_transaction_read_only=on`; a role with
  `SELECT` on `task_token`, `agent_task_queue`, `issue` and `"user"` is all
  it needs.

## Live proof (kind, 2026-12-06)

`identity-proto.sh` (next to this file) ran a manager by hand, had a member
who is not the runtime owner (`gw-member@dev.test`) start one task of each
kind on an agent that sleeps 900 s, read each live agent's `MULTICA_TOKEN`
and `MULTICA_TASK_ID` from `/proc` in its pod, and resolved the five tokens:

```
   token   | same_task |       kind       |    source     | status  | unexpired | issue | project |       member       |   token_user_id   |     initiator      |    accountable
 mat_ea27… | t         | issue_assignment | direct_human  | running | t         | t     | t       | gw-member@dev.test | pool-bot@dev.test |                    | gw-member@dev.test
 mat_5e84… | t         | comment          | direct_human  | running | t         | t     | f       | gw-member@dev.test | pool-bot@dev.test |                    | gw-member@dev.test
 mat_5780… | t         | chat             | direct_human  | running | t         | f     | f       | gw-member@dev.test | pool-bot@dev.test | gw-member@dev.test | gw-member@dev.test
 mat_0993… | t         | autopilot_run    | direct_human  | running | t         | f     | f       | gw-member@dev.test | pool-bot@dev.test |                    | gw-member@dev.test
 mat_859e… | t         | issue_assignment | trigger_owner | running | t         | t     | t       | gw-member@dev.test | pool-bot@dev.test |                    | gw-member@dev.test
```

`same_task`: the token's task is the `MULTICA_TASK_ID` beside it. After the
tasks were cancelled, no `task_token` row was left for any of them.
