#!/usr/bin/env python3
"""Check that the locked runtime's egress still covers Nexus's addresses.

    check-nexus-egress.py NEXUS_URL EGRESS_FILE|CIDR...

A NetworkPolicy names addresses, not hosts, and whether Nexus's addresses
stay the same is not known. This resolves the URL's host as a pod would
(the system resolver) and checks every address it gets against the ipBlock
CIDRs of the egress files (egress-multica-locked.yaml) and the CIDRs given.
Exit 0 when all are covered; 1 naming each address that is not, which then
belongs in the egress file before the namespace is rendered again; 2 on bad
arguments. Run it at deploy and on a schedule. Python 3, standard library.
"""
import ipaddress
import os
import re
import socket
import sys
import urllib.parse

CIDR = re.compile(r"""cidr:\s*["']?([0-9A-Fa-f:.]+/[0-9]+)""")


def blocks(args):
    nets = []
    for a in args:
        if os.path.isfile(a):
            with open(a, encoding="utf-8") as f:
                found = CIDR.findall(f.read())
            if not found:
                raise ValueError(f"{a} has no ipBlock cidr")
            nets += [ipaddress.ip_network(c, strict=False) for c in found]
        else:
            nets.append(ipaddress.ip_network(a, strict=False))
    return nets


def main(argv):
    if len(argv) < 3:
        print(__doc__.strip().splitlines()[2].strip(), file=sys.stderr)
        return 2
    url = urllib.parse.urlsplit(argv[1])
    if url.scheme not in ("http", "https") or not url.hostname:
        print(f"check-nexus-egress: {argv[1]!r} is not an http(s) URL", file=sys.stderr)
        return 2
    port = url.port or (443 if url.scheme == "https" else 80)
    try:
        nets = blocks(argv[2:])
    except (OSError, ValueError) as e:
        print(f"check-nexus-egress: {e}", file=sys.stderr)
        return 2
    try:
        infos = socket.getaddrinfo(url.hostname, port, proto=socket.IPPROTO_TCP)
    except socket.gaierror as e:
        print(f"FAIL: {url.hostname} does not resolve: {e}")
        return 1
    addrs = sorted({ipaddress.ip_address(i[4][0].split("%")[0]) for i in infos}, key=lambda a: (a.version, a))
    allowed = ", ".join(map(str, nets))
    missing = [a for a in addrs if not any(a in n for n in nets)]
    if missing:
        print(f"FAIL: {url.hostname} resolves to {', '.join(map(str, missing))}, "
              f"outside the allowed blocks ({allowed}); add them to the locked runtime's egress "
              f"(port {port}) and render its namespace again")
        return 1
    print(f"ok: {url.hostname} resolves to {', '.join(map(str, addrs))}, all within {allowed} (port {port})")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
