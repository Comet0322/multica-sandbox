Type: issue (for the sandbox service)
Status: needs-triage

# Resume into a warm pod

## What the manager needs

v0.2.0 of the manager pauses a key's sandbox when its task ends and resumes
it for the key's next task. Every such task waits for a cold start: at
v0.3.0 a resume never takes a warm pod (`GLOSSARY.md`, "Warm pod": "a resume
never does"); it creates a new pod whose `restore` init container unpacks the
snapshot before the workload starts (`internal/engine/ops.go`, `start` with
`resume`). A new task without a key binds a warm pod in a second or two; the
same member's follow-up on the same issue waits for a pod to be scheduled,
its image, and the restore.

## Ask

Resume into a warm pod of the runtime: bind it, restore the snapshot through
its sidecar execd (as the pause took it), then start the workload
(`start: on_bind`). The spec's open question 2 (resume latency in the target
cluster) decides whether it is worth it; the manager's live check measures
the gap from a task's claim to its start on a resumed sandbox against one on
a fresh one.

## Meanwhile

The manager resumes cold. A placed task waits for the resumed pod's daemon
to call in, within `SANDBOX_POD_START_TIMEOUT`; past it, the sandbox is
deleted and the task takes a fresh one.
