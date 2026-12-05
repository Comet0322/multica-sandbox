#!/usr/bin/env bash
# Prints the kind namespace's state directory (deploy/k8s/dev/.state) for
# the checkout this script is in. .state is gitignored, so a git worktree has
# none of its own: it then uses the main checkout's, the one up.sh wrote.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
state=$root/deploy/k8s/dev/.state
if [ ! -d "$state" ]; then
	main=$(dirname "$(git -C "$root" rev-parse --path-format=absolute --git-common-dir)")
	[ -d "$main/deploy/k8s/dev/.state" ] && state=$main/deploy/k8s/dev/.state
fi
echo "$state"
