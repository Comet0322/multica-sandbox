#!/usr/bin/env bash
# Tests check-nexus-egress.py against hosts this machine resolves:
# localhost (the system resolver, /etc/hosts) and, when given, a real host.
#
#   deploy/company/sandbox-service/check-nexus-egress_test.sh [REAL_HOST]
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
check() { python3 -I "$here/check-nexus-egress.py" "$@"; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
bad=0
# expect CODE DESCRIPTION ARGS...: run the check, compare its exit code, and
# (for FAIL) that it names the addresses.
expect() {
	local want=$1 what=$2 out rc
	shift 2
	out=$(check "$@" 2>&1)
	rc=$?
	if [ "$rc" = "$want" ]; then echo "PASS: $what (exit $rc): $out"; else echo "FAIL: $what: exit $rc, want $want: $out"; bad=1; fi
}
local_addrs=$(getent ahosts localhost | awk '{print $1}' | sort -u | paste -sd' ')
printf -- '- to:\n    - ipBlock: {cidr: 127.0.0.0/8}\n    - ipBlock: {cidr: "::1/128"}\n  ports: [{port: 443, protocol: TCP}]\n' >"$work/match.yaml"
printf -- '- to:\n    - ipBlock: {cidr: 10.0.0.0/8}\n  ports: [{port: 443, protocol: TCP}]\n' >"$work/other.yaml"
echo "localhost resolves to: $local_addrs"
expect 0 "an egress file whose blocks cover localhost" https://localhost/repository/npm/ "$work/match.yaml"
expect 0 "CIDRs given that cover localhost" http://localhost:8081/ 127.0.0.0/8 ::1/128
expect 1 "blocks that do not cover localhost" https://localhost/ "$work/other.yaml"
out=$(check https://localhost/ "$work/other.yaml")
grep -qF "127.0.0.1" <<<"$out" && echo "PASS: the failure names the new address 127.0.0.1" || { echo "FAIL: the failure does not name 127.0.0.1: $out"; bad=1; }
expect 1 "a host that does not resolve" https://nexus.invalid/ "$work/match.yaml"
printf -- '- ports: [{port: 443, protocol: TCP}]\n' >"$work/no-block.yaml"
expect 2 "an egress file with no ipBlock" https://localhost/ "$work/no-block.yaml"
expect 2 "not a URL" localhost 127.0.0.0/8
if [ -n "${1:-}" ]; then
	addrs=$(getent ahostsv4 "$1" | awk '{print $1}' | sort -u)
	[ -n "$addrs" ] || { echo "FAIL: $1 does not resolve here"; exit 1; }
	first=$(head -n1 <<<"$addrs")
	expect 0 "$1 against /32s of its current IPv4 addresses" "https://$1/" $(sed 's|$|/32|' <<<"$addrs") ::/0
	expect 1 "$1 against one /32 of its $(wc -l <<<"$addrs") addresses, no IPv6" "https://$1/" "$first/32"
fi
exit "$bad"
