#!/usr/bin/env bash
# Remove what up.sh deployed: the namespace sandbox-locked (gateway, LiteLLM,
# the package mirror, their Postgres with the key table, and its volume) and
# the read-only role sandbox_gateway in Multica's database.
#
#   deploy/locked/down.sh         remove; the secrets in $STATE stay
#   deploy/locked/down.sh purge   also remove $STATE
set -euo pipefail
state=${STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-locked}
ctx=kind-${KIND_CLUSTER:-sandbox-dev}
kubectl --context "$ctx" delete namespace sandbox-locked --ignore-not-found --wait=true
kubectl --context "$ctx" -n multica-sandbox exec -i multica-pg-0 -- psql -U multica -d multica -qAt <<'SQL' && echo "dropped role sandbox_gateway"
SELECT 'REVOKE ALL ON task_token, agent_task_queue, issue, "user", project_resource, workspace FROM sandbox_gateway' FROM pg_roles WHERE rolname = 'sandbox_gateway'\gexec
DROP ROLE IF EXISTS sandbox_gateway;
SQL
if [ "${1:-}" = purge ]; then rm -rf "$state" && echo "removed $state"; fi
