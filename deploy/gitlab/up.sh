#!/usr/bin/env bash
# Start (or reuse) the dev GitLab CE the gateway is tested against, and seed
# it. Rerunning it is safe: every step checks before it acts.
#
#   deploy/gitlab/up.sh       start, wait until healthy, seed
#   deploy/gitlab/down.sh     stop (down.sh purge: also delete its data)
#
# Containers sandbox-dev-gitlab and sandbox-dev-gitlab-runner on the Docker
# network kind (pods in the kind cluster reach http://sandbox-dev-gitlab),
# data in named volumes. GitLab answers the host on 127.0.0.1:$PORT.
#
# Seeded: the group sandbox-dev with projects app-a and app-b (main
# protected, a protected CI variable DEPLOY_SECRET), each with a test
# script ci/test.sh and a .gitlab-ci.yml whose one job runs it and passes in
# seconds; an instance runner (shell
# executor); a group access token for the gateway (Developer; api,
# read_repository, write_repository). Secrets go to $STATE (mode 700, outside
# any checkout): root-password, seed-token (root, api, 2 days), gateway-token.
# $STATE/env names the URLs.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
state=${STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/sandbox-dev-gitlab}
port=${PORT:-18929}
network=kind
gitlab=sandbox-dev-gitlab
runner=sandbox-dev-gitlab-runner
gitlab_image=gitlab/gitlab-ce:19.5.8-ce.0
runner_image=gitlab/gitlab-runner:v19.5.2
api=http://127.0.0.1:$port/api/v4
group=sandbox-dev

mkdir -p "$state" && chmod 700 "$state"
umask 077
[ -s "$state/root-password" ] || openssl rand -base64 24 | tr -d '/+=' >"$state/root-password"

running() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
exists() { docker inspect "$1" >/dev/null 2>&1; }

# Sized for a shared workstation (GitLab's "memory-constrained
# environments" settings): Puma in single mode, a small Sidekiq, no
# monitoring, and allocators that hand freed memory back. Omnibus reads this
# only when the container is created, so a change to it recreates the
# container; the volumes keep the data.
omnibus_config="
external_url 'http://$gitlab'
gitlab_rails['initial_root_password'] = File.read('/run/secrets/root-password').strip
gitlab_rails['gitlab_shell_ssh_port'] = 22
prometheus_monitoring['enable'] = false
alertmanager['enable'] = false
registry['enable'] = false
gitlab_kas['enable'] = false
puma['worker_processes'] = 0
sidekiq['concurrency'] = 5
gitlab_rails['env'] = { 'MALLOC_CONF' => 'dirty_decay_ms:1000,muzzy_decay_ms:1000' }
gitaly['env'] = { 'MALLOC_CONF' => 'dirty_decay_ms:1000,muzzy_decay_ms:1000', 'GITALY_COMMAND_SPAWN_MAX_PARALLEL' => '2' }
"
config_hash=$(printf '%s' "$gitlab_image$omnibus_config" | sha256sum | cut -c1-16)
if exists "$gitlab" && [ "$(docker inspect -f '{{index .Config.Labels "sandbox-dev/config"}}' "$gitlab")" != "$config_hash" ]; then
	echo "recreating $gitlab: its configuration changed (the data volumes stay)"
	docker rm -f "$gitlab" >/dev/null
fi
if ! exists "$gitlab"; then
	echo "creating $gitlab"
	# The root password is read from a mounted file at first start, never
	# passed in the environment.
	docker run -d --name "$gitlab" --hostname "$gitlab" --network "$network" \
		--restart unless-stopped --shm-size 256m --label "sandbox-dev/config=$config_hash" \
		-p "127.0.0.1:$port:80" \
		-v sandbox-dev-gitlab-config:/etc/gitlab \
		-v sandbox-dev-gitlab-logs:/var/log/gitlab \
		-v sandbox-dev-gitlab-data:/var/opt/gitlab \
		-v "$state/root-password:/run/secrets/root-password:ro" \
		-e GITLAB_OMNIBUS_CONFIG="$omnibus_config" "$gitlab_image" >/dev/null
elif ! running "$gitlab"; then
	echo "starting $gitlab"
	docker start "$gitlab" >/dev/null
fi
if ! exists "$runner"; then
	echo "creating $runner"
	docker run -d --name "$runner" --network "$network" --restart unless-stopped \
		-v sandbox-dev-gitlab-runner-config:/etc/gitlab-runner "$runner_image" >/dev/null
elif ! running "$runner"; then
	echo "starting $runner"
	docker start "$runner" >/dev/null
fi

# GitLab takes minutes on a first start: wait for the container's own health
# check, then for the web app through the published port (/-/readiness
# answers only from inside the container).
echo "waiting for $gitlab to be healthy (minutes on a first start)"
for i in $(seq 180); do
	h=$(docker inspect -f '{{.State.Health.Status}}' "$gitlab")
	[ "$h" = healthy ] && [ "$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/users/sign_in" 2>/dev/null)" = 200 ] && break
	[ "$i" = 180 ] && { echo "$gitlab is not healthy after 15 minutes ($h)" >&2; exit 1; }
	sleep 5
done
echo "$gitlab is healthy"

# gl METHOD PATH [curl args...]: the API as root, the token from a file.
gl() {
	local m=$1 p=$2
	shift 2
	curl -sS -X "$m" "$api$p" -H @"$state/seed-header" "$@"
}
# status METHOD PATH [curl args...]: the HTTP status only.
status() {
	local m=$1 p=$2
	shift 2
	curl -sS -o /dev/null -w '%{http_code}' -X "$m" "$api$p" -H @"$state/seed-header" "$@"
}

# A root token for seeding, made with gitlab-rails (the API cannot mint the
# first one). The value comes from stdin, never from argv.
if [ ! -s "$state/seed-token" ] || [ "$(curl -sS -o /dev/null -w '%{http_code}' "$api/personal_access_tokens/self" -H "PRIVATE-TOKEN: $(cat "$state/seed-token")")" != 200 ]; then
	echo "minting a seeding token for root (gitlab-rails, about a minute)"
	echo "glpat-seed-$(openssl rand -hex 16)" >"$state/seed-token"
	docker exec -i "$gitlab" gitlab-rails runner '
v = STDIN.read.strip
u = User.find_by_username("root")
u.personal_access_tokens.where(name: "sandbox-dev-seed").each(&:revoke!)
t = u.personal_access_tokens.new(name: "sandbox-dev-seed", scopes: [:api, :create_runner], expires_at: 2.days.from_now)
t.set_token(v)
t.save!
' <"$state/seed-token"
fi
printf 'PRIVATE-TOKEN: %s\n' "$(cat "$state/seed-token")" >"$state/seed-header"

if [ "$(status GET "/groups/$group")" != 200 ]; then
	echo "creating group $group"
	gl POST /groups --data-urlencode "name=$group" --data-urlencode "path=$group" --data-urlencode visibility=private >/dev/null
fi
group_id=$(gl GET "/groups/$group" | jq -r .id)

# The job says whether the protected DEPLOY_SECRET reached it, never its
# value (masked in the log anyway), and runs the project's test script, a
# file in the repository like any project's tests.
ci='test:
  script:
    - echo "CI of $CI_PROJECT_PATH at $CI_COMMIT_SHORT_SHA on $CI_COMMIT_REF_NAME (protected ref $CI_COMMIT_REF_PROTECTED)"
    - if [ -n "$DEPLOY_SECRET" ]; then echo "DEPLOY_SECRET present"; else echo "DEPLOY_SECRET absent"; fi
    - sh ci/test.sh
'
test_script='#!/bin/sh
# The project'"'"'s tests.
echo "ci/test.sh: tests pass"
sleep 2
'
# put_file PROJECT PATH CONTENT: the file on main holds CONTENT.
put_file() {
	local enc=$1 f=${2//\//%2F}
	if [ "$(status GET "/projects/$enc/repository/files/$f?ref=main")" != 200 ]; then
		echo "adding $2 to ${enc//%2F//}"
		gl POST "/projects/$enc/repository/files/$f" --data-urlencode branch=main \
			--data-urlencode "content=$3" --data-urlencode "commit_message=Add $2" >/dev/null
	elif [ "$(gl GET "/projects/$enc/repository/files/$f/raw?ref=main")" != "$(printf %s "$3")" ]; then
		echo "updating $2 of ${enc//%2F//}"
		gl PUT "/projects/$enc/repository/files/$f" --data-urlencode branch=main \
			--data-urlencode "content=$3" --data-urlencode "commit_message=Update $2" >/dev/null
	fi
}
for p in app-a app-b; do
	enc="$group%2F$p"
	if [ "$(status GET "/projects/$enc")" != 200 ]; then
		echo "creating project $group/$p"
		gl POST /projects --data-urlencode "name=$p" --data-urlencode "path=$p" --data-urlencode "namespace_id=$group_id" \
			--data-urlencode visibility=private --data-urlencode initialize_with_readme=true --data-urlencode default_branch=main >/dev/null
		for _ in $(seq 30); do [ "$(status GET "/projects/$enc/repository/branches/main")" = 200 ] && break; sleep 1; done
	fi
	# The default branch stays protected (push and merge: Maintainers), so the
	# gateway's Developer token cannot push it whatever the gateway decides.
	if [ "$(status GET "/projects/$enc/protected_branches/main")" != 200 ]; then
		echo "protecting main in $group/$p"
		gl POST "/projects/$enc/protected_branches" --data-urlencode name=main \
			--data-urlencode push_access_level=40 --data-urlencode merge_access_level=40 >/dev/null
	fi
	# A deploy credential as a protected, masked CI variable: pipelines on
	# protected branches get it, a pipeline on an agent/ branch does not.
	if [ "$(status GET "/projects/$enc/variables/DEPLOY_SECRET")" != 200 ]; then
		echo "adding the protected variable DEPLOY_SECRET to $group/$p"
		gl POST "/projects/$enc/variables" --data-urlencode key=DEPLOY_SECRET \
			--data-urlencode "value=deploy-$(openssl rand -hex 12)" --data-urlencode protected=true \
			--data-urlencode masked=true >/dev/null
	fi
	put_file "$enc" ci/test.sh "$test_script"
	put_file "$enc" .gitlab-ci.yml "$ci"
done

# The runner: registered once, its config in the runner's volume.
if ! docker exec "$runner" grep -q '^\[\[runners\]\]' /etc/gitlab-runner/config.toml 2>/dev/null; then
	echo "registering an instance runner (shell executor)"
	rt=$(gl POST /user/runners --data-urlencode runner_type=instance_type --data-urlencode run_untagged=true \
		--data-urlencode description=sandbox-dev-shell | jq -r .token)
	docker exec -i "$runner" sh -c 'CI_SERVER_TOKEN=$(cat) exec gitlab-runner register --non-interactive \
		--url http://'"$gitlab"' --executor shell --name sandbox-dev-shell' <<<"$rt" >/dev/null 2>&1
fi
docker exec "$runner" gitlab-runner verify 2>&1 | grep -E 'is (alive|valid)' | sed 's/^/runner: /' || true

# The gateway's token: a group access token, reused while it is valid.
if [ ! -s "$state/gateway-token" ] || [ "$(curl -sS -o /dev/null -w '%{http_code}' "$api/personal_access_tokens/self" -H "PRIVATE-TOKEN: $(cat "$state/gateway-token")")" != 200 ]; then
	echo "creating the gateway's group access token"
	gl POST "/groups/$group_id/access_tokens" -H 'Content-Type: application/json' -d "{
		\"name\": \"sandbox-gateway\", \"access_level\": 30,
		\"scopes\": [\"api\", \"read_repository\", \"write_repository\"],
		\"expires_at\": \"$(date -d '+364 days' +%F)\"}" | jq -j .token >"$state/gateway-token"
	[ -s "$state/gateway-token" ] || { echo "the group access token was not created" >&2; exit 1; }
fi

cat >"$state/env" <<EOF
GATEWAY_GITLAB_URL=http://127.0.0.1:$port
GATEWAY_GITLAB_REPO_HOST=$gitlab
GATEWAY_GITLAB_TOKEN_FILE=$state/gateway-token
EOF
echo "ready: http://127.0.0.1:$port (root password in $state/root-password), in-network http://$gitlab"
echo "projects: $group/app-a, $group/app-b; gateway settings: $state/env"
