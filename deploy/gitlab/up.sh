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
# pushed by no one, a protected CI variable DEPLOY_SECRET, a test script
# ci/test.sh), whose CI config is apps.gitlab-ci.yml in the project
# ci-config (main: no one pushes), one job that runs the test script and
# waits for a manual start on agent/ branches; an instance runner (shell
# executor); the user sandbox-gateway-bot, Maintainer of the group, and its
# personal access token for the gateway (api, read_repository,
# write_repository). Secrets go to $STATE (mode 700, outside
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

# project NAME: the project $group/NAME exists, its default branch main.
project() {
	local enc="$group%2F$1"
	[ "$(status GET "/projects/$enc")" = 200 ] && return 0
	echo "creating project $group/$1"
	gl POST /projects --data-urlencode "name=$1" --data-urlencode "path=$1" --data-urlencode "namespace_id=$group_id" \
		--data-urlencode visibility=private --data-urlencode initialize_with_readme=true --data-urlencode default_branch=main >/dev/null
	for _ in $(seq 30); do [ "$(status GET "/projects/$enc/repository/branches/main")" = 200 ] && break; sleep 1; done
}
# protect_main PROJECT PUSH_LEVEL: main is protected, pushed by PUSH_LEVEL (0
# no one, 40 Maintainers), merged by Maintainers.
protect_main() {
	local now
	now=$(gl GET "/projects/$1/protected_branches/main" | jq -c '[.push_access_levels[]?.access_level]')
	[ "$now" = "[$2]" ] && return 0
	echo "protecting main of ${1//%2F//}: push by level $2"
	gl DELETE "/projects/$1/protected_branches/main" >/dev/null 2>&1 || true
	gl POST "/projects/$1/protected_branches" --data-urlencode name=main \
		--data-urlencode "push_access_level=$2" --data-urlencode merge_access_level=40 >/dev/null
}
# put_file PROJECT PATH CONTENT: the file on main holds CONTENT. Not even root
# may push a main that no one may push, so main's protection is lifted for the
# write; the caller protects it again (protect_main).
put_file() {
	local enc=$1 f=${2//\//%2F} m
	if [ "$(status GET "/projects/$enc/repository/files/$f?ref=main")" != 200 ]; then
		m=POST
	elif [ "$(gl GET "/projects/$enc/repository/files/$f/raw?ref=main")" != "$(printf %s "$3")" ]; then
		m=PUT
	else
		return 0
	fi
	echo "writing $2 of ${enc//%2F//}"
	gl DELETE "/projects/$enc/protected_branches/main" >/dev/null 2>&1 || true
	gl "$m" "/projects/$enc/repository/files/$f" --data-urlencode branch=main \
		--data-urlencode "content=$3" --data-urlencode "commit_message=Seed $2" >/dev/null
}

# The CI configuration of the agents' projects lives in a project of its own,
# ci-config, whose main no one may push and which the gateway never lets an
# agent change (GATEWAY_GITLAB_CI_CONFIG_PROJECTS). Each project reads its
# config from there (its CI/CD setting ci_config_path), so the .gitlab-ci.yml
# a branch carries is not read. Every job on a branch under agent/, or in a
# merge request from one, waits for a member to start it, so a test script an
# agent changed runs only once a person has chosen to run it. Pipeline
# variables are refused (no one may set them), so a push option cannot steer
# the rules. The job says whether the protected DEPLOY_SECRET reached it,
# never its value (masked in the log anyway), and runs the project's test
# script, a file in the repository like any project's tests.
ci_config=ci-config
ci_file=apps.gitlab-ci.yml
gated_ci='# The CI of the sandbox-dev projects (ci_config_path '"$ci_file@$group/$ci_config"'):
# a project'"'"'s own .gitlab-ci.yml is not read. Jobs on a branch under
# agent/, and in a merge request from one, wait for a member to start them.
workflow:
  rules:
    - if: $CI_PIPELINE_SOURCE == "merge_request_event"
    - if: $CI_COMMIT_BRANCH && $CI_OPEN_MERGE_REQUESTS
      when: never
    - if: $CI_COMMIT_BRANCH

.agent-gate:
  rules:
    - if: $CI_COMMIT_BRANCH =~ /^agent\// || $CI_MERGE_REQUEST_SOURCE_BRANCH_NAME =~ /^agent\//
      when: manual
    - when: on_success

test:
  extends: .agent-gate
  script:
    - echo "CI config '"$ci_file@$group/$ci_config"' (protected)"
    - echo "CI of $CI_PROJECT_PATH at $CI_COMMIT_SHORT_SHA on $CI_COMMIT_REF_NAME (protected ref $CI_COMMIT_REF_PROTECTED)"
    - if [ -n "$DEPLOY_SECRET" ]; then echo "DEPLOY_SECRET present"; else echo "DEPLOY_SECRET absent"; fi
    - sh ci/test.sh
'
project "$ci_config"
put_file "$group%2F$ci_config" "$ci_file" "$gated_ci"
protect_main "$group%2F$ci_config" 0

# What each project's repository holds: its tests, and the .gitlab-ci.yml it
# had before its CI moved to ci-config (kept, unread, for an agent to change).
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
for p in app-a app-b; do
	enc="$group%2F$p"
	project "$p"
	settings=$(gl GET "/projects/$enc" | jq -r '"\(.ci_config_path) \(.ci_pipeline_variables_minimum_override_role)"')
	if [ "$settings" != "$ci_file@$group/$ci_config no_one_allowed" ]; then
		echo "$group/$p: CI config from $ci_file@$group/$ci_config, no pipeline variables"
		gl PUT "/projects/$enc" --data-urlencode "ci_config_path=$ci_file@$group/$ci_config" \
			--data-urlencode ci_pipeline_variables_minimum_override_role=no_one_allowed >/dev/null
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
	# No one may push the default branch, so even the gateway's Maintainer
	# token cannot push it whatever the gateway decides; work reaches it
	# through merge requests, merged by Maintainers.
	protect_main "$enc" 0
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

# The gateway's token. The company gives the gateway one token of a user
# with high rights but no admin: here the user sandbox-gateway-bot,
# Maintainer of the group, and its personal access token (api,
# read_repository, write_repository), minted by root as an admin would for
# a service account. The gateway uses it to read each member's role on a
# project and to clone, push and open merge requests. It is reused while it
# is valid and the bot's; the group access token it replaces is revoked.
bot=sandbox-gateway-bot
bot_id=$(gl GET "/users?username=$bot" | jq -r '.[0].id // empty')
if [ -z "$bot_id" ]; then
	echo "creating the user $bot"
	bot_id=$(gl POST /users --data-urlencode "username=$bot" --data-urlencode "name=Sandbox gateway" \
		--data-urlencode "email=$bot@noreply.$gitlab" --data-urlencode skip_confirmation=true \
		--data-urlencode "password=$(openssl rand -base64 24)Aa1!" | jq -r .id)
fi
if [ "$(gl GET "/groups/$group_id/members/$bot_id" | jq -r '.access_level // empty')" != 40 ]; then
	echo "making $bot a Maintainer of $group"
	gl DELETE "/groups/$group_id/members/$bot_id" >/dev/null 2>&1 || true
	gl POST "/groups/$group_id/members" --data-urlencode "user_id=$bot_id" --data-urlencode access_level=40 >/dev/null
fi
token_user() { curl -sS "$api/personal_access_tokens/self" -H "PRIVATE-TOKEN: $(cat "$state/gateway-token")" | jq -r '.user_id // empty'; }
if [ ! -s "$state/gateway-token" ] || [ "$(token_user)" != "$bot_id" ]; then
	echo "minting $bot's personal access token for the gateway"
	gl POST "/users/$bot_id/personal_access_tokens" -H 'Content-Type: application/json' -d "{
		\"name\": \"sandbox-gateway\", \"scopes\": [\"api\", \"read_repository\", \"write_repository\"],
		\"expires_at\": \"$(date -d '+364 days' +%F)\"}" | jq -j .token >"$state/gateway-token"
	[ -s "$state/gateway-token" ] || { echo "the personal access token was not created" >&2; exit 1; }
fi
for t in $(gl GET "/groups/$group_id/access_tokens" | jq -r '.[] | select(.name == "sandbox-gateway" and .active) | .id'); do
	echo "revoking the gateway's former group access token $t"
	gl DELETE "/groups/$group_id/access_tokens/$t" >/dev/null
done

cat >"$state/env" <<EOF
GATEWAY_GITLAB_URL=http://127.0.0.1:$port
GATEWAY_GITLAB_REPO_HOST=$gitlab
GATEWAY_GITLAB_TOKEN_FILE=$state/gateway-token
EOF
echo "ready: http://127.0.0.1:$port (root password in $state/root-password), in-network http://$gitlab"
echo "projects: $group/app-a, $group/app-b; gateway settings: $state/env"
