#!/usr/bin/env bash
# Deploy what a locked sandbox reaches into the kind cluster sandbox-dev,
# namespace sandbox-locked: the sandbox gateway (gateway/), LiteLLM with a mock
# model, the package mirror (Verdaccio, the stand-in for the company's Nexus),
# and one Postgres for the gateway's keys and LiteLLM. Rerunning it keeps the
# data and secrets and rolls the gateway only when its image changed.
#
#   deploy/locked/up.sh     deploy, wait until ready
#   deploy/locked/down.sh   delete the namespace and the gateway's Multica role
#
# Needs the dev GitLab (deploy/gitlab/up.sh: the gateway's token) and
# the kind namespace multica-sandbox (deploy/k8s/dev/up.sh: Multica's
# Postgres, where this creates the read-only role sandbox_gateway). The
# locked runtime itself is the sandbox service's (sandbox-service.patch).
#
# Secrets go to $STATE (mode 700, outside any checkout): postgres-password,
# gateway-db-password, litellm-db-password, litellm-master-key, seal-key,
# multica-ro-password. KIND names the kind binary (or the stand-in in
# .claude/skills/verify-sandbox-manager/scripts).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
state=${STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-locked}
gitlab_state=${GITLAB_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
cluster=${KIND_CLUSTER:-sandbox-dev}
kind=${KIND:-$(command -v kind || echo "$root/.claude/skills/verify-sandbox-manager/scripts/kind")}
ctx=kind-$cluster
ns=sandbox-locked
gateway_image=multica-sandbox-gateway:dev
images=(ghcr.io/berriai/litellm-database:v1.110.2 verdaccio/verdaccio:6.11.2 postgres:16)
k() { kubectl --context "$ctx" -n "$ns" "$@"; }

[ -s "$gitlab_state/gateway-token" ] || { echo "no GitLab token in $gitlab_state: run deploy/gitlab/up.sh first" >&2; exit 1; }
mkdir -p "$state" && chmod 700 "$state"
umask 077
for f in postgres-password gateway-db-password litellm-db-password multica-ro-password; do
	[ -s "$state/$f" ] || openssl rand -hex 24 >"$state/$f"
done
# LiteLLM wants its master key to start with sk-.
[ -s "$state/litellm-master-key" ] || echo "sk-master-$(openssl rand -hex 24)" >"$state/litellm-master-key"
[ -s "$state/seal-key" ] || openssl rand -base64 32 >"$state/seal-key"

echo "== images"
docker build -q -t "$gateway_image" "$root/gateway" >/dev/null
node=$("$kind" get nodes --name "$cluster" | head -n 1)
# load IMAGE: into the node unless it already has that image ID.
load() {
	local want have
	want=$(docker image inspect -f '{{.Id}}' "$1")
	have=$(docker exec "$node" crictl inspecti -o go-template --template '{{.status.id}}' "$1" 2>/dev/null || true)
	[ "$want" = "$have" ] && return 0
	echo "loading $1 into $cluster"
	"$kind" load docker-image --name "$cluster" "$1"
}
for img in "${images[@]}"; do docker image inspect "$img" >/dev/null 2>&1 || docker pull -q "$img" >/dev/null; done
for img in "$gateway_image" "${images[@]}"; do load "$img"; done

echo "== namespace $ns, secrets"
kubectl --context "$ctx" create namespace "$ns" --dry-run=client -o yaml | kubectl --context "$ctx" apply -f - >/dev/null
secret() { k create secret generic "$1" --dry-run=client -o yaml "${@:2}" | k apply -f - >/dev/null; }
pgurl() { printf 'postgres://%s:%s@postgres.%s.svc:5432/%s?sslmode=disable' "$1" "$(cat "$state/$1-db-password")" "$ns" "$1"; }
secret postgres --from-literal=password="$(cat "$state/postgres-password")"
secret litellm --from-literal=master-key="$(cat "$state/litellm-master-key")" --from-literal=database-url="$(pgurl litellm)"
secret gateway --from-literal=database-url="$(pgurl gateway)" --from-file=seal-key="$state/seal-key" \
	--from-file=gitlab-token="$gitlab_state/gateway-token" \
	--from-literal=multica-database-url="postgres://sandbox_gateway:$(cat "$state/multica-ro-password")@multica-pg.multica-sandbox.svc:5432/multica?sslmode=disable"

echo "== postgres: databases gateway and litellm"
k apply -f "$here/postgres.yaml" >/dev/null
k rollout status statefulset/postgres --timeout=180s >/dev/null
# Each role's password comes in on stdin, never in argv.
for db in gateway litellm; do
	k exec -i postgres-0 -- psql -U postgres -v ON_ERROR_STOP=1 -qAt >/dev/null <<SQL
SELECT 'CREATE ROLE $db LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$db')\gexec
ALTER ROLE $db PASSWORD '$(cat "$state/$db-db-password")';
SELECT 'CREATE DATABASE $db OWNER $db' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '$db')\gexec
SQL
done

echo "== Multica: read-only role sandbox_gateway"
kubectl --context "$ctx" -n multica-sandbox exec -i multica-pg-0 -- psql -U multica -d multica -v ON_ERROR_STOP=1 -qAt >/dev/null <<SQL
SELECT 'CREATE ROLE sandbox_gateway LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'sandbox_gateway')\gexec
ALTER ROLE sandbox_gateway PASSWORD '$(cat "$state/multica-ro-password")';
GRANT SELECT ON task_token, agent_task_queue, issue, "user", project_resource, workspace TO sandbox_gateway;
SQL

echo "== LiteLLM, the package mirror, gateway"
# A pod reads its ConfigMap and secrets at start, and the gateway image keeps
# its tag across builds: each Deployment carries a hash of its manifest, the
# secrets and the gateway image's ID, so it rolls when one of them moved and
# only then.
secrets_sum=$(cat "$state"/* "$gitlab_state/gateway-token" | sha256sum | cut -c1-12)
gateway_id=$(docker image inspect -f '{{.Id}}' "$gateway_image")
for d in litellm package-mirror gateway; do
	k apply -f "$here/$d.yaml" >/dev/null
	rev=$( (cat "$here/$d.yaml"; echo "$secrets_sum"; [ "$d" != gateway ] || echo "$gateway_id") | sha256sum | cut -c1-12)
	k patch deployment "$d" -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"sandbox-dev/rev\":\"$rev\"}}}}}" >/dev/null
done
for d in litellm package-mirror gateway; do k rollout status "deployment/$d" --timeout=300s >/dev/null; done
nodeip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$node")
echo "ready: gateway http://gateway.$ns.svc:8080, package mirror http://package-mirror.$ns.svc:4873 (in the cluster); LiteLLM http://$nodeip:30400 from the host (master key $state/litellm-master-key)"
