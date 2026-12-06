# Runbook: moving a department onto the manager

A department (a Multica workspace) moves by rebinding its agents from the
runtime it uses today to one of the manager's runtimes. Nothing else changes
for its members: issues, agents, skills and custom environments stay as they
are. Move departments one at a time, and keep the old runtime until the
department confirms.

Before the first department, the manager runs in the namespace and serves the
department's workspace (see the [deployment guide](../docs/DEPLOYMENT.md)):
its bot account is a member of the workspace, and the workspace's runtime list
shows the manager's runtimes online.

## 1. Choose the runtimes and the department's settings

- **Runtime kinds** (`SANDBOX_RUNTIMES`). `pool` serves most work: a pod is
  held for an issue between its tasks, and a pod whose task had neither an
  issue nor a chat session may serve another issue of the same department.
  Add `clean` when some of the department's work must run on a pod no other
  issue has touched. Enabling a kind registers its runtimes in
  every served workspace; it takes a manager restart.
- **The department's overrides** in `SANDBOX_WORKSPACE_OVERRIDES_FILE`, keyed
  by the workspace's slug. They apply on the next sync, without a restart:

  ```yaml
  <workspace-slug>:
    hold_timeout: 12h   # how long a pod waits, paused, for the issue's next task
    guarantee: 1        # pods kept for the department
    lending_limit: 0    # of those, how many others may use while it has nothing to run
    weight: 1           # its share of the pods beyond the guarantees
    quota: 4            # the most pods its running tasks may take; 0 is no cap
  ```

  Check `override_problems` in `/v1/inventory` afterwards: it must be empty.
- **The budget** (`SANDBOX_MAX_PODS`) must leave room for the department's
  guarantee and its usual number of tasks running at once, on top of the
  departments already moved.

## 2. Rebind the department's agents

In the Multica UI, open each of the department's agents and set its runtime to
the manager's:

- the **pool runtime** (`<agent CLI> (<SANDBOX_MANAGER_NAME>)`) for ordinary
  work;
- the **clean runtime** (`<agent CLI> (<SANDBOX_MANAGER_CLEAN_NAME>)`) for work
  that needs a pod of its own.

Rebind the agents of one squad together: a handoff between two agents works on
one pod only when both run on the same kind of runtime.

The next task of a rebound agent queues for the manager. Watch the first ones
on the dispatch page (`/dispatch` on the admin listener): each should go
`starting` or `warm`, then `running`, then `held`.

## 3. Keep the old runtime until the department confirms

Leave the department's old runtime (its machine or pod and its daemon) running
and registered until the department confirms that its work runs as before.
Tasks already queued for the old runtime still run there. While both run, an
agent's runtime is the one it is bound to, so nothing runs twice.

What to watch for in that time:

- **Out-of-memory failures** (`the pod ran out of memory (limit ...)` on the
  task in Multica): raise the pod template's memory limit if real work hits it.
- **Hold hits**: an issue's next task landing on its held pod (the lease's
  `pod_id` in `/v1/leases` matches the issue's previous task). Few hits with
  handoffs that need the previous agent's files mean the hold timeout is too
  short.
- **Pod start times** and **creation problems**: the dispatch page's banner and
  each starting pod's `reason`. Slow starts with tasks waiting mean more warm
  pods (`SANDBOX_WARM_PODS`).
- **Pod memory**: the pods' usage in the cluster's metrics, against the
  template's requests and limits.

Once the department confirms, remove the old runtime: stop its daemon, then
delete the runtime in Multica's runtime list.

## 4. Going back

Rebind the department's agents to the old runtime in the Multica UI. Tasks
already running on the manager's pods finish there; new tasks go to the old
runtime. Nothing on the manager needs to change. A pod the department leaves
behind is deleted when its hold or idle time ends, or, idle, for the budget.

## 5. Tell the squad about handoffs

Tell the department's squads, before the move:

- **A handoff on the same pod works as before** while the pod is held for the
  issue: the pod is paused between the two tasks and resumed for the next
  one, which finds the previous one's files (the runtime's `snapshot`:
  workspaces, `.claude`, caches), unpushed or not.
- **A handoff across pods needs a push.** When the hold has ended, or the
  pod's pause or resume failed, the next task lands on another pod and sees
  only what the previous agent pushed through the git MCP. An agent that
  hands work on should push it before it ends.
- **Pool runtime pods are shared within the department.** After a task with
  neither an issue nor a chat session, or with no hold, a pool runtime pod
  may serve another issue of the same department, even another person's,
  and that task sees the files left there. Work that must not be seen that
  way uses an agent bound to the clean runtime.
- **A task over the memory limit fails** with the reason in words, and only
  that task; Multica may retry it.

## Replacing v0.0.1 with v0.1.0

The company runs v0.0.1 (with its patch for Multica v0.11.0), hardly anyone
uses it yet, and its sandbox service v0.3.0 is deployed. So v0.1.0 replaces
it outright: delete the old deployment, then install the new one. There is
no in-place upgrade and nothing carries over but Multica's runtimes, and
those only if the identity stays the same (step 4).

1. **Announce a window, and let running tasks finish or cancel them.** A
   task v0.0.1 still runs when it stops is lost: Multica shows it running
   until someone cancels it there. Queued tasks wait in Multica and start
   once v0.1.0 runs.
2. **Delete v0.0.1**: its Deployment, Role and RoleBinding, Service and
   ConfigMaps, then its pods:
   `kubectl delete pods -n <namespace> -l app.kubernetes.io/managed-by=sandbox-manager`.
   v0.1.0 taking its pods from the sandbox service neither adopts nor deletes
   them; left behind, they keep calling the manager and are refused.
3. **Install v0.1.0 from `deploy/company/`** (its README, "Order"), in
   sandbox service mode (`SANDBOX_SERVICE_URL`). Never start it with a pod
   template (`SANDBOX_POD_TEMPLATE`) while v0.0.1's pods exist: in that mode
   it deletes at its start every pod labelled
   `app.kubernetes.io/managed-by=sandbox-manager` that its dispatch record
   does not hold, running ones included (`internal/sandbox/adopt.go`), and
   on a first start the record is empty.
4. **The agents.** The runtimes' daemon ID comes from `MULTICA_SERVER_URL`
   and the bot account, their names from `SANDBOX_MANAGER_NAME` and
   `SANDBOX_MANAGER_CLEAN_NAME` (and `SANDBOX_MANAGER_DAEMON_ID` if set).
   Keep all of them as v0.0.1 had them and v0.1.0 registers the same
   runtimes: the agents keep working. Change any and new runtimes appear
   beside the old ones, which go offline; rebind the agents (section 2).
5. **Check**: one task end to end on each runtime, and the dispatch page.

These facts come from a rehearsal run in kind on 2026-12-06 (local branch
`upgrade-rehearsal`, evidence `/tmp/verify-sandbox-manager/20261206T044051Z-upgrade`
and `20261206-upgrade-investigation`), kept out of the repository's checks
since a clean replacement needs none.
