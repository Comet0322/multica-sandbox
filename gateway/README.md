# sandbox-gateway

The one service an agent in a locked sandbox may reach (besides a package
proxy). It gives the agent an LLM with the key of the member behind its task,
git clone and push on the repositories of its task's project, and an MCP
server to open merge requests and read CI status. Why it, and not the
manager, holds the credentials:
[ADR 0010](../docs/adr/0010-the-gateway-holds-the-credentials.md).

## How it decides

The agent's credential is its Multica task token (`mat_…`, `MULTICA_TOKEN` in
its environment). For each call the gateway:

1. hashes the token and reads Multica's database, read-only: the task, its
   issue and the issue's project, the project's repositories, and the member
   Multica authorizes the run as (`multica/`; the query and why:
   `.scratch/full-path-and-gateway/identity.md`);
2. for an LLM call, reads that member's LLM key from a table an
   administrator keeps (`keys/`, below "The members' keys"): one row per
   member email, the member's LiteLLM virtual key;
3. asks the policy (`policy/`, a pure function), which denies an unknown
   token (401), an ended task, or a task with no member (403), then applies
   the rules of the kind of call, each denial with its reason:
   - LLM: the gateway must hold the member's key;
   - git read (clone, fetch) and the MCP's reads: the repository must be one
     the project of the task's issue lists, and the member must be Reporter
     or higher on it in GitLab (below). A task not on an issue (a chat, a
     run-only autopilot) or on an issue in no project gets no git;
   - push: the same with Developer or higher, the repository must not be
     one that holds the projects' CI configuration
     (`GATEWAY_GITLAB_CI_CONFIG_PROJECTS`), and
     every ref it updates must be a branch under `agent/`; deleting a ref,
     pushing a tag and push options (`git push -o`, which GitLab carries
     out as the gateway's user: `merge_request.create`,
     `merge_request.target`, `ci.variable`, …) are refused;
   - opening a merge request: the same rules as a push, from a branch
     under `agent/`, into the project's default branch. Its description
     ends with the gateway's own line: `Requested by <name> (<email>) in
     Multica issue [ENG-12](<GATEWAY_MULTICA_APP_URL>/<workspace>/issues/ENG-12);
     opened by the sandbox gateway for task <task>`;
4. forwards the call with the gateway's credential in place of the token
   (the member's LLM key, or the gateway's GitLab token) and streams the
   answer back (`llm/`, `git/`, `mcp/` with `forge/`).

| Path | Upstream | Agent's token in | Put in |
| --- | --- | --- | --- |
| `/llm/…` | `GATEWAY_LLM_UPSTREAM` + `…` (LiteLLM; any path, the gateway does not read the format) | `Authorization: Bearer` or `x-api-key` | the member's key, `Authorization: Bearer` (no `x-api-key`) |
| `/git/<project path>.git/…` | `GATEWAY_GITLAB_URL/<project path>.git/…` (`info/refs`, `git-upload-pack`, `git-receive-pack`) | the HTTP Basic password (any user name) | the GitLab token, Basic |
| `POST /mcp` | GitLab's API | `Authorization: Bearer` | the GitLab token, `PRIVATE-TOKEN` |
| `GET /healthz` | | | |

### The agent's side

- LLM: `OPENAI_BASE_URL=http://<gateway>/llm/v1` with
  `OPENAI_API_KEY=$MULTICA_TOKEN`; an Anthropic-style client
  (`ANTHROPIC_BASE_URL=http://<gateway>/llm`) works where LiteLLM serves
  `/v1/messages`. The pod's template can set the base URL, not the key: the
  token is per task, so the agent (or its CLI's key helper) reads it from
  `MULTICA_TOKEN`.
- git: a credential helper that answers with the token, so the token stays
  out of remote URLs, `.git/config` and the process list:

  ```sh
  git config --global credential.http://<gateway>.helper \
    '!f() { echo username=task; echo "password=$MULTICA_TOKEN"; }; f'
  git clone http://<gateway>/git/<group>/<project>.git
  git push origin HEAD:agent/<name>
  ```

  A refused push shows `! [remote rejected] main -> main (sandbox gateway:
  only branches under agent/ may be pushed, not refs/heads/main)`; any other
  refusal shows `remote: sandbox gateway: <reason>`.
- MCP: an HTTP server `http://<gateway>/mcp` with the header
  `Authorization: Bearer $MULTICA_TOKEN`. Tools, each taking `repo`, the
  GitLab project path of the clone URL:
  - `create_merge_request` `{repo, source_branch, title, description?}`:
    from a branch under `agent/` into the default branch;
  - `get_merge_request` `{repo, iid}`: state, merge status, branches, head
    pipeline;
  - `get_pipeline_status` `{repo, branch | merge_request_iid}`: the latest
    pipeline and its jobs' status.

  A denial or a GitLab error is a result with `isError` and the reason.
  Streamable HTTP, each POST one JSON-RPC message answered with JSON; no
  event stream, no session.

### The member's own rights in GitLab

A repository in the issue's project is not enough: the member behind the
task (Multica's originator, by email) must also have the right in GitLab,
looked up for every git request and MCP tool call, never cached
(`forge.Target`):

| Request | GitLab role the member needs on the project, inherited included |
| --- | --- |
| clone, fetch, read an MR or a pipeline | Reporter or higher |
| push, open an MR | Developer or higher |

The gateway's GitLab token is one high-privilege user's, not an admin's
(dev: `sandbox-gateway-bot`, Maintainer of the group). What such a token can
use in GitLab 19.5, checked on the dev GitLab 19.5.8 with a Maintainer and
with an Owner of the group:

- the member's role: `GET /projects/:id/members/all/:user_id` gives the
  access level, inherited and invited memberships included, and the user's
  `state`; 404 means no access;
- the user of an email: `GET /users?search=<email>` matches a **public**
  email only (an admin token also matches private ones); no members API,
  `/search?scope=users` or group endpoint shows or matches a private email,
  for a Maintainer or an Owner.

So an email cannot be mapped to a GitLab user reliably without an admin
token, unless something ties them. `GATEWAY_GITLAB_USER_MATCH` names what:

- `email` (default): the active user whose public email (or, for an admin
  token, any email) is the member's email. Every member sets their Multica
  email as their public email in GitLab (Edit profile > Public email; GitLab
  allows only an email the user verified). A member who has not gets
  `no GitLab user matches <email> (the GitLab user's public email)`.
- `username@<domain>`: an email `<name>@<domain>` is the GitLab user
  `<name>`; any other domain maps to no one. Right when GitLab usernames come
  from the company directory (LDAP or SSO) that also gives the emails.

The company's GitLab usernames are the local parts of its emails: deploy
with `username@<the company's email domain>`. `deploy/locked` runs
`username@dev.test`, and the `locked` scenario's GitLab users have no public
email, so the scenario proves that mapping.

A denial names the user and the role: `ana@example.com (GitLab user ana)
has Reporter access to gitlab.example/group/app; a push needs Developer or
higher`. The audit line of a git call carries `gitlab_user` and `access`.

### A project's repositories

Multica records them as `project_resource` rows of type `github_repo`, its
only repository type whatever the forge (its API takes any http(s), ssh or
git URL), with `resource_ref` `{"url": …, "ref"?: …,
"default_branch_hint"?: …}`. The gateway reads each URL as host and path
(`http://gitlab.example/group/app.git`, `git@gitlab.example:group/app.git`
and the like; port, `.git` and case ignored). A request for
`/git/<path>.git` is for the repository `GATEWAY_GITLAB_REPO_HOST/<path>`,
so a project lists a repository the gateway serves when its URL's host is
that name and its path the GitLab project path.

### Audit

Each call writes one JSON line to stdout: `msg` (`llm call`, `git call`,
`mcp call`), `time`, `task`, `member`, `duration_ms`, `reason` for a denial,
and

- LLM: `path` (under `/llm`, no query), `model` (when the body names one),
  `status`, `content_type` (the answer's media type, `text/event-stream` for
  a stream);
- git: `repo`, `op` (`info/refs?service=…`, `git-upload-pack`,
  `git-receive-pack`), `refs` a push updates (`delete <ref>` for a delete),
  `gitlab_user` and `access` (the member's, when looked up), `status`;
- MCP: one line per request (a notification excepted): `method`
  (`initialize`, `tools/list`, …), and for a tool call that ran `tool`,
  `repo`, `result` (`ok`, `denied`, `error`).

Never a body, a token or a key. Errors go to stderr.

## Settings

| Variable | Default | What |
| --- | --- | --- |
| `GATEWAY_LISTEN` | `127.0.0.1:8080` (image: `:8080`) | Address to serve on |
| `GATEWAY_MULTICA_DATABASE_URL_FILE` | required | File holding the Postgres URL of Multica's database. Every transaction on it is read-only; the role needs `SELECT` on `task_token`, `agent_task_queue`, `issue`, `"user"`, `project_resource`, `workspace` |
| `GATEWAY_KEYS_DATABASE_URL_FILE` | required | File holding the Postgres URL of the database with the administrator's key table (below). Every transaction on it is read-only; the role needs `SELECT` on that table only |
| `GATEWAY_KEYS_TABLE` | `llm_key` | The key table, `table` or `schema.table` |
| `GATEWAY_KEYS_EMAIL_COLUMN` | `email` | Its column of the member's email, as Multica has it (compared without case or surrounding space) |
| `GATEWAY_KEYS_KEY_COLUMN` | `key` | Its column of the member's LiteLLM virtual key |
| `GATEWAY_LLM_UPSTREAM` | required | Base URL of the LLM upstream (LiteLLM): `/llm/<path>` goes to `<base>/<path>`. Budgets, rate limits, models, retries and spend are LiteLLM's (`.scratch/full-path-and-gateway/llm-gateway.md`) |
| `GATEWAY_GITLAB_URL` | unset: no `/git/`, no `/mcp` | Base URL of the GitLab the gateway calls |
| `GATEWAY_GITLAB_TOKEN_FILE` | required with `GATEWAY_GITLAB_URL` | File holding the gateway's GitLab token: the personal access token of one user with high rights but no admin (Maintainer or Owner of the agents' projects), scopes `api`, `read_repository`, `write_repository`. It reads members' roles, clones, pushes and opens merge requests. Keep the default branches protected in GitLab too (see below) |
| `GATEWAY_GITLAB_USER_MATCH` | `email` | How a member's email maps to a GitLab user: `email` (the user's public email) or `username@<domain>` (above) |
| `GATEWAY_MULTICA_APP_URL` | unset: no link | Base URL of Multica's web app, for the issue's link in a merge request's description |
| `GATEWAY_GITLAB_REPO_HOST` | `GATEWAY_GITLAB_URL`'s host | The host name Multica's repository URLs give that GitLab |
| `GATEWAY_SANDBOX_RESOLVE_URL` | unset: a token is good from anywhere | The sandbox service's lifecycle API. Set, a request is served only from the sandbox running the token's task: the gateway resolves the caller's address (`GET /v1/resolve`) and compares the task the sandbox manager wrote in the sandbox's metadata (`sandbox-manager/task`). Needs the caller's own pod address, so not behind a proxy or a mesh that hides it |
| `GATEWAY_SANDBOX_RESOLVER_KEY_FILE` | required with the above | File holding a resolver client's key in the sandbox service (`resolver: true`, `resolve_runtimes` the manager's runtimes) |
| `GATEWAY_SANDBOX_CLIENT` | required with the above | The sandbox manager's client name in the sandbox service: only its sandboxes are trusted |
| `GATEWAY_SANDBOX_NAMESPACES` | required with the above | The namespaces the manager's sandboxes run in, comma-separated; each is asked in turn |
| `GATEWAY_GITLAB_CI_CONFIG_PROJECTS` | none | The paths of the projects that hold the agent projects' CI config, comma-separated (dev: `sandbox-dev/ci-config`); no agent may push to them or open a merge request in them (see CI below) |

A read-only role for Multica's database, created by its administrator:

```sql
CREATE ROLE sandbox_gateway LOGIN PASSWORD '…';
GRANT SELECT ON task_token, agent_task_queue, issue, "user", project_resource, workspace TO sandbox_gateway;
```

### The members' keys

An administrator keeps the members' LiteLLM virtual keys in a table of
their own, one row per member: the email Multica has for the member and the
key. The gateway reads it on every LLM call (no copy, no cache: a key the
administrator changes or deletes counts at the next call) and never writes
it. Its role gets `SELECT` on that table and nothing else, so the table's
protection is the database's grants: who may read it, who may change it.
`deploy/company/sql/llm-keys.sql` makes one:

```sql
CREATE TABLE llm_key (email text PRIMARY KEY, key text NOT NULL);
GRANT SELECT ON llm_key TO sandbox_gateway_keys;
```

Any table with those two columns works; name it and them in
`GATEWAY_KEYS_TABLE`, `GATEWAY_KEYS_EMAIL_COLUMN` and
`GATEWAY_KEYS_KEY_COLUMN`. The gateway checks at start that it can read
them and stops, naming the table, when it cannot. A member with no row, or
an empty key, gets `the gateway holds no LLM key for <email>`; two rows for
one email (differing only in case) is an error for that member's calls,
never a guess.

### GitLab beside the gateway

The gateway's token reaches every project its user can, as a Maintainer;
the gateway's policy keeps one task to its project, its member's rights and
`agent/` branches. So, in GitLab:

- protect every default branch so that no one may push it (merge:
  Maintainers): even a gateway bug cannot push `main` with the Maintainer
  token, and work reaches `main` only through a merge request;
- keep deploy credentials in protected CI variables: a pipeline on an
  `agent/` branch does not get them (the locked e2e scenario checks this
  from a job's log);
- gate CI on agent branches (next section);
- a GitLab push rule limiting branch names to `agent/` (Premium) would add
  a second line behind the gateway's own rule.

### CI: nothing an agent pushes runs until a member starts it

The CI runner has the network the sandbox lacks. Without a gate, an agent
gets out through git: it pushes an `agent/` branch whose `.gitlab-ci.yml`
sends data anywhere, or whose test script, which the project's unchanged CI
config runs, does. Before the gate both ran at once in the locked e2e
scenario and reached a listener outside the sandbox. The gate, as GitHub's
Copilot agent does by default (a person approves the workflows of its pull
requests), with nothing beyond a project's own settings:

1. The projects' CI config lives in a project of its own (dev:
   `sandbox-dev/ci-config`), whose default branch no one may push. Each
   agent project names its file there in **Settings > CI/CD > General
   pipelines > CI/CD configuration file**, `<file>@<group>/<project>` (API:
   `ci_config_path`). GitLab then never reads the `.gitlab-ci.yml` a branch
   carries.
2. That config makes every job on a branch under `agent/`, and in a merge
   request from one, `when: manual`:

   ```yaml
   .agent-gate:
     rules:
       - if: $CI_COMMIT_BRANCH =~ /^agent\// || $CI_MERGE_REQUEST_SOURCE_BRANCH_NAME =~ /^agent\//
         when: manual
       - when: on_success
   ```

   Every job `extends: .agent-gate`. The pipeline then shows `manual` until a
   member with the right to run it presses play, after reading what the
   branch changed (a test script included).
3. Pipeline variables are refused (**Settings > CI/CD > Variables >
   Minimum role to use pipeline variables: No one allowed**, API
   `ci_pipeline_variables_minimum_override_role=no_one_allowed`): a push
   option `-o ci.variable=…` could otherwise feed the rules. With it, such a
   push created no pipeline (seen on the dev GitLab 19.5.8).
4. The gateway refuses every push and merge request to the config project
   (`GATEWAY_GITLAB_CI_CONFIG_PROJECTS`), even when a Multica project lists
   it, with the reason `<repo> holds the projects' CI configuration, which no
   agent may change`; clones of it are allowed.

`deploy/gitlab/up.sh` seeds all four; the locked e2e scenario proves that
neither way out runs until a manual start, and that a started job runs the
protected config.

## Run it

```sh
cd gateway
go build ./cmd/sandbox-gateway
GATEWAY_MULTICA_DATABASE_URL_FILE=… GATEWAY_KEYS_DATABASE_URL_FILE=… \
  GATEWAY_LLM_UPSTREAM=http://litellm:4000 GATEWAY_GITLAB_URL=… GATEWAY_GITLAB_TOKEN_FILE=… ./sandbox-gateway
```

Image: `docker build -t multica-sandbox-gateway:<tag> gateway`. The
company's manifests: `deploy/company/` (two replicas, stateless). In kind,
behind a locked sandbox with LiteLLM and a package mirror:
`deploy/locked/` (README there).

## Check it

```sh
cd gateway && gofmt -l . && go vet ./... && go test -race ./...
```

`GATEWAY_TEST_DATABASE_URL` (a Postgres the tests may create schemas in) runs
the database tests; `GATEWAY_TEST_MULTICA_DATABASE_URL` (Multica v0.11's
database, read-only) checks the query against the real schema. Unset, those
tests skip. The git tests run the real `git` client through the proxy
against `git http-backend`.

Live, on the host against the kind namespace's Multica:

- `scripts/live-check.sh TOKEN_FILE MEMBER_EMAIL`: the LLM proxy against
  `cmd/fake-llm` (which answers with the SHA-256 prefix of the key it got),
  with a live task's token: see
  `.scratch/full-path-and-gateway/identity-proto.sh` for getting one.
- `scripts/git-live-check.sh`: clone, push and the MCP against the dev GitLab
  (`deploy/gitlab/up.sh`, a GitLab CE in Docker on the kind network, seeded
  with two projects, CI and a runner). It starts a manager and two tasks
  itself, so the namespace must be free (`doctor.sh`).
- From inside a locked sandbox, with a real LiteLLM: the e2e scenario
  `locked` (`deploy/k8s/e2e/locked.sh`).
