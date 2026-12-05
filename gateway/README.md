# sandbox-gateway

The one service an agent in a locked sandbox may reach (besides a package
proxy). It gives the agent an LLM with the key of the member behind its task;
git and a merge-request MCP follow. Why it, and not the manager, holds the
credentials: [ADR 0010](../docs/adr/0010-the-gateway-holds-the-credentials.md).

## How it decides

The agent's credential is its Multica task token (`mat_…`, `MULTICA_TOKEN` in
its environment). For each call the gateway:

1. hashes the token and reads Multica's database, read-only: the task, its
   issue and project, and the member Multica authorizes the run as
   (`multica/`; the query and why: `.scratch/full-path-and-gateway/identity.md`);
2. reads that member's keys from its own database (`keys/`);
3. asks the policy (`policy/`, a pure function), which denies an unknown
   token (401), an ended task, a task with no member, or a member without a
   key for the provider (403), each with its reason in `error.message`;
4. forwards the call with the member's key in place of the token and streams
   the answer back (`llm/`).

| Path | Upstream | Agent's token in | Member's key put in |
| --- | --- | --- | --- |
| `/llm/anthropic/…` | `GATEWAY_ANTHROPIC_UPSTREAM` + `…` | `x-api-key` or `Authorization: Bearer` | `x-api-key` |
| `/llm/openai/…` | `GATEWAY_OPENAI_UPSTREAM` + `…` | `Authorization: Bearer` or `x-api-key` | `Authorization: Bearer` |
| `GET /healthz` | | | |

So an agent uses `ANTHROPIC_BASE_URL=http://<gateway>/llm/anthropic` with
`ANTHROPIC_API_KEY=$MULTICA_TOKEN`, or
`OPENAI_BASE_URL=http://<gateway>/llm/openai/v1` with
`OPENAI_API_KEY=$MULTICA_TOKEN`.

Each call writes one JSON line to stdout (the audit): `time`, `task`,
`member`, `provider`, `model` (when the body names one), `status`,
`duration_ms`, and `reason` for a denial. Never a body, a token or a key.
Errors go to stderr.

## Settings

| Variable | Default | What |
| --- | --- | --- |
| `GATEWAY_LISTEN` | `127.0.0.1:8080` (image: `:8080`) | Address to serve on |
| `GATEWAY_MULTICA_DATABASE_URL_FILE` | required | File holding the Postgres URL of Multica's database. Every transaction on it is read-only; the role needs `SELECT` on `task_token`, `agent_task_queue`, `issue`, `"user"` |
| `GATEWAY_DATABASE_URL_FILE` | required | File holding the Postgres URL of the gateway's own key database; its schema is migrated at start |
| `GATEWAY_SEAL_KEY_FILE` | required | File holding 32 random bytes in base64 (`openssl rand -base64 32`); keys are sealed with it (AES-256-GCM). Changing it makes every stored key unreadable |
| `GATEWAY_ANTHROPIC_UPSTREAM` | `https://api.anthropic.com` | Base URL `/llm/anthropic/` forwards to |
| `GATEWAY_OPENAI_UPSTREAM` | `https://api.openai.com` | Base URL `/llm/openai/` forwards to |

A read-only role for Multica's database, created by its administrator:

```sql
CREATE ROLE sandbox_gateway LOGIN PASSWORD '…';
GRANT SELECT ON task_token, agent_task_queue, issue, "user" TO sandbox_gateway;
```

## Run it

```sh
cd gateway
go build ./cmd/sandbox-gateway
GATEWAY_MULTICA_DATABASE_URL_FILE=… GATEWAY_DATABASE_URL_FILE=… GATEWAY_SEAL_KEY_FILE=… ./sandbox-gateway
```

Keys, with the same database and seal key settings (the key is read from a
file, never from the command line):

```sh
./sandbox-gateway key set -email ana@example.com -provider anthropic -key-file ./ana.key
./sandbox-gateway key delete -email ana@example.com -provider anthropic
```

Image: `docker build -t multica-sandbox-gateway:<tag> gateway`.

## Check it

```sh
cd gateway && gofmt -l . && go vet ./... && go test -race ./...
```

`GATEWAY_TEST_DATABASE_URL` (a Postgres the tests may create schemas in) runs
the database tests; `GATEWAY_TEST_MULTICA_DATABASE_URL` (Multica v0.11's
database, read-only) checks the query against the real schema. Unset, those
tests skip.

`scripts/live-check.sh TOKEN_FILE MEMBER_EMAIL` runs the gateway on the host
against the kind namespace's Multica database and `cmd/fake-llm` (which
answers with the SHA-256 prefix of the key it got), with a live task's token:
see `.scratch/full-path-and-gateway/identity-proto.sh` for getting one.
