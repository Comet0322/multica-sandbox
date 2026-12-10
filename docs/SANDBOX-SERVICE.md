# The manager on the sandbox service

With `SANDBOX_SERVICE_URL` set, the manager takes its pods from the
[sandbox service](https://github.com/Comet0322/sandbox-service) instead of
creating them. Each pod is a sandbox there. The manager decides when a pod is
created, paused, resumed and deleted; the service runs the pod and moves its
files. The code is `internal/sandbox/remote.go`; the service versions it was
checked with are in the [CHANGELOG](../CHANGELOG.md) (v0.4.0: sandbox service
v0.5.1).

## The calls

Every call carries the manager's client key (`SANDBOX_SERVICE_KEY`) as
`OPEN-SANDBOX-API-KEY`.

| Call | When |
| --- | --- |
| `GET /sandboxes`, filtered by the metadata `sandbox-manager/instance` (`SANDBOX_SERVICE_INSTANCE`) | Every second. The listing is the manager's only view of its pods: it receives no events, and moves each pod's state on from what it lists. |
| `POST /sandboxes` with an `Idempotency-Key` | A pod is needed (a warm pod, or a task with none free). The body has only `extensions.runtime` (`SANDBOX_SERVICE_RUNTIME`), `env` and `metadata`, below. |
| `POST /sandboxes/{id}/pause` | A held pod's hold begins (after `SANDBOX_HOLD_LINGER`, or at once when other work needs its room). |
| `POST /sandboxes/{id}/resume`, then `POST /sandboxes/{id}/renew-expiration` | The key's next task arrives. The expiry is renewed for the lifetime the sandbox was created with, so a key in use is never cut off. |
| `PATCH /sandboxes/{id}/metadata` | A task is placed on the pod: `sandbox-manager/task` names it, for the sandbox gateway, which resolves a locked pod to its task through the service. |
| `DELETE /sandboxes/{id}` | The pod is lost, its hold ended, or it is no longer wanted. |

The manager sends no image, entrypoint, resources or `networkPolicy`: the
runtime in the service's configuration decides all of them.

## The pod token

At a create the manager draws a nonce, puts it in the sandbox's metadata
(`sandbox-manager/nonce`), and derives the pod token from it with
`SANDBOX_PAYLOAD_KEY_FILE`. The token goes in the create's `env` as
`SANDBOX_POD_TOKEN`, with `MULTICA_DAEMON_MAX_CONCURRENT_TASKS=1`: a pod runs
one task at a time. The daemon in the pod presents the token to the manager.

A restarted manager, or a new leader, lists its sandboxes and derives each
token again from its nonce: it knows its pods again without storing a token.
At start it adopts the sandboxes the dispatch record holds and deletes the
others of its instance.

## A pod's life

| Manager state | Service state | Moves on when |
| --- | --- | --- |
| `starting` | `Pending`, `Running` | the daemon first calls the manager with the token: `free`. Past `SANDBOX_POD_START_TIMEOUT`: `lost`. |
| `free` | `Running` | a task is placed on it. |
| `held` | `Running` | its task, which had a key (its issue, else its chat session), ended. With `SANDBOX_HOLD_LINGER` it stays running for the key's next task, which then needs no resume. |
| `pausing` | `Pausing` | the service lists it `Paused`: `paused`. |
| `paused` | `Paused` | the key's next task arrives: `resuming`. A paused pod takes no room in `SANDBOX_MAX_PODS`. Past `SANDBOX_HOLD_TIMEOUT`, or when the service ends it (`paused_ttl`): deleted. |
| `resuming` | `Resuming` | a new generation is listed `Running`: `held`, and the task runs on it with the files of the earlier one. |
| `lost` | any | deleted; the key's next task starts on a fresh pod. |

A pause stops the sandbox's processes, archives the runtime's `snapshot`
paths, and the service moves the archive to its object store itself, through
execd; the pod is then deleted. A resume starts a new pod, into which the
service streams the archive and unpacks it. The pods never reach the object
store (sandbox service v0.5.1).

The manager gives a pod up (`lost`) when:

- the service lists it `Failed` or `Stopping`, or no longer lists it;
- a pause gives way: the sandbox is `Running` again with `PAUSE_FAILED` or
  `PAUSE_CANCELLED`. The files are intact, but a pause that failed in
  workload mode fails for a lasting reason (the snapshot's size), so the
  pod is not paused again;
- a resume fails: the sandbox is `Paused` with a reason such as
  `RESTORE_FAILED`, after the service's own retries;
- a resume takes longer than `SANDBOX_POD_START_TIMEOUT` from the call. A
  locked resume of a snapshot near its 1Gi `max_size` took 16 s on kind;
  measure in the target cluster
  (`.scratch/sandbox-service-v0.5.1/measure-resume.sh`).

## The runtime the manager needs

The manager checks none of this; the service's operators set it in the
service's `config.yaml`:

- `execd: workload` and `start: on_bind`, with a template that runs the stock
  daemon (the image `multica-sandbox-pod`).
- A `snapshot` of the daemon's home: `workspaces`, `.claude`, `.cache`,
  `.config`, never `.multica`, which holds the daemon's token. Without one
  the service refuses every pause, and every hold is lost.
- No `idle_policy`. The daemon talks to the manager, not through the
  service's gateway, so the service would take a running task for idle and
  pause it, which the manager reports as the pod lost.
- `max` at least `SANDBOX_MAX_PODS`; `paused_ttl` caps how long a key keeps
  its files.

The locked runtime (`multica-locked`) is the company's:
[deploy/company/sandbox-service](../deploy/company/sandbox-service) holds its
entries, and the service follows its `deploy/strict` (no `egress_proxy`;
the namespace rendered with `EGRESS_PROXY=none`, DNS on). Its pods reach only
the manager, the sandbox gateway and the package mirror. Why a hold is a paused
sandbox rather than a snapshot the manager keeps:
[ADR 0011](adr/0011-holds-are-paused-sandboxes.md).
