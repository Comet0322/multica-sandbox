# Changelog

The sandbox gateway is versioned on its own (`gateway/vX.Y.Z`), apart from
the manager.

## Unreleased

- An agent's Multica task token (`mat_`) identifies its task, issue, project
  and the member behind it, read from Multica v0.11's database read-only.
- The policy: an unknown token, an ended task, a task with no member, and a
  member without a key for the provider are denied, each with its reason.
- `/llm/anthropic/…` and `/llm/openai/…` forward with the member's key in
  place of the token, streaming the answer; one JSON audit line per call.
- The key database of its own, keys sealed with AES-256-GCM, migrated at
  start; `sandbox-gateway key set` (from a file) and `key delete`.
- Compatibility: Multica v0.11 (`security/v0.11.0`), Go 1.27.4, Postgres for
  the key database.
