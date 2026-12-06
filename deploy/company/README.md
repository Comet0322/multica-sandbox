# What the company applies

The manager and the sandbox gateway for v0.1.0, in one namespace the
company chooses (here `multica`, beside Multica), with namespace-scoped
rights only. The pods come from the company's sandbox service (v0.3.0),
whose operators add the locked runtime (`sandbox-service/`). Kind deploys
the same base (below, "What kind proves").

```
deploy/company/
├── base/                     kubectl kustomize; never applied as it is
│   ├── manager/              the manager: 2 replicas, Service, settings.env
│   └── gateway/              the gateway: 2 replicas, Service, PodDisruptionBudget
├── overlays/example/         copy it, replace every PLACEHOLDER, apply it
├── sql/                      Multica's read-only role; the administrator's key table
├── sandbox-service/          for the sandbox service's operators: the locked runtime
└── check-namespaced.sh       the rendered objects are all namespace-scoped
```

## What runs

| Deployment | Replicas | What it needs | Rights in Kubernetes |
| --- | --- | --- | --- |
| `sandbox-manager` | 2, one leading (the leader alone is Ready and behind the Service; `docs/DEPLOYMENT.md`, "Two replicas, one leader"); RollingUpdate at 100%/100%; no PodDisruptionBudget | Multica's backend, the sandbox service's API, its Postgres database | none: no service account token |
| `multica-sandbox-gateway` | 2, stateless, either serves; RollingUpdate 1/0; PodDisruptionBudget `minAvailable: 1` | Multica's database (read-only), the key table (read-only), LiteLLM, GitLab | none: no service account token |

The locked pods reach the manager at `http://sandbox-manager.<namespace>.svc:8080`
(pod port 8790) and the gateway at
`http://multica-sandbox-gateway.<namespace>.svc:8080` (pod port 8080).

## Fill in

In a copy of `overlays/example/`:

| Where | What |
| --- | --- |
| `kustomization.yaml` | `namespace`; the registry of the two images (`deploy/Dockerfile.manager`, `gateway/Dockerfile`, tag `v0.1.0`) |
| `manager.env` | `MULTICA_SERVER_URL`; `SANDBOX_SERVICE_URL` (the service's lifecycle API); `SANDBOX_SERVICE_RUNTIME` (`multica-locked`); `SANDBOX_MAX_PODS`, `SANDBOX_WARM_PODS`; `SANDBOX_MODELS` to replace the base's Claude models (plan decision 2) |
| `gateway.env` | `GATEWAY_LLM_UPSTREAM` (LiteLLM); `GATEWAY_GITLAB_URL`; `GATEWAY_GITLAB_USER_MATCH=username@<the company's email domain>`; `GATEWAY_GITLAB_CI_CONFIG_PROJECTS`; `GATEWAY_MULTICA_APP_URL`; the key table's names when they are not `llm_key`, `email`, `key` |

Every other setting is the base's (`base/*/settings.env`, and the file
paths and listeners in the Deployments); `docs/DEPLOYMENT.md` and
`gateway/README.md` list them all. A setting missing or wrong stops the
process at start with a message naming it.

## The secrets

Created with `kubectl create secret generic`, never in git. Each value is a
file; the manifests mount them read-only.

| Secret | Key | What |
| --- | --- | --- |
| `sandbox-manager` | `pool-token` | the personal access token of the manager's own Multica account, a member of every workspace it serves |
| | `database-url` | `postgres://…/…` of the manager's own database: its dispatch record and its leadership (`docs/DEPLOYMENT.md`, "The dispatch record") |
| | `payload-key` | 32 random bytes in base64 (`openssl rand -base64 32`): task payloads are encrypted with it in the database; keep it with the database's backups |
| | `sandbox-service-key` | the manager's client key in the sandbox service (its operators give it) |
| `multica-sandbox-gateway` | `multica-database-url` | `postgres://sandbox_gateway:…@…/<Multica's database>`: the read-only role (`sql/multica-readonly-role.sql`) |
| | `keys-database-url` | `postgres://sandbox_gateway_keys:…@…/<database>`: the role that may read the key table (`sql/llm-keys.sql`) |
| | `gitlab-token` | the gateway's GitLab token: one non-admin, high-privilege user's personal access token, scopes `api`, `read_repository`, `write_repository` (`gateway/README.md`, "The member's own rights in GitLab") |

## The members' keys (plan decision 3)

An administrator keeps a table of email to LiteLLM virtual key;
`sql/llm-keys.sql` makes it (`llm_key`, one row per member, case-insensitive
unique email) and the role `sandbox_gateway_keys`, which may only `SELECT`
it. The gateway reads it on every LLM call, read-only, and keeps no copy: a
key added, changed or deleted counts at the next call. Its protection is the
database's grants. An existing table works as well: name it and its two
columns in `gateway.env`. The gateway no longer keeps keys of its own, so it
has no seal key, no key database to migrate and no `key` subcommand.

## Order

1. **Databases.**
   - The manager's: a database and its owner role, for `database-url`.
   - Multica's administrator runs `sql/multica-readonly-role.sql` against
     Multica's database (the password on stdin, as the file shows).
   - The key table's administrator runs `sql/llm-keys.sql` against the
     database chosen for it, then adds the members' keys.
2. **The sandbox service** (its operators, `sandbox-service/`): the
   runtime `multica-locked` in a namespace of its own (`config.yaml`), its pod
   template (`multica-locked-pod.yaml`, with this namespace's Service names
   and Nexus's URLs), its egress rendered into that namespace with
   `RUNTIME_EGRESS=multica-locked=<egress file>`: the manager, the gateway,
   Nexus, and DNS from the service's base policy. Nexus (plan decision 4)
   is allowed by address: `egress-multica-locked.yaml`, Nexus's addresses as
   `ipBlock`s, in or out of the Istio mesh (a NetworkPolicy matches the
   destination address either way); check them now and on a schedule (a CI
   job or a CronJob) with
   `sandbox-service/check-nexus-egress.py https://<nexus>/ egress-multica-locked.yaml`,
   which resolves the host and fails, naming the new addresses, when the
   blocks no longer cover them. Allowing Nexus by hostname is the sandbox
   service's to offer: a NetworkPolicy open to any address on 443 with the
   sidecar's `REGISTRY_ONLY` as the only guard fails open when a pod has no
   sidecar, so it needs an egress gateway the NetworkPolicy alone admits
   (Istio's own advice), rendered by the service per runtime. Until it does,
   use the addresses.
   The client key it issues to the manager is `sandbox-service-key`.
3. **The secrets** above, in this namespace.
4. **Apply:** `kubectl apply -k <your overlay>`, then
   `kubectl rollout status deploy/multica-sandbox-gateway`, and for the
   manager `kubectl get pods -l app.kubernetes.io/name=sandbox-manager`: both
   Running, one Ready (the leader), the other Running but not Ready. Not
   `kubectl rollout status deploy/sandbox-manager`: it waits for every
   replica to be available, which the follower never is, so it never
   finishes, and the Deployment reads 1/2 ready and, after
   `progressDeadlineSeconds` (600 s), `ProgressDeadlineExceeded`. A tool
   that judges health by those (Argo CD) shows the manager degraded while
   it works.
5. **Check:** `kubectl get endpointslices -l kubernetes.io/service-name=sandbox-manager`
   lists the leader alone; an issue assigned to an agent on one of the
   manager's runtimes (named `<agent CLI> (Managed Sandbox)`) runs on a
   locked pod.

A rollout of either is `kubectl apply -k` again; the manager's hands the
leadership over in about a second (`docs/DEPLOYMENT.md`).

## Rights

Everything rendered is namespace-scoped: two ConfigMaps per Deployment,
Services, Deployments and a PodDisruptionBudget. No Role, RoleBinding, ServiceAccount
or cluster-scoped object; neither workload reads the Kubernetes API.
`check-namespaced.sh` checks it against the cluster's own list of namespaced
kinds. The deployer needs, in this namespace, `create`, `get`, `patch` on
`configmaps`, `secrets`, `services`, `deployments` and
`poddisruptionbudgets` (`kubectl auth can-i create deployments -n <namespace>`
and so on); nothing cluster-wide.

## What kind proves

- `deploy/locked/up.sh` deploys the gateway from `base/gateway` through the
  kind overlay `deploy/locked/gateway/`, runs `sql/` as kind's administrator,
  and the e2e scenario `locked` runs on it with the member's key in the key
  table, one gateway replica deleted mid-run.
- The e2e scenario `company` (`deploy/k8s/e2e/company.sh`) runs the manager
  from `base/manager` (overlay `deploy/k8s/e2e/company/`) in the cluster,
  two replicas behind the real Service, against kind's sandbox service: a
  task, the leader's pod deleted with a task running, a rollout restart
  with tasks queued.

Not proven in kind: Nexus (kind runs Verdaccio), Istio, the company's
GitLab, LiteLLM with real keys, and the company's own network policies.
