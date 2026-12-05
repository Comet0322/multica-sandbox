# Dev GitLab

A GitLab CE the gateway's git proxy and MCP are tested against (plan
decision 3: a real GitLab, no stub). One per host, shared by every checkout.

```sh
deploy/gitlab/up.sh          # start (minutes the first time), wait until healthy, seed; safe to rerun
deploy/gitlab/down.sh        # stop; the data stays for the next up.sh
deploy/gitlab/down.sh purge  # remove the containers, their volumes and the state dir
```

| What | Where |
| --- | --- |
| GitLab `gitlab/gitlab-ce:19.5.8-ce.0` | container `sandbox-dev-gitlab` on the Docker network `kind`: `http://sandbox-dev-gitlab` from the kind cluster's pods and the runner, `http://127.0.0.1:18929` from the host (`PORT`) |
| Runner `gitlab/gitlab-runner:v19.5.2` | container `sandbox-dev-gitlab-runner`, one instance runner, shell executor, untagged jobs |
| Data | volumes `sandbox-dev-gitlab-{config,logs,data}`, `sandbox-dev-gitlab-runner-config` |
| Seed | group `sandbox-dev`, projects `app-a` and `app-b` (default branch `main`, protected: no one may push it, Maintainers merge), each with a protected, masked CI variable `DEPLOY_SECRET` and a test script `ci/test.sh`; their CI config is `apps.gitlab-ci.yml@sandbox-dev/ci-config` (below) |
| CI | `sandbox-dev/ci-config` (main: no one may push) holds `apps.gitlab-ci.yml`, which `app-a` and `app-b` name as their CI/CD configuration file (`ci_config_path`), so the `.gitlab-ci.yml` in their repositories is not read. Its one job prints `CI config apps.gitlab-ci.yml@sandbox-dev/ci-config (protected)`, `DEPLOY_SECRET present` or `absent` (only pipelines on protected branches get it) and runs `ci/test.sh`; on a branch under `agent/`, and in a merge request from one, it is `when: manual`. Pipeline variables: no one allowed. Why: `gateway/README.md`, "CI" |
| Secrets | `~/.local/state/sandbox-dev-gitlab/` (`STATE`, mode 700, outside any checkout): `root-password`, `seed-token` (root, 2 days, remade when expired), `gateway-token` (personal access token of the user `sandbox-gateway-bot`, Maintainer of `sandbox-dev`, not an admin, `api` `read_repository` `write_repository`, a year; it stands in for the one non-admin token the company gives; a group access token from before is revoked), `env` (the gateway's `GATEWAY_GITLAB_*` settings for a gateway on the host) |

The root password is mounted into the container as a file read at its first
start, never put in its environment. Other GitLab containers on the host are
not this one's business: the scripts touch only the names above.
