# Sandbox manager

Runs Multica tasks one at a time per pod. Toward Multica it is one daemon: it registers each workspace's runtimes and claims their tasks with a bot account. Toward the pods it plays the Multica server, each pod running Multica's stock daemon with one task slot. The pods come from the sandbox service (`SANDBOX_SERVICE_URL`), or the manager creates them itself through the Kubernetes API from a pod template. Two replicas run, one leading, elected in Postgres, where the record of every task dispatched also lives; the other forwards what reaches it to the leader.

The sandbox gateway (`gateway/`, its own Go module) serves the pods of a locked runtime, which reach nothing else but the manager and the company's package mirror: it identifies the task by the agent's Multica task token, gives the LLM through LiteLLM with the key of the member behind the task, git on the repositories of the issue's project within that member's own GitLab rights, and an MCP for merge requests and CI.

```mermaid
flowchart LR
    subgraph multica["Multica"]
        backend["Multica backend"]
        mdb[("Multica database")]
        backend --- mdb
    end

    subgraph ns["Manager namespace (deploy/company)"]
        leader["sandbox-manager<br/>leader"]
        follower["sandbox-manager<br/>follower"]
        sdb[("Manager database<br/>dispatch record, leadership")]
        gw["sandbox gateway<br/>2 replicas"]
        keys[("LLM key table<br/>kept by an administrator")]
    end

    sandbox["Sandbox service v0.5.1"]

    subgraph sbx["Sandbox namespaces"]
        pod["Pod: Multica daemon<br/>+ agent CLI"]
        locked["Locked pod<br/>(runtime multica-locked)"]
    end

    llm["LiteLLM"]
    gitlab["GitLab"]
    nexus["Nexus"]

    leader -- "claims tasks, reports (bot account)" --> backend
    leader -- "creates and deletes sandboxes" --> sandbox
    sandbox -- "warm pods, egress per runtime" --> pod
    sandbox --> locked
    pod -- "daemon protocol :8790 (pod token)" --> leader
    pod -. "reaches a follower" .-> follower
    follower -- "forwards" --> leader
    leader --- sdb
    follower --- sdb
    locked -- "daemon protocol" --> leader
    locked -- "LLM, git, MCP (task token)" --> gw
    locked -- "packages" --> nexus
    gw -- "task, issue, project, member (read-only)" --> mdb
    gw -- "member's key (read-only)" --> keys
    gw -- "member's virtual key" --> llm
    gw -- "gateway's token, by policy" --> gitlab
```

The agent's own Multica calls (the `multica` CLI with its task token) go through the manager too, which relays them to the backend. docs/ARCHITECTURE.md has the life of a task; `deploy/company/README.md` what the company deploys and with which rights.

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): the components, the life of a task, pool and clean runtimes, fair sharing, warm pods and the budget, and the design trade-offs.
- [CHANGELOG.md](CHANGELOG.md) and [docs/RELEASE.md](docs/RELEASE.md): the versions, what each is built from and tested with, and how one is cut.
- [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md): deploying into one namespace with Multica, the pod template, permissions, every setting, the local kind namespace; and [deploy/RUNBOOK.md](deploy/RUNBOOK.md) for moving departments.

| Path | What |
| --- | --- |
| `cmd/sandbox-manager` | The manager |
| `internal/manager` | Wires the parts together and serves the admin API |
| `internal/core` | The core: dispatch, the record of every task dispatched, leases, drains, reconciliation; knows tenants, opaque tasks and pod IDs only |
| `internal/multica` | What we know of Multica: its API, the daemon protocol served to the pods, runtime registration, a task's key |
| `internal/multica/tasksource` | The task source: the one daemon Multica sees; workspaces, runtimes, heartbeats, claims, overrides |
| `internal/multica/pool` | The pod side: the sandbox service plus the daemon protocol, wake sockets and the pods' daemon registrations |
| `internal/multica/devpods`, `cmd/sandbox-devpods` | Development only: a simulated pod side, to run the core and the task source against a real Multica without pods (`deploy/devpods/run.sh`) |
| `internal/multica/daemonwire` | The daemon protocol types we exchange with Multica, pinned to v0.11.0 |
| `internal/policy` | The policy: fair sharing, quota, placement by kind and key, holds, idle lifetime, budget deletion; knows no Kubernetes or Multica |
| `internal/sandbox` | The pod side's two sources: the sandbox service's client (`remote.go`), and pods created from the pod template, watched and deleted (`kube.go`) |
| `internal/store` | The dispatch record and the leadership in Postgres |
| `gateway/` | The sandbox gateway, its own module: policy, the reads of Multica's database, the LLM proxy, git, the MCP, GitLab |
| `deploy/` | Dockerfiles, the pod image's contents (`SANDBOX.md`), Kubernetes manifests (`company/` for the company, `k8s/` for a pod template), the locked sandbox in kind (`locked/`, `gitlab/`), the end-to-end scenarios (`k8s/e2e`) and the runbook |
| `docs/` | Architecture and deployment guide |
| `GLOSSARY.md`, `docs/adr/`, `.scratch/` | Terms, decision records, and specs and issues (see AGENTS.md) |

Test with `go test -race ./...` (and in `gateway/`), and end to end with the `verify-sandbox-manager` skill against the local kind namespace (`.claude/skills/verify-sandbox-manager`). The pod image builds Multica's stock `multica` daemon from a Multica checkout next to this repository (`../multica`, at the version the Multica server runs, v0.11.0). Build the images from the repository root:

```bash
docker build -f deploy/Dockerfile.manager -t multica-sandbox-manager:dev .
docker build -f deploy/Dockerfile.pod --build-context multica=../multica -t multica-sandbox-pod:dev .
```
