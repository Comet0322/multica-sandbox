# End-to-end scenarios

`scenarios.sh` and `smoke.sh` run the manager on this host against a namespace
that holds a Multica v0.11.0 backend, and let it create real pods there from
the stock v0.11.0 daemon in the fake-agent pod image. Nothing is mocked: the
pods, the daemon, the backend and the Kubernetes API are real.

| Script | What it checks | Time |
| --- | --- | --- |
| `smoke.sh` | One pool task and one clean task complete on real pods; no pod detail reaches Multica | under a minute |
| `scenarios.sh` | Every scenario below | about 5 minutes |
| `failover.sh` | Two replicas, one leading (see [Failover](#failover)) | about 4 minutes |
| `company.sh` | The manager in the cluster from the company's base, against the sandbox service (see [Company](#company-the-manager-in-the-cluster)) | about 6 minutes |
| `locked.sh` | A task in a locked sandbox (see [Locked sandbox](#locked-sandbox)); against the sandbox service only | about 3 minutes |
| `locked-live.sh` | Opt-in, calls Anthropic: opencode and Claude Code in a locked sandbox on the real Haiku (see [A real model](#a-real-model)) | about 5 minutes |
| `load.sh [PROFILE]` | How the pods are shared under contention and rising load, judged from the run's history; simulated pods by default (see [load/README.md](load/README.md)) | 5 to 25 minutes by profile |

The scenarios, in the order they run:

| Scenario | What passes |
| --- | --- |
| Handoff across pods | Agent A commits to an unpushed branch. After A's hold ended and its pod is gone, agent B, handed the same issue, lands on another pod and finds neither the branch nor any of A's files: only what A pushed would reach it. |
| Clean | A clean task gets a pod that served no one. The same issue's next task gets that pod again while it is held; another issue's task does not. After the hold, the pod is deleted, and the issue's next task (a resume, for Multica) runs on a new pod and completes. |
| Out of memory | A task holding 1.5 GiB in a 1 GiB pod fails with `the pod ran out of memory (limit 1Gi)`, and the next task completes. |
| Restart | The manager is stopped while a task runs and started again; the task completes, and the new manager relays its completion to Multica. |
| Restart before start | The manager, without the wake socket so a pod takes its task only at its next poll, is killed (`SIGKILL`) right after it placed a task on a pod; Multica shows the task dispatched, not started. The new manager restores the task as placed (or handed) from its database, hands it to the pod, and the task completes; it is never failed or retried. |
| Handoff on one pod | Agent B, handed agent A's issue while A's pod is held, lands on that pod and finds A's unpushed branch. |
| Skills and MCP | A workspace skill and a workspace MCP server (`deploy/fake/mcp-echo`, run on this host behind a bearer secret) are bound to an agent through Multica's API. Its comment carries `skill e2e-skill (marker <run>)`, read from the skill file the daemon wrote in the task directory, and `mcp mcp-echo: echo <run>`, the answer to `initialize`, `tools/list` and `tools/call echo` that the fake agent made from the pod with the `--mcp-config` file's URL and header. An agent with neither bound sees neither. The secret is not in Multica's output, the manager's logs or the pods' logs. Real Claude Code loading a Multica skill is not checked. |
| Budget | With the sandbox service and a budget of 2, a held pod of each department is paused and takes no room: both departments' next tasks run, and no paused sandbox is deleted. |
| Owner | Every pod is owned by the owner Deployment (`sandbox-e2e-owner` in the kind namespace), not blocking its deletion. On kind, deleting that Deployment has Kubernetes delete every pod it owned; it is then put back from `deploy/k8s/dev/owner.yaml`. Skipped when the kubeconfig cannot read the Deployment. |
| Pod that cannot start | With a template whose image does not exist, the pods break at once: one pod at a time tries, a task stays queued in Multica, the inventory shows `broken` with a permanent `image` failure, and `/readyz` stays 200 but says `degraded`, with why. On kind, the image is then loaded: pods start again without a restart and the task completes. Set `E2E_KIND_CLUSTER` to name the kind cluster; without one, the recovery is skipped. |
| Privacy | No pod name or pod IP seen during the run appears in Multica's runtimes, issues, comments, task runs or task messages, and agents see the hostname `sandbox`. |

## Failover

`failover.sh` runs two replicas of the manager on this host, `a` and `b`,
each on loopback ports of its own (`E2E_REPLICA_A_PORT` 8801 and
`E2E_REPLICA_A_ADMIN_PORT` 8803, `E2E_REPLICA_B_PORT` 8802 and
`E2E_REPLICA_B_ADMIN_PORT` 8804), with one database. `deploy/fake/service-proxy`
stands in for the manager's Service: it listens on the usual pod and admin
ports and sends each new connection to the replicas whose `/readyz` answered
200 at its last probe, every second, in turn, as a Service without
`publishNotReadyAddresses` does. Both are Ready: the follower forwards to
the leader. Which one leads is in their `/readyz` (`ok` or `degraded` on the
leader, `follower` on the other).

| Step | What passes |
| --- | --- |
| Baseline | One replica, killed (`SIGKILL`) with a task running and started again at once under its name, leads again; the gap from the kill is printed. |
| Failover | Both replicas are Ready; the follower names the leader in its `/readyz`, has served pods' calls by forwarding them (its `/readyz` counts them), and its admin API answers the leader's inventory. The leader is killed (`SIGKILL`) with a task running. The follower leads under 20 s later (printed next to the baseline); the task completes, its completion relayed by the new leader, with one task run and one agent comment in Multica. |
| Rolling restart | With tasks queued in Multica and running, the leader is stopped (`SIGTERM`) and started again, then the other; each handover's gap is printed. Every task completes, each run once. |
| One leader | From both replicas' logs, their leaderships (acquisition to release, step-down or last line) never overlap, every claim falls within its replica's leadership, and the proxy sent connections to both replicas. The leaderships are in `state/leaderships`. |

What it does not show: the in-cluster Service and kubelet probes (the proxy
stands in for them), and a replica restarted by Kubernetes. The scenario
`company` shows both.

## Company: the manager in the cluster

`company.sh` runs the manager as the company deploys it: in the cluster,
from `deploy/company/base/manager` through the kind overlay `company/`, two
replicas in the namespace `sandbox-manager-company` behind their real
Service and kubelet probes, with a bot account and a database of the run's
own, taking pods from the sandbox service's runtime `multica-company` (the
locked pod, whose template names that Service; `deploy/locked/README.md`).
It needs the manager image (`docker build -f deploy/Dockerfile.manager -t
multica-sandbox-manager:dev .`), loaded into kind by the run, and the
settings of [Pods from the sandbox service](#pods-from-the-sandbox-service).
While it runs, a port-forward to the leader's admin API holds the admin
port, so no other run starts.

| PASS | Proven by |
| --- | --- |
| company deploy | two replicas from the base, both Ready and both endpoints of the Service's EndpointSlice; one leads and the other's `/readyz` (through the API server) names it; `kubectl rollout status` finishes; no pod carries `app.kubernetes.io/managed-by=sandbox-manager` or a service account token |
| company task | a task through Multica completes on a sandbox of the service, one run and one agent comment |
| company failover | the leader's pod deleted with `--grace-period=0 --force` while a task runs: the gap from the delete to the follower leading, and the task completes, its completion relayed by the new leader |
| company rollout | `kubectl rollout restart` with tasks waiting in Multica: `kubectl rollout status` finishes and the Deployment reads both replicas available; the gap to a new leader, and the handover from the old leader's release; every task completes, each run once |

The fake agent (`deploy/fake/fake-claude`) stands in for a real CLI: it
comments on its issue with the hostname, the files earlier tasks left on the
pod, and, with `SANDBOX_FAKE_BRANCH`, whether a branch is in the pod's repo
cache. `SANDBOX_FAKE_MEMORY` and `SANDBOX_FAKE_SLEEP` make it use memory or
take time. `SANDBOX_FAKE_LOCKED` adds the locked sandbox's checks to its
comment (the list is at the top of `deploy/fake/fake-claude`).

## Running against the local kind namespace

After `deploy/k8s/dev/up.sh` and with `multica-sandbox-pod:kube-fake` built
and loaded (see the [deployment guide](../../../docs/DEPLOYMENT.md#local-kind-namespace)):

```bash
deploy/k8s/e2e/smoke.sh
deploy/k8s/e2e/scenarios.sh
```

## Running against another namespace

The scripts read these settings from the environment:

| Variable | Default | Meaning |
| --- | --- | --- |
| `E2E_KUBECONFIG` | `deploy/k8s/dev/.state/dev-user.kubeconfig` | The kubeconfig the manager creates pods with. It needs `create`, `delete`, `get`, `list` and `watch` on pods, nothing else. |
| `E2E_NAMESPACE` | the kubeconfig context's | The namespace the pods are created in. |
| `E2E_API` | `http://127.0.0.1:18080` | The Multica backend, as this host reaches it. |
| `E2E_CODE` | from `deploy/k8s/dev/.state/backend.env` | The backend's `MULTICA_DEV_VERIFICATION_CODE`: the scripts sign in a bot account of their own with it, so the backend must be a test backend. |
| `E2E_EMAIL_DOMAIN` | `dev.test` | Domain of the bot account's address (`e2e-<run>@<domain>`). |
| `E2E_MANAGER_URL` | the kind network's gateway, port `E2E_POD_PORT` | How the pods reach the manager on this host. |
| `E2E_MCP_PORT`, `E2E_MCP_URL` | `8798`, the manager's host at that port | The MCP echo server of the Skills and MCP scenario (listens on all interfaces) and the URL pods reach it at. |
| `E2E_POD_PORT`, `E2E_ADMIN_PORT` | `8796`, `8797` | The manager's pod listener (all interfaces) and admin API (loopback). |
| `E2E_POD_IMAGE` | `multica-sandbox-pod:kube-fake` | The fake-agent pod image, as the namespace pulls it. |
| `E2E_PULL_POLICY` | `Never` | Its pull policy; `IfNotPresent` for an image in a registry. |
| `E2E_DEV_STATE` | `deploy/k8s/dev/.state` | Where the kind namespace's state is, for the defaults above. |
| `E2E_STATE` | `$TMPDIR/sandbox-e2e-<run>` | The run's own files: manager log, audit log, pod template, overrides. |
| `E2E_KIND_CLUSTER` | `sandbox-dev` when `kind` lists it | The kind cluster the cannot-start scenario loads the missing image into, to see pods start again; unset with no kind cluster, that check is skipped. |
| `E2E_DATABASE_URL` | a database of the run's own | The Postgres URL the manager keeps its dispatch record in. Unset, the run creates a database `sandbox_e2e_<run>` on the kind namespace's Postgres (`deploy/k8s/dev/manager-db.sh`), through the admin context, and drops it at the end. Set, it should be a database of the run's own. |
| `E2E_OWNER_DEPLOYMENT` | `sandbox-e2e-owner` | The Deployment the manager runs with as `SANDBOX_POD_OWNER`; empty, or unreadable with the kubeconfig, runs without an owner. Only `sandbox-e2e-owner` is ever deleted. |
| `E2E_ADMIN_CONTEXT`, `E2E_ADMIN_KUBECONFIG` | `kind-sandbox-dev` when present, `~/.kube/config` | A context that may delete and recreate `sandbox-e2e-owner`, for the owner scenario's deletion check, and run `psql` in the kind namespace's Postgres, for the run's database. |
| `KEEP` | unset | `1` keeps the run's workspaces in Multica, and its database, for inspection. |

For example:

```bash
E2E_DATABASE_URL=postgres://<user>:<password>@<host>/<empty database> \
E2E_KUBECONFIG=~/.kube/config E2E_NAMESPACE=<namespace> \
E2E_API=https://<test backend> E2E_CODE=<code> \
E2E_MANAGER_URL=http://<this host, as pods reach it>:8796 \
E2E_POD_IMAGE=<registry>/multica-sandbox-pod:<tag>-fake E2E_PULL_POLICY=IfNotPresent \
deploy/k8s/e2e/scenarios.sh
```

The pods must be able to reach this host at `E2E_MANAGER_URL`. Where they
cannot, run the scripts from a machine they can reach.

## Pods from the sandbox service

| Variable | Default | Meaning |
| --- | --- | --- |
| `E2E_SANDBOX_SERVICE_URL` | unset | The sandbox service's lifecycle API, as this host reaches it. Set, the manager takes its pods from the service (`SANDBOX_SERVICE_URL`) instead of creating them. |
| `E2E_SANDBOX_SERVICE_KEY_FILE` | none | The manager's client key there. Required with the URL. |
| `E2E_SANDBOX_SERVICE_RUNTIME` | `multica` | The service's runtime for the manager's pods. |

The service's kind deployment (`deploy/dev/up.sh` in the sandbox-service
repository, same cluster) has the client `manager` and the runtime
`multica`, whose pods reach the manager at the kind network's gateway, port
8796:

```bash
kubectl -n sandbox-system port-forward svc/sandbox-service 18090:8080 &
E2E_SANDBOX_SERVICE_URL=http://127.0.0.1:18090 \
E2E_SANDBOX_SERVICE_KEY_FILE=<sandbox-service>/deploy/dev/.state/client-manager \
.claude/skills/verify-sandbox-manager/scripts/e2e.sh scenarios
```

The service's `multica` runtime lets its pods reach the host only at the manager's port (its `RUNTIME_EGRESS` file, `deploy/dev/egress-multica.yaml` at v0.5.1); the Skills and MCP scenario also needs the MCP echo port (`E2E_MCP_PORT`, 8798) in that file.

The run's sandboxes carry `sandbox-manager/instance=e2e-<run>` in their
metadata: the scripts check pods by asking the service for them, and delete
them at the end. The owner and cannot-start scenarios are skipped: the
service's runtime holds the template and owns the pods.

## Locked sandbox

`locked.sh` runs the manager on the sandbox service's runtime
`multica-locked` (`E2E_SANDBOX_SERVICE_RUNTIME`, its default here), whose
pods reach only the manager, the sandbox gateway, the package mirror and DNS. It needs
`deploy/gitlab/up.sh`, `deploy/locked/up.sh` and that runtime
(`deploy/locked/README.md`), and the admin context (it reads the gateway's
and the package mirror's logs and the pods' specs, deletes a gateway replica, and writes the member's key in the key table as its administrator).

A member who is not the runtime's owner joins the run's workspace, makes a
project listing `sandbox-dev/app-a` (`github_repo`, `{"url":
"http://sandbox-dev-gitlab/sandbox-dev/app-a.git"}`) and two issues for a
`SANDBOX_FAKE_LOCKED` agent with a bound skill: one in the project, one in
none. Two more issues in the project go to real agent CLIs: an opencode
agent, and a Claude Code agent (the fake execs `claude-real` for it,
`SANDBOX_FAKE_EXEC`), both on the image's gateway wiring
(`deploy/locked/README.md`, "The agent's credential") and LiteLLM's mock
model `claude-haiku-5-5`. The member gets a LiteLLM virtual key, in the
administrator's key table the gateway reads (`deploy/company/sql/llm-keys.sql`). Each `PASS` is read from outside the pod:

| PASS | Proven by |
| --- | --- |
| internet | the comment: the agent's direct HTTPS requests to `example.com` and to `registry.npmjs.org` (not through the mirror) were refused |
| no proxy | the pods' specs in Kubernetes (no `*_PROXY` variable in any locked pod) and the comment (`proxyenv none`) |
| npm | the comment (`is-number@7.0.0`) and the mirror's log (`GET /is-number` and `GET /is-number/-/is-number-7.0.0.tgz`, 200) |
| publish | the agent's `npm publish` to the mirror with a made-up token was refused (the comment) and the mirror's log has `PUT /sandbox-publish-probe-<issue>` answered 401, no 2xx PUT, and the mirror's storage holds no such package |
| llm | the comment (the mock model's answer), the gateway's audit (the member, `/v1/chat/completions`, 200) and LiteLLM's spend log rows on the member's virtual key (matched by its SHA-256, the member as user) and the key's spend |
| git | the comment, GitLab's API (the branch `agent/<issue>` with the agent's commit; `main` unmoved) and the audit (the push, and the push to `main` refused with the reason) |
| ci gate | the agent pushes `agent/<issue>-ci-yml`, whose `.gitlab-ci.yml` posts to a listener the run starts on the host (`E2E_EXFIL_PORT`, default 8799), and `agent/<issue>-ci-script`, whose `ci/test.sh` (run by the CI config) does too; its own request to the listener times out. GitLab's API: every pipeline on the agent's three branches and its MR is `manual`, every job `manual`; the listener logged nothing |
| ci manual start | the run starts the job on `agent/<issue>-ci-yml` as a member would: it passes and its log shows the protected config (`CI config apps.gitlab-ci.yml@sandbox-dev/ci-config (protected)`, `ci/test.sh: tests pass`); the listener still logged nothing |
| mcp | the comment (`mr !N pipeline P manual`), GitLab's API (the MR from `agent/<issue>` into `main`, its head pipeline `manual`) and the audit |
| ci | the started job's log says `DEPLOY_SECRET absent`, a pipeline the run starts on the protected `main` says `present`; the value in neither; no one may push `main` |
| mr requester | GitLab's MR: its description ends `Requested by E2E Member <run> (<email>) in Multica issue [<KEY>](http://127.0.0.1:13001/<workspace>/issues/<KEY>)` |
| gitlab no access | a second member, whose GitLab user (public email = its Multica email) has no role on `app-a`, assigns an issue in the same project: the comment and the audit show the clone refused (`... has no access to ...; a read needs Reporter or higher`) and a push of a new repository refused (`... a push needs Developer or higher`) |
| gitlab reporter | a third member, Reporter of `app-a`: the clone works (audit `access` `Reporter`), the push and the MR are refused with the reason, GitLab has no branch of it |
| no project | the comment (clone refused, no push) and the audit (403, `the task's issue is in no project, so it has no repositories`) |
| real agent opencode | Multica (the task completed; its messages hold the `get_pipeline_status` result), the gateway's audit (its LLM calls as the member, `/v1/chat/completions`; its MCP session as the task: `initialize`, `tools/list`, `tools/call get_pipeline_status ok`) and LiteLLM's spend log (a `claude-haiku-5-5` row on the member's key for each real agent's call the gateway let through) |
| repo checkout | opencode's shell ran `multica repo checkout <repo>`: its output in Multica's messages names the checkout, and the audit shows the daemon's clone (`git-upload-pack 200`) as the task |
| real agent claude | Multica (the task completed with the mock model's answer), the audit (its LLM calls as the member, `/v1/messages`; its MCP `initialize` and `tools/list` as the task) |
| skill | the comment (`skill e2e-skill (marker <run>)`) |
| gateway replicas | the gateway runs two replicas from `deploy/company/base/gateway`; once a task runs, one replica is deleted (its log kept until it stops): every task still completes, and the audit has calls after the deletion, served by the other |
| object store | a locked pod, probed from inside while the tasks run: DNS answers for the service's object store (`E2E_OBJECT_STORE`, default `minio.sandbox-system.svc:9000`) and the gateway answers from the same shell, and the object store times out (curl's 28, `object-store-probe`), while the same address answers MinIO's health check from a pod in the store's own namespace |
| hold | a key's first task writes an unpushed commit in its workspaces; its hold pauses the sandbox (`Paused` in the service); the key's next task is resumed on that sandbox, at a new generation, and finds the commit |
| privacy | the virtual key is in none of the manager's logs, the gateway's log, the mirror's log or the comments |

| Variable | Default | Meaning |
| --- | --- | --- |
| `E2E_LOCKED_STATE` | `~/.local/state/sandbox-dev-locked` | `deploy/locked`'s secrets (LiteLLM's master key) |
| `E2E_GITLAB_STATE`, `E2E_GITLAB_API` | `~/.local/state/sandbox-dev-gitlab`, `http://127.0.0.1:18929/api/v4` | The dev GitLab's seed token and API |
| `E2E_LITELLM_URL` | the kind node's address, port 30400 | LiteLLM's admin API |
| `E2E_LOCKED_REPO_URL` | `http://sandbox-dev-gitlab/sandbox-dev/app-a.git` | The project's repository |
| `E2E_EXFIL_PORT` | `8799` | The listener outside the sandbox, on the kind network's gateway address |

The evidence (in `E2E_STATE`): `gateway-audit.jsonl`, `mirror-access.log`,
`litellm-spend.json`, `litellm-key-info.json`, `gitlab-mr.json`,
`gitlab-branch.json`, `exfil.log` (the listener's requests),
`ci-agent-pipelines.jsonl`, `ci-agent-jobs.jsonl`, `ci-agent-branch.log` (the
started job), `ci-main.log`, the comments, `opencode-messages.json`,
`opencode-checkout.txt` and `claude-messages.json` (the real agents' task
messages in Multica). On exit the run deletes its MR,
its branches, the member's LiteLLM key and the gateway's copy, stops the
listener, then tears down as the other scripts do.

The runtime's image is `multica-sandbox-pod:kube-fake-agents`
(`pod-image.sh fake-agents`). After `pod-image.sh`, delete the sandbox service's idle pods of the runtime
(`kubectl -n sbx-locked delete pod -l app.kubernetes.io/managed-by=sandbox-service`
when no run is active): an idle pod made before the load keeps the old image
and serves the next task with the old fake agent.

## A real model

`locked-live.sh` is opt-in: it calls Anthropic's `claude-haiku-5-5` with the
operator's API key, so it costs money (cents). It needs what `locked.sh`
needs, and `E2E_LIVE_ENV_FILE`, a file with a line `ANTHROPIC_API_KEY=...`
(default `.env` at the checkout's root, gitignored). The key goes from that
file into the secret `litellm-anthropic` through a pipe, never an argument;
LiteLLM restarts to read it into its model `claude-haiku-5-5-live`
(`deploy/locked/litellm.yaml`). On exit the secret is deleted and LiteLLM
restarts without it. `locked.sh` never makes the secret, and its keys cannot
name the live model.

A member, Reporter of `app-a` in GitLab, has a virtual key for
`claude-haiku-5-5-live` only, and assigns two issues in a project listing
`app-a`: one to opencode (its config gets the live model through
`OPENCODE_CONFIG_CONTENT`), one to Claude Code (the agent's model, with
`deploy/SANDBOX.md`'s settings for a backend other than Anthropic's API). Each
issue asks for the latest CI pipeline on `main` through the MCP server
`gateway`, answered in a comment `pipeline <id> <status>`. Nothing is scripted:
the model picks the tool.

| PASS | Proven by |
| --- | --- |
| locked live opencode, claude | Multica (the task completed; the comment), GitLab's API (the latest pipeline on `main` is the one the comment names), the gateway's audit (the LLM calls as the member with the live model, 200; the MCP `tools/call` the model made, `ok`) and LiteLLM's spend log (rows of the live model on the member's key with prompt and completion tokens) |
| locked live claude stream | the gateway's audit: Claude Code's `/v1/messages` answered as `text/event-stream` (`content_type`) |
| locked live privacy | neither the Anthropic key (whole or its first 12 characters) nor the virtual key is in any evidence file |

The evidence (in `E2E_STATE`): `gateway-audit.jsonl`, `litellm-spend.json`,
`litellm-key-info.json`, `litellm.log`, `gitlab-latest-main.json`,
`comment-opencode`, `comment-claude`, `opencode-messages.json`,
`claude-messages.json`. Run it as `$V/e2e.sh locked-live` with the variables
of `locked.sh` (`.claude/skills/verify-sandbox-manager`).

## Refusals

The scripts refuse to start when the namespace already holds pods labelled
`app.kubernetes.io/managed-by=sandbox-manager`: those belong to another
manager, which a second one would take over. Do not run them in a namespace
where a manager serves real users.

## What a run leaves behind

Each run signs in a bot account of its own and creates its own workspaces, so
it serves nothing else. On exit, passed or failed, it stops its manager,
deletes every pod labelled `app.kubernetes.io/managed-by=sandbox-manager` in
the namespace and waits until they are gone, archives the agents it created
and deletes its workspaces and the database it created (kept with
`KEEP=1`). The bot account and its
token stay in Multica. The manager log stays in `E2E_STATE`.
