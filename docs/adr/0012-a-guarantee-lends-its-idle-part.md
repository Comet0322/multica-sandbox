# A guarantee lends its idle part; nothing is preempted

A workspace's guarantee kept its pods from the others even while it had nothing to run. In the load run `contention`, workspaces a and d stopped sending tasks at minute 10 and their guarantees (2 + 2 of 10 pods) stayed empty, so b, c and e shared 6 pods and drained past their deadline.

A guarantee now has two parts. The **reserved part**, `guarantee - lending_limit`, is kept always, so a task there starts at once. The **lent part**, `lending_limit` (0 by default), may be used by other workspaces while the workspace wants no pod: nothing queued that no claim accounts for, no task waiting for a pod, and its pending lists read. Unknown counts as wanting, so a new leader lends nothing until its first tick reads the lists. Once the lender wants pods, no other workspace takes a pod from its room, and each borrowed pod comes back when the borrower's task on it ends: held, it takes no room; idle, the lender's claim deletes it. Nothing is marked as lent: the policy counts it at every decision from the pods' tenants and phases, so the dispatch record does not change.

In Kueue's terms: one cohort of every workspace, `nominalQuota` = guarantee, `lendingLimit` = the lent part, no `borrowingLimit` (the quota caps a borrower), `reclaimWithinCohort: Never`. YARN's Capacity Scheduler with preemption off behaves the same. The default differs from both: they lend everything unless told otherwise; ours lends nothing, which is v0.1.0's behaviour.

## Considered options

- **Preempt a borrower after a delay** (YuniKorn's `preemption.delay`, Kueue's `reclaimWithinCohort`). Bounds the lender's wait, but killing an agent task loses its work, and v0.2.0's pause keeps only the files, not the agent's session. Not taken. The operator bounds the wait with the reserved part instead.
- **Delete a borrower's idle pod when its task ends.** Returns the room a moment sooner, but costs the same pod start, sometimes for no one, when the lender wants nothing more. An idle pod is already deleted when a claim needs its room.
- **A `borrowing_limit`.** The quota already caps a borrower.
- **Lend the whole guarantee by default**, as Kueue and YARN do. Would change every running pool's behaviour on upgrade.

## Consequences

- A lender's task beyond its reserved part waits at most for the longest borrowed task still running, then a pod start. The lease maximum (two hours) is the hard ceiling. What must start at once belongs in the reserved part.
- The load checker's invariant "a guarantee never taken" becomes "a reserved part never taken", and a lender's task inside its guarantee but beyond the reserved part gets its own bound (`lent_wait`).
- `/v1/inventory` lists `lending_limit`; `target_pods` starts a lender with nothing to run at its reserved part.
