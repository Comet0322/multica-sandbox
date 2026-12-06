Type: issue (for the sandbox service)
Status: needs-triage

# Resolve by address alone

## What the gateway needs

The sandbox gateway (this repository's `gateway/`) binds a task token to the
sandbox running its task: it resolves the caller's address and compares the
task the manager wrote in that sandbox's metadata. At v0.3.0,
`GET /v1/resolve` needs the namespace beside the address
(`internal/api/api.go`, `resolve`: `namespace and ip are required`). A
request's source address does not say its namespace, so the gateway asks
each namespace the manager's runtime may place a sandbox in, in turn
(`GATEWAY_SANDBOX_NAMESPACES`): one call per namespace for every LLM, git
or MCP request from a sandbox in the last one.

## Ask

Accept `ip` alone. Pod addresses are unique across a cluster at any one
time, and the service already checks against its watch that the pod is the
only live one with the address (`PodLive`), so the namespace adds nothing
the service cannot find itself.

## Meanwhile

The gateway lists the namespaces and stops at the first that answers.
