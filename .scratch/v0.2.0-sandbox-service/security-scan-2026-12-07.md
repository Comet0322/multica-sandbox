Status: resolved

# Security scan of v0.2.0 in progress (2026-12-07)

The `security-scan` skill on `v0.2.0-sandbox-service`: before at `15ce9a7`, after at `98943e3` (the fix below), committed state, git history included. gosec and govulncheck were run by hand at the root and in `gateway/`. The re-scan at `98943e3` skipped YARA and ClamAV: the fix changes three Go files and adds none, so their result at `15ce9a7` stands.

| Tool | Before | After |
| --- | --- | --- |
| OSV-Scanner, Gitleaks (tree and history), credscan | clean | clean |
| YARA, ClamAV | clean | not re-run (no file added) |
| Trivy misconfig | 0 HIGH, 9 MEDIUM, 14 LOW | the same, as v0.1.0 (below) |
| Semgrep | 5 WARNING: 3 `unsafe-template-type`, 2 `math-random-used` | 2 `math-random-used` (below) |
| gosec | 3 G203, 1 G306, 4 G404, 8 G304 | 4 G404, 8 G304 (below) |
| govulncheck (root, gateway/) | clean | clean |

Fixed by code, no suppression annotations:

- Semgrep `unsafe-template-type`, gosec G203 (`deploy/k8s/e2e/load/chart.go`, `report.go`): the load report built its charts' SVG and the series CSS as strings and cast them to `template.HTML` and `template.CSS`. A chart is now laid out as plain data (`chartView`, every number formatted in Go) and drawn by a `chart` template; the series CSS is a range in the page template. Nothing is cast to a trusted type. Reports rendered from five past runs (contention, ramp-rate, ramp-burst, s3-guarantee, real-small) parse to the same DOM before and after; the bytes differ only where html/template writes `+` as `&#43;` (mark labels such as "b leads (+14 s)") and in one blank line inside `<style>`.
- gosec G306 (`deploy/k8s/e2e/load/main.go`): `criteria.txt` is written 0600, like the run's other state files. Only the operator who ran the load test reads it.

Accepted, left in the report, for the operator to confirm:

- gosec G404 (`deploy/k8s/e2e/load/schedule.go` x3, `deploy/fake/simpods/main.go`) and Semgrep `math-random-used` on the same two files: `math/rand/v2` with a seed from the profile, so a load run's arrivals and the simulated pods' timings repeat exactly. Both are test tools, never in the manager's or the gateway's image, and nothing secret comes from them.
- gosec G304 from v0.1.0: `internal/sandbox/kube.go`, `cmd/sandbox-devpods/main.go`, `deploy/fake/mcp-echo/main.go`, `gateway/cmd/sandbox-gateway/main.go`. The path is the operator's own setting.
- gosec G304 new in v0.2.0: `deploy/k8s/e2e/load/drive.go` (x3), `history.go`, `profile.go`. The load tool reads the profile and the run's state directory the operator passed on its command line.
- Trivy KSV-0048 (2), KSV-0125 (7), KSV-0110 (10), KSV-0020/0021 (2 each): as in v0.1.0's record (`.scratch/two-services-with-ha/security-scan-2026-12-06.md`).
