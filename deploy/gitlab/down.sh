#!/usr/bin/env bash
# Stop the dev GitLab up.sh started; its data stays for the next up.sh.
#
#   deploy/gitlab/down.sh         stop both containers
#   deploy/gitlab/down.sh purge   remove the containers, their volumes and $STATE
#
# Only the sandbox-dev-gitlab* containers and volumes are touched.
set -euo pipefail
state=${STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
containers=(sandbox-dev-gitlab-runner sandbox-dev-gitlab)
case "${1:-stop}" in
stop)
	for c in "${containers[@]}"; do docker stop "$c" >/dev/null 2>&1 && echo "stopped $c" || true; done
	;;
purge)
	for c in "${containers[@]}"; do docker rm -f "$c" >/dev/null 2>&1 && echo "removed $c" || true; done
	for v in sandbox-dev-gitlab-config sandbox-dev-gitlab-logs sandbox-dev-gitlab-data sandbox-dev-gitlab-runner-config; do
		docker volume rm "$v" >/dev/null 2>&1 && echo "removed volume $v" || true
	done
	rm -rf "$state" && echo "removed $state"
	;;
*)
	echo "usage: $0 [stop|purge]" >&2
	exit 2
	;;
esac
