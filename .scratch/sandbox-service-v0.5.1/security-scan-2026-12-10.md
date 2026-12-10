Status: resolved (golang.org/x/net fixed; see Resolution)

# Security scan of v0.4.0 (2026-12-10)

The `security-scan` skill on `sandbox-service-v0.5.1` at `8488e8c` (a first release commit, replaced before the tag), committed state, git history included; step 3 of `docs/RELEASE.md`. gosec and govulncheck were run by hand on the same snapshot, at the root and in `gateway/`, as for v0.2.0. Compared with `.scratch/v0.2.0-sandbox-service/security-scan-2026-12-07.md` (after its fix, `98943e3`).

The diff against `main` is deploy configs, the e2e check `deploy/k8s/e2e/locked.sh`, `.scratch/sandbox-service-v0.5.1/measure-resume.sh` and docs; no Go file, no go.mod. No finding comes from it.

| Tool | Result | Against v0.2.0 |
| --- | --- | --- |
| OSV-Scanner, Gitleaks (tree and history), credscan | clean | the same |
| YARA (751 rules, 422 files), ClamAV (3 628 211 signatures, 422 files) | clean | the same |
| govulncheck (root, `gateway/`; DB of 2026-12-04) | clean | the same |
| Semgrep | 2 WARNING `math-random-used` | the same |
| gosec | 4 G404; G304: 8 at the root, 1 in `gateway/` | the same files and rules |
| Trivy misconfig | 0 HIGH, 9 MEDIUM, 14 LOW | the same |
| Trivy vuln | 2 UNKNOWN: golang.org/x/net v0.62.0 | new |

## Open: golang.org/x/net v0.62.0 (Trivy)

- CVE-2026-97044 (GO-2026-7051): IDNA conversion did not limit the size of DNS labels, excessive CPU.
- CVE-2026-97047 (GO-2026-7052): many trailers from a backend, excessive CPU in a reverse proxy.

Both fixed in v0.64.0, published 2026-12-08 with the golang-announce post the advisories cite. Only Trivy's DB (2026-12-09) has them yet: vuln.go.dev (last modified 2026-12-04) and osv.dev answer 404 for both IDs, so OSV-Scanner and govulncheck are silent, and govulncheck cannot say whether they are reachable. The manager links `x/net/http2`, `idna` and `httpguts` (client-go's transport); the gateway does not require x/net.

Not from this diff: v0.62.0 came with `1084fa2` and is in `main` and v0.3.0. A finding in what will be tagged, with a fix, and not accepted before, so it blocks the tag until fixed or accepted by the operator. The fix: `go get golang.org/x/net@v0.64.0` (also raises golang.org/x/term v0.47.0 to v0.48.0); in the scan's snapshot `go build ./...` and `go vet ./...` pass with it. Then the Go checks and a re-scan.

## Accepted, as in v0.2.0

- Semgrep `math-random-used` (`deploy/fake/simpods/main.go:44`, `deploy/k8s/e2e/load/schedule.go:4`) and gosec G404 (`deploy/k8s/e2e/load/schedule.go` x3, `deploy/fake/simpods/main.go`): seeded `math/rand/v2` in test tools, so a load run repeats; never in the manager's or the gateway's image.
- gosec G304: `internal/sandbox/kube.go`, `cmd/sandbox-devpods/main.go`, `deploy/fake/mcp-echo/main.go`, `gateway/cmd/sandbox-gateway/main.go`, `deploy/k8s/e2e/load/drive.go` (x3), `history.go`, `profile.go`. The path is the operator's own setting or command line.
- Trivy KSV-0048 (2), KSV-0125 (7), KSV-0110 (10), KSV-0020/0021 (2 each): as in v0.1.0's record (`.scratch/two-services-with-ha/security-scan-2026-12-06.md`).

## Coverage

- Semgrep cannot parse `deploy/k8s/e2e/locked.sh` (nor `locked-live.sh`; partial parses of `deploy/fake/fake-claude` and `scenarios.sh`), so its bash rules skip it. `locked.sh` fails the same way at `98943e3` and at `main`. Gitleaks, credscan, YARA and ClamAV cover it. Its new hunk, read by hand: the object store probe passes the address and the gateway URL to `sh -c` as positional parameters, not into the script text; `E2E_OBJECT_STORE` is the operator's.
- `measure-resume.sh` and `deploy/company/sandbox-service/config.yaml` were scanned with no finding. No Semgrep timeout.

## Resolution

The blocking finding is fixed in `7bf477b` (`golang.org/x/net` v0.64.0, `golang.org/x/term` v0.48.0). Trivy (`aquasec/trivy`, fresh database) on `go.mod` and `go.sum` afterwards: 0 vulnerabilities. Nothing blocks the tag.

At the release head, after the x/net bump and the new object store control in `deploy/k8s/e2e/locked.sh`: govulncheck `./...` finds no vulnerability; gosec (root, without `gateway/`) gives the 12 accepted findings (8 G304, 4 G404, as above), none new. The new `locked.sh` hunk was read by hand: the store address reaches `sh -c` and `wget` as an argument, not in the script text; the control pod is deleted whatever happened.
