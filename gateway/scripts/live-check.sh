#!/usr/bin/env bash
# Live check of the gateway on the host against the kind namespace's Multica
# database and a fake LLM upstream (cmd/fake-llm). The key database is a
# schema of its own in the manager's dev database, dropped at the end.
#
#   gateway/scripts/live-check.sh TOKEN_FILE MEMBER_EMAIL
#
# TOKEN_FILE holds a task token (mat_) read from a pod; MEMBER_EMAIL is the
# member Multica names behind that task, who gets a made-up anthropic key.
# Prints each call's status and answer, the gateway's audit lines, and the
# added latency over 100 calls. STATE is the dev namespace's .state.
set -euo pipefail
token_file=$1 member=$2
here=$(cd "$(dirname "$0")/.." && pwd)
state=${STATE:-$here/../deploy/k8s/dev/.state}
work=$(mktemp -d)
gw=127.0.0.1:8898 up=127.0.0.1:8899
schema=gateway_live_$(openssl rand -hex 4)
mpsql() { kubectl --context kind-sandbox-dev -n multica-sandbox exec -i multica-pg-0 -- psql -U sandbox_manager -d sandbox_manager -qAtc "$1"; }
cleanup() {
	set +e
	kill "${gwpid:-}" "${uppid:-}" 2>/dev/null
	wait 2>/dev/null
	mpsql "DROP SCHEMA $schema CASCADE" && echo "dropped schema $schema"
	rm -rf "$work"
}
trap cleanup EXIT

(cd "$here" && go build -o "$work/" ./cmd/sandbox-gateway ./cmd/fake-llm)
umask 077
node=$(sed -E 's|.*@([^/]*)/.*|\1|' "$state/manager-db-url")
sed -n 's/^DATABASE_URL=//p' "$state/backend.env" | sed "s|@multica-pg:5432|@$node|" >"$work/multica-url"
mpsql "CREATE SCHEMA $schema"
echo "$(cat "$state/manager-db-url")&search_path=$schema" >"$work/db-url"
openssl rand -base64 32 >"$work/seal"
member_key="sk-ant-live-check-$(openssl rand -hex 8)"
echo "$member_key" >"$work/member-key"
export GATEWAY_DATABASE_URL_FILE=$work/db-url GATEWAY_SEAL_KEY_FILE=$work/seal \
	GATEWAY_MULTICA_DATABASE_URL_FILE=$work/multica-url GATEWAY_LISTEN=$gw \
	GATEWAY_ANTHROPIC_UPSTREAM=http://$up GATEWAY_OPENAI_UPSTREAM=http://$up
"$work/sandbox-gateway" key set -email "$member" -provider anthropic -key-file "$work/member-key"

"$work/fake-llm" -listen "$up" 2>"$work/upstream.log" &
uppid=$!
"$work/sandbox-gateway" >"$work/audit.jsonl" 2>"$work/gateway.log" &
gwpid=$!
for _ in $(seq 50); do curl -fsS "http://$gw/healthz" >/dev/null 2>&1 && break; sleep 0.2; done

token=$(cat "$token_file")
printf 'the member key sha256 prefix: %s\n' "$(printf %s "$member_key" | sha256sum | cut -c1-12)"
# call NAME PATH CREDENTIAL_HEADER [BODY]
call() {
	local body=${4:-'{"model":"claude-live-check","max_tokens":1}'}
	printf '\n%s\n' "$1"
	curl -sS -o "$work/out" -w '  status %{http_code}\n' -X POST "http://$gw$2" -H "$3" -H 'Content-Type: application/json' -d "$body"
	sed 's/^/  /' "$work/out"
	echo
}
call "live task token as x-api-key, anthropic" /llm/anthropic/v1/messages "x-api-key: $token"
call "live task token as bearer, anthropic" /llm/anthropic/v1/messages "Authorization: Bearer $token"
call "live task token, openai (the member has no openai key)" /llm/openai/v1/chat/completions "Authorization: Bearer $token"
call "random task token" /llm/anthropic/v1/messages "x-api-key: mat_$(openssl rand -hex 20)"
call "no token" /llm/anthropic/v1/messages "x-api-key: "
printf '\nstreaming, with the time each line arrived\n'
start=$(date +%s.%N)
curl -sSN -X POST "http://$gw/llm/anthropic/v1/messages" -H "x-api-key: $token" -d '{"stream":true}' |
	while IFS= read -r l; do
		if [ -n "$l" ]; then printf '  +%.1fs %s\n' "$(echo "$(date +%s.%N) - $start" | bc)" "$l"; fi
	done

# Added latency: 100 calls direct to the upstream, then through the gateway.
p50() {
	for _ in $(seq 100); do curl -s -o /dev/null -w '%{time_total}\n' -X POST "$1" -H "$2" -d '{"model":"m"}'; done |
		sort -n | sed -n 50p
}
direct=$(p50 "http://$up/v1/messages" "x-api-key: direct")
via=$(p50 "http://$gw/llm/anthropic/v1/messages" "x-api-key: $token")
printf '\np50 of 100 calls: direct %ss, through the gateway %ss\n' "$direct" "$via"
printf 'audit statuses of the gateway calls (status count): %s\n' "$(tail -n 100 "$work/audit.jsonl" | jq -r .status | sort | uniq -c | xargs)"

printf '\nupstream log (first 3 lines)\n'
head -n 3 "$work/upstream.log" | sed 's/^/  /'
printf '\naudit lines (first 6)\n'
head -n 6 "$work/audit.jsonl" | sed 's/^/  /'
if grep -qF -e "$token" -e "$member_key" "$work/audit.jsonl" "$work/gateway.log"; then
	echo "FAIL: the token or the key is in the gateway's output"
	exit 1
fi
echo "the gateway's output carries neither the token nor the key"
