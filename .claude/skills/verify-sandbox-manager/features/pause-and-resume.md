# Pause and resume

With the sandbox service, a pod whose task had a key is paused when the task ends: the service keeps its declared files (the runtime's `snapshot`) and deletes its Kubernetes pod. The key's next task resumes it, the next generation under the same sandbox ID, and finds the files. A manager restarted meanwhile keeps it paused and resumes it the same way. A key whose paused sandbox ended (its `paused_ttl`, its expiry, a delete) gets a fresh sandbox, and the task runs once. With pod templates nothing pauses, so nothing is held.

## Sub-features

- `pause-resume` between agent A and agent B on one issue the sandbox is `Paused`, and B runs on a later generation and finds A's unpushed branch.
- `paused-restart` the manager stopped and started while the sandbox is paused: the issue's next task resumes it.
- `resume-fallback` the paused sandbox deleted in the service: the issue's next task runs once on a fresh sandbox, and no task fails.
- `locked hold` (in `e2e.sh locked`) the same on the locked runtime, whose pods reach no object store: sandbox service v0.5.1 moves the snapshot itself.

## How to get to it (user POV)

- A member assigns an issue to an agent, then hands it to another agent or comments again; the second task runs where the first left its files. The operator sees the pod `held` in `/v1/inventory` and `Paused` in the sandbox service (`GET /v1/sandboxes/<id>`).

## Driving it with e2e.sh

Preconditions:

- `doctor.sh` is ready; the sandbox service runs in kind with the `multica` runtime keeping a snapshot (its `deploy/dev`), and `E2E_SANDBOX_SERVICE_URL` and `E2E_SANDBOX_SERVICE_KEY_FILE` are set (`deploy/k8s/e2e/README.md`).

- Run `../scripts/e2e.sh scenarios`. `run.log` shows `PASS: pause-resume: … was Paused between A and B (generation …), and B ran on generation …`, `PASS: paused-restart: …` and `PASS: resume-fallback: …`, and the line `B's task completed …s after its assignment, a resume included`, which measures the resume. `../scripts/e2e.sh locked` shows `PASS: locked hold: …` and `PASS: locked object store: …`.

## Gotchas

- A resume starts a new pod (the service does not resume into a warm one), so the key's next task waits for a pod start and the restore.
- The runtime must keep no `idle_policy`: the daemon does not go through the service's gateway, so the service would pause a running task.
