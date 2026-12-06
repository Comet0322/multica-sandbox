#!/usr/bin/env bash
# Checks that what the company applies needs only namespace-scoped rights:
# every object rendered from the kustomizations given is of a namespaced
# kind, and none grants rights or identity (no Role, RoleBinding or
# ServiceAccount, and so no cluster-scoped kind either).
#
#   deploy/company/check-namespaced.sh [KUSTOMIZATION_DIR...]
#
# Default: overlays/example and sandbox-service/istio. A kind is namespaced
# when the cluster of the current kubectl context serves it as one (kubectl
# api-resources); the kinds of CRDs that cluster may lack are listed below
# from their projects' documentation. Exit 1 names each object that fails.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
[ $# -gt 0 ] || set -- "$here/overlays/example" "$here/sandbox-service/istio"
# Namespaced kinds of CRDs a cluster may not have (Istio's networking API).
known=" ServiceEntry.networking.istio.io Sidecar.networking.istio.io "
# Namespaced, but they grant rights or identity.
refused=" Role.rbac.authorization.k8s.io RoleBinding.rbac.authorization.k8s.io ServiceAccount "

# KIND.GROUP of every namespaced resource the cluster serves (core: KIND).
kinds=$(kubectl api-resources --namespaced=true --no-headers | awk '{
	ver = $(NF-2); g = (ver ~ /\//) ? substr(ver, 1, index(ver, "/") - 1) : ""
	print (g == "" ? $NF : $NF "." g) }')
[ -n "$kinds" ] || { echo "check-namespaced: kubectl api-resources listed nothing" >&2; exit 2; }

# objects: KIND.GROUP NAME of each object in kustomize's output on stdin.
objects() {
	awk '
		function out() { if (kind != "") print kind (group == "" ? "" : "." group), name; kind = group = name = ""; meta = 0 }
		/^---$/ { out(); next }
		/^apiVersion: / { group = ($2 ~ /\//) ? substr($2, 1, index($2, "/") - 1) : "" }
		/^kind: / { kind = $2 }
		/^metadata:/ { meta = 1; next }
		/^[^ ]/ { meta = 0 }
		meta && /^  name: / { name = $2 }
		END { out() }'
}
bad=0 n=0
for dir in "$@"; do
	while read -r kg name; do
		n=$((n + 1))
		if [[ $refused == *" $kg "* ]]; then
			echo "FAIL: $dir: $kg $name grants rights"
			bad=1
		elif grep -qxF "$kg" <<<"$kinds" || [[ $known == *" $kg "* ]]; then
			echo "ok: ${dir#"$here"/}: $kg $name"
		else
			echo "FAIL: $dir: $kg $name is not of a namespaced kind"
			bad=1
		fi
	done < <(kubectl kustomize "$dir" | objects)
done
[ "$n" -gt 0 ] || { echo "check-namespaced: nothing rendered" >&2; exit 2; }
[ "$bad" = 0 ] || { echo "check-namespaced: some objects are not namespace-scoped" >&2; exit 1; }
echo "PASS: all $n objects of $* are of namespaced kinds; none is a Role, RoleBinding or ServiceAccount"
