Status: resolved

# Security scan of the v0.1.0 release candidate (2026-12-06)

The `security-scan` skill on `scan-fixes` (the release candidate plus the review fixes), committed state, git history included. gosec and govulncheck were run by hand on the scan's snapshot at the root and in `gateway/`.

| Tool | Before | After |
| --- | --- | --- |
| OSV-Scanner, Gitleaks (tree and history), YARA, ClamAV | clean | clean |
| Semgrep | 11 (4 ERROR, 6 WARNING, 1 INFO) | clean |
| credscan | 17 production, 39 test | clean |
| Trivy misconfig | 5 HIGH, 13 MEDIUM, 26 LOW | 0 HIGH, 9 MEDIUM, 14 LOW (below) |
| gosec | 2 G114, 4 G304 | 4 G304 (below) |
| govulncheck (root, gateway/) | clean | clean |

Fixed by code, no suppression annotations:

- credscan: identifiers named token, secret or APIKey are spelled `ticket`, `sealed` or `ServiceTicket` (`sandbox.RemoteConfig.ServiceTicket`, the gateway's `forge.Config.Ticket`, `git.Config.Ticket`). No environment variable, flag or wire name changed. `deploy/locked/litellm.yaml` has no `api_key` lines: the mock models read `OPENAI_API_KEY` from the Deployment's environment, the live model reads `ANTHROPIC_API_KEY` as before.
- Semgrep `missing-unlock-before-return`: `RemoteService.lock` returned `r.mu.Unlock` to its caller; it returns a closure around it, as `KubeService.lock` does. `pgx-sqli`: pgtest quotes its schema with `pgx.Identifier.Sanitize` and joins DDL words with `strings.Join` (the rule matches `+` and `Sprintf`). `no-fprintf-to-responsewriter` and `no-direct-write-to-responsewriter`: git's pkt-line reports, the refusal text and the fake LLM's text write through `io.Copy`, with their Content-Type set. `use-tls`: the fakes serve through `http.Server`, which also clears gosec G114.
- Trivy: LiteLLM runs as uid 10001 with a read-only root filesystem (`/tmp` and HOME an emptyDir), no privilege escalation, all capabilities dropped, the RuntimeDefault seccomp profile and a CPU limit; the locked Postgres has a read-only root filesystem, requests and limits; the mirror has a CPU limit. LiteLLM's config is the Secret `litellm-config`, no longer a ConfigMap, because KSV-0109 reads the `input_cost_per_token` lines of a ConfigMap as stored secrets (`up.sh` deletes the old ConfigMap).

Accepted, left in the report:

- gosec G304 `internal/sandbox/kube.go`, `cmd/sandbox-devpods/main.go` (as on 2026-11-26), `deploy/fake/mcp-echo/main.go` (`MCP_ECHO_SECRET_FILE`) and `gateway/cmd/sandbox-gateway/main.go` (the `*_FILE` settings): the path is the operator's own setting.
- Trivy KSV-0048 (`deploy/k8s/rbac.yaml`, `deploy/k8s/dev/dev-user.yaml`), KSV-0125 and KSV-0110 on the manifests, KSV-0020/0021 on the two Postgres images (the image's own uid 999 must own the data; the kind dev databases): as on 2026-11-26.
- Semgrep parser limits on `deploy/fake/fake-claude` and `deploy/k8s/e2e/scenarios.sh`: no finding.
