# Releasing a version

A release is an annotated git tag `vX.Y.Z` on `main` and two images with the
same tag. Do every step, in order, on the commit you will tag; a step that
fails stops the release. Versions follow semver as `CHANGELOG.md` describes.
This is the scheme of the sandbox service (its `docs/RELEASE.md`).

## 1. Go checks

As a non-root user, from the repository root, with the kind namespace up (the
store tests need its Postgres, or set `SANDBOX_TEST_DATABASE_URL`):

```bash
.claude/skills/verify-sandbox-manager/scripts/go-checks.sh
```

It runs gofmt, `go vet`, `go test -race ./...`, and fails if the store tests
skipped.

## 2. End to end, in both modes

With the `verify-sandbox-manager` skill (prerequisites in its `SKILL.md`: the
kind namespace, the pod image built from the Multica fork commit the CHANGELOG
pins):

```bash
.claude/skills/verify-sandbox-manager/scripts/e2e.sh scenarios
# and against the sandbox service (deploy/k8s/e2e/README.md): the same, with
E2E_SANDBOX_SERVICE_URL=... E2E_SANDBOX_SERVICE_KEY_FILE=... \
  .claude/skills/verify-sandbox-manager/scripts/e2e.sh scenarios
```

Both must exit 0 with no leftovers. Keep each run's evidence directory and
name it, with the commit it ran on, in the CHANGELOG's Compatibility.

## 3. Security scan and review

The user-level `security-scan` skill on what will be tagged, findings
triaged (working-tree findings block; git history does not), and
`/code-review` of the branch against `main`.

## 4. CHANGELOG

The `[Unreleased]` section becomes `[vX.Y.Z] - date`, with what changed and:

- **Pins**: the Multica fork commit (`git -C ../multica rev-parse HEAD` on
  `security/v0.11.0`) and Go (`go.mod`, the Dockerfiles).
- **Migration**: the files under `internal/store/migrations` added since the
  last version; none if none. A migration means the older image cannot be
  redeployed alone.
- **Compatibility**: the Multica server version and the sandbox service
  versions step 2 ran against.
- **Deploying**: configuration to add or remove, and the rollout.

Update the compare links at the bottom. `docs/DEPLOYMENT.md` matches the
settings of this version, and the placeholder image tags in `deploy/k8s`
name it.

## 5. Tag and images

```bash
git switch main && git merge --ff-only <release branch>
git tag -a vX.Y.Z -m "<summary from the CHANGELOG>"
git push origin main vX.Y.Z
```

Never move, delete or rewrite a pushed tag; a fix is the next patch version.
Build both images from the tag, with the tag as their tag:

```bash
git checkout vX.Y.Z
docker build -f deploy/Dockerfile.manager --build-arg VERSION=vX.Y.Z \
  --build-arg COMMIT=$(git rev-parse --short HEAD) \
  -t <registry>/multica-sandbox-manager:vX.Y.Z .
docker build -f deploy/Dockerfile.pod --build-context multica=../multica \
  --build-arg VERSION=vX.Y.Z -t <registry>/multica-sandbox-pod:vX.Y.Z .
docker run --rm <registry>/multica-sandbox-manager:vX.Y.Z -version
```

`../multica` is checked out at the commit the CHANGELOG pins. The last command
prints `sandbox-manager vX.Y.Z (commit ...)`. Push both images.
