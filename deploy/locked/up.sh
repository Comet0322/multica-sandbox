#!/usr/bin/env bash
# Deploy what a locked sandbox reaches into the kind cluster sandbox-dev,
# namespace sandbox-locked: the sandbox gateway from the company's base
# (deploy/company/base/gateway, through the kind overlay gateway/), LiteLLM
# with a mock model, the package mirror (Verdaccio, the stand-in for the
# company's Nexus), and one Postgres for LiteLLM and for the administrator's
# key table the gateway reads. Rerunning it keeps the data and secrets and
# rolls the gateway only when its image, settings or secrets changed.
#
#   deploy/locked/up.sh     deploy, wait until ready
#   deploy/locked/down.sh   delete the namespace and the gateway's Multica role
#
# Needs the dev GitLab (deploy/gitlab/up.sh: the gateway's token) and
# the kind namespace multica-sandbox (deploy/k8s/dev/up.sh: Multica's
# Postgres, where this creates the read-only role sandbox_gateway). The
# locked runtime itself is the sandbox service's (sandbox-service.patch).
# The SQL is the company's (deploy/company/sql), run as kind's administrator.
#
# Secrets go to $STATE (mode 700, outside any checkout): postgres-password,
# gateway-keys-password, litellm-db-password, litellm-master-key,
# multica-ro-password. KIND names the kind binary (or the stand-in in
# .claude/skills/verify-sandbox-manager/scripts).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
state=${STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-locked}
gitlab_state=${GITLAB_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
# The sandbox service's dev state (its deploy/dev/.state): the resolver
# client's key, with which the gateway binds tokens to their sandbox.
service_state=${SANDBOX_SERVICE_STATE:-$root/../sandbox-service/deploy/dev/.state}
cluster=${KIND_CLUSTER:-sandbox-dev}
kind=${KIND:-$(command -v kind || echo "$root/.claude/skills/verify-sandbox-manager/scripts/kind")}
ctx=kind-$cluster
ns=sandbox-locked
gateway_image=multica-sandbox-gateway:dev
images=(ghcr.io/berriai/litellm-database:v1.110.2 verdaccio/verdaccio:6.11.2 postgres:16)
k() { kubectl --context "$ctx" -n "$ns" "$@"; }

[ -s "$gitlab_state/gateway-token" ] || { echo "no GitLab token in $gitlab_state: run deploy/gitlab/up.sh first" >&2; exit 1; }
[ -s "$service_state/client-resolver" ] || { echo "no resolver key in $service_state (set SANDBOX_SERVICE_STATE to the sandbox service's deploy/dev/.state)" >&2; exit 1; }
mkdir -p "$state" && chmod 700 "$state"
umask 077
for f in postgres-password gateway-keys-password litellm-db-password multica-ro-password; do
	[ -s "$state/$f" ] || openssl rand -hex 24 >"$state/$f"
done
# LiteLLM wants its master key to start with sk-.
[ -s "$state/litellm-master-key" ] || echo "sk-master-$(openssl rand -hex 24)" >"$state/litellm-master-key"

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
secret postgres --from-literal=password="$(cat "$state/postgres-password")"
secret litellm --from-literal=master-key="$(cat "$state/litellm-master-key")" \
	--from-literal=database-url="postgres://litellm:$(cat "$state/litellm-db-password")@postgres.$ns.svc:5432/litellm?sslmode=disable"
# The gateway's three secrets, as deploy/company/README.md names them.
secret multica-sandbox-gateway --from-file=gitlab-token="$gitlab_state/gateway-token" \
	--from-file=sandbox-resolver-key="$service_state/client-resolver" \
	--from-literal=keys-database-url="postgres://sandbox_gateway_keys:$(cat "$state/gateway-keys-password")@postgres.$ns.svc:5432/llm_keys?sslmode=disable" \
	--from-literal=multica-database-url="postgres://sandbox_gateway:$(cat "$state/multica-ro-password")@multica-pg.multica-sandbox.svc:5432/multica?sslmode=disable"

echo "== postgres: LiteLLM's database, the administrator's key table"
k apply -f "$here/postgres.yaml" >/dev/null
k rollout status statefulset/postgres --timeout=180s >/dev/null
# Each role's password comes in on stdin, never in argv.
k exec -i postgres-0 -- psql -U postgres -v ON_ERROR_STOP=1 -qAt >/dev/null <<SQL
SELECT 'CREATE ROLE litellm LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'litellm')\gexec
ALTER ROLE litellm PASSWORD '$(cat "$state/litellm-db-password")';
SELECT 'CREATE DATABASE litellm OWNER litellm' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'litellm')\gexec
SELECT 'CREATE DATABASE llm_keys' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'llm_keys')\gexec
SQL
# The key table belongs to the administrator (postgres here); the gateway's
# role may only read it.
{ printf "\\set password '%s'\n" "$(cat "$state/gateway-keys-password")"; cat "$root/deploy/company/sql/llm-keys.sql"; } |
	k exec -i postgres-0 -- psql -U postgres -d llm_keys -v ON_ERROR_STOP=1 -qAt >/dev/null

echo "== Multica: read-only role sandbox_gateway"
{ printf "\\set password '%s'\n" "$(cat "$state/multica-ro-password")"; cat "$root/deploy/company/sql/multica-readonly-role.sql"; } |
	kubectl --context "$ctx" -n multica-sandbox exec -i multica-pg-0 -- psql -U multica -d multica -v ON_ERROR_STOP=1 -qAt >/dev/null

echo "== LiteLLM, the package mirror, the gateway (deploy/company/base/gateway)"
# Before the gateway came from the company's base it was the Deployment
# gateway, with its own key database and seal key.
k delete deployment/gateway service/gateway secret/gateway --ignore-not-found >/dev/null
# LiteLLM's config is the Secret litellm-config now, no longer a ConfigMap.
k delete configmap/litellm --ignore-not-found >/dev/null
k apply -f "$here/litellm.yaml" -f "$here/package-mirror.yaml" >/dev/null
kubectl kustomize "$here/gateway" >"$state/gateway.rendered.yaml"
k apply -f "$state/gateway.rendered.yaml" >/dev/null
# A pod reads its config and secrets at start, and the gateway image keeps
# its tag across builds: each Deployment carries a hash of its manifest, the
# secrets and the gateway image's ID, so it rolls when one of them moved and
# only then.
secrets_sum=$(cat "$state"/*-password "$state/litellm-master-key" "$gitlab_state/gateway-token" "$service_state/client-resolver" | sha256sum | cut -c1-12)
gateway_id=$(docker image inspect -f '{{.Id}}' "$gateway_image")
for d in litellm package-mirror multica-sandbox-gateway; do
	case $d in
	multica-sandbox-gateway) manifest=$state/gateway.rendered.yaml ;;
	*) manifest=$here/$d.yaml ;;
	esac
	rev=$( (cat "$manifest"; echo "$secrets_sum"; [ "$d" != multica-sandbox-gateway ] || echo "$gateway_id") | sha256sum | cut -c1-12)
	k patch deployment "$d" -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"sandbox-dev/rev\":\"$rev\"}}}}}" >/dev/null
done
for d in litellm package-mirror multica-sandbox-gateway; do k rollout status "deployment/$d" --timeout=300s >/dev/null; done
nodeip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$node")
echo "ready: gateway http://multica-sandbox-gateway.$ns.svc:8080 ($(k get deployment multica-sandbox-gateway -o jsonpath='{.status.readyReplicas}') replicas), package mirror http://package-mirror.$ns.svc:4873 (in the cluster); LiteLLM http://$nodeip:30400 from the host (master key $state/litellm-master-key)"
