# Releasing a version

A release is an annotated git tag `vX.Y.Z` on `main`; the images are built
from it by whoever deploys it. Do every step, in order, on the commit you
will tag; a step that fails stops the release. Versions follow semver as `CHANGELOG.md` describes.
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

## 5. Tag

The release commit reaches `main` the way the rest of the stack does: a
pull request merged with a merge commit, or a merge commit made on top of
`origin/main` when there is no pull request. `main` takes merge commits, so
`git merge --ff-only` fails once one is there. Tag the release commit, not
the merge, and push both:

```bash
git tag -a vX.Y.Z <release commit> -m "<summary, and the release check with its evidence>"
git merge-base --is-ancestor vX.Y.Z origin/main   # after the merge is pushed
git push origin vX.Y.Z
```

The tag's message names the release check: each step above, the commit it
ran on, its evidence directory, and what was not run. Never move, delete or
rewrite a pushed tag; a fix is the next patch version.

A release builds no image and pushes none. Whoever deploys a version builds
its two images from the tag (docs/DEPLOYMENT.md, "The images"); the
`deploy/k8s` and `deploy/company` manifests name the version with a
placeholder registry.
