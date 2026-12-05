Type: decision
Status: decided (operator, 2026-12-06)

# The LLM path: the gateway resolves the key, LiteLLM serves

The company's target is its existing LiteLLM deployments put together
behind one entry for the agents. The gateway is not an LLM gateway of its
own: it takes the task Multica dispatched, finds the member behind it, looks
up that member's LiteLLM key, and sends the request on to the real LiteLLM
with it. Budgets, rate limits, model routing, spend tracking and the
provider keys stay in LiteLLM.

## Decisions

- One LiteLLM upstream here; how the company's two are joined is not ours
  to build now.
- OpenAI format. The gateway stays path-transparent (it forwards whatever
  path the client calls under its prefix), so an Anthropic-style client
  hitting LiteLLM's `/v1/messages` works too if LiteLLM serves it; nothing
  in the gateway depends on the format.
- The key database (decision 1 of plan.md: email to key) holds the member's
  LiteLLM virtual key, one per member; no per-provider keys.
- The gateway does nothing LiteLLM does: no budget, no model list, no
  retries.

## What changes in the gateway (in PR5, or a small PR before it)

- One upstream (`GATEWAY_LLM_UPSTREAM`, the LiteLLM base URL) and one route
  (`/llm/...`) in place of the per-provider routes and keys; the key goes
  in `Authorization: Bearer`.
- The kind test runs a real LiteLLM (a container with a fake model behind
  it, a master key, a virtual key per test member) in place of `fake-llm`.
  It proves the member's virtual key reaches LiteLLM and LiteLLM records the
  spend on that key.
