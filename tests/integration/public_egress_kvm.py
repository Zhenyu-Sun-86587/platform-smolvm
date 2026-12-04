"""Controlled public-format destinations for the isolated egress KVM case."""

from contextlib import ExitStack
from ipaddress import ip_address, ip_network
import json
from pathlib import Path
import socket
import socketserver
import struct
import subprocess
import sys
from threading import Thread

from authorized_services_kvm import NETWORK, PROGRAM, SERVICE_PORT, identity, machine, wait_for, write_service


REPO = Path(__file__).resolve().parents[2]
UPSTREAM = "198.51.100.2"
EXACT = "exact.egress.test"
CHILD = "api.wild.egress.test"
APEX = "wild.egress.test"
OTHER = "other.egress.test"
RECORDS = {EXACT: "203.0.113.8", CHILD: "203.0.113.20", APEX: "203.0.113.34", OTHER: "203.0.113.35"}


class ExternalDNS(socketserver.BaseRequestHandler):
    def handle(self):
        query, sock = self.request
        if len(query) < 17 or query[4:6] != b"\0\1":
            return
        labels, cursor = [], 12
        while cursor < len(query) and query[cursor]:
            length = query[cursor]
            cursor += 1
            if length > 63 or cursor + length >= len(query):
                return
            labels.append(query[cursor:cursor + length].lower())
            cursor += length
        if cursor + 5 > len(query):
            return
        name = b".".join(labels).decode("ascii", errors="replace")
        with self.server.queries.open("a") as log:
            log.write(name + "\n")
        address = RECORDS.get(name)
        answer = b""
        if address and query[cursor + 1:cursor + 5] == b"\0\1\0\1":
            answer = b"\xc0\x0c" + struct.pack("!HHIH", 1, 1, 15, 4) + socket.inet_aton(address)
        flags = 0x8180 if address else 0x8183
        header = query[:2] + struct.pack("!HHHHH", flags, 1, bool(answer), 0, 0)
        sock.sendto(header + query[12:cursor + 5] + answer, self.client_address)


class ExternalTCP(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.settimeout(5)
        message = self.rfile.readline(256)
        if message.startswith(b"GET / HTTP/1."):
            for line in self.rfile:
                if line == b"\r\n":
                    break
            self.wfile.write(b"HTTP/1.1 200 OK\r\nContent-Length: 7\r\nConnection: close\r\n\r\nreached")
            return
        self.wfile.write(message)


def origin(root):
    (root / "external-netns").touch()
    wait_for((root / "external-network-configured").exists)
    with socketserver.UDPServer((UPSTREAM, 53), ExternalDNS) as dns, \
            socketserver.ThreadingTCPServer(("0.0.0.0", SERVICE_PORT), ExternalTCP) as tcp:
        dns.queries = root / "external-dns-queries"
        dns.queries.touch()
        Thread(target=dns.serve_forever, daemon=True).start()
        (root / "external-services").touch()
        tcp.serve_forever()


def prepare_external_network(platform, cleanup):
    root = platform.root
    if Path("/proc/self/ns/net").stat().st_ino == Path("/proc/1/ns/net").stat().st_ino:
        raise RuntimeError("public egress fixture must run in an isolated network namespace")
    external = subprocess.Popen(["unshare", "--net", "--", sys.executable, "-B", __file__, str(root)])

    def stop():
        external.terminate()
        external.wait(timeout=10)

    cleanup.callback(stop)
    wait_for((root / "external-netns").exists)
    peer = ["nsenter", "--target", str(external.pid), "--net", "--"]

    def ip(*args):
        subprocess.run(["ip", *args], check=True)

    ip("link", "add", "df-test-wan", "type", "veth", "peer", "name", "df-test-peer", "netns", str(external.pid))
    cleanup.callback(ip, "link", "del", "df-test-wan")
    ip("addr", "add", "198.51.100.1/24", "dev", "df-test-wan")
    ip("link", "set", "df-test-wan", "up")
    ip("route", "add", "default", "via", UPSTREAM, "dev", "df-test-wan")
    for argv in [("link", "set", "lo", "up"), ("addr", "add", UPSTREAM + "/24", "dev", "df-test-peer"),
                 ("link", "set", "df-test-peer", "up"), ("route", "add", "default", "via", "198.51.100.1"),
                 *(("addr", "add", address + "/32", "dev", "lo") for address in RECORDS.values())]:
        subprocess.run([*peer, "ip", *argv], check=True)
    (root / "external-network-configured").touch()
    wait_for((root / "external-services").exists)
    resolver = root / "egress-resolv.conf"
    resolver.write_text(f"nameserver {UPSTREAM}\n")
    return resolver


def prepare_uplink(platform, cleanup):
    root = platform.root
    resolver = prepare_external_network(platform, cleanup)
    # The installer normally targets PID 1 and writes /run state. Give it
    # a private PID view whose PID 1 shares exactly this isolated network.
    private_run = root / "installer-run"
    private_run.mkdir()
    script = REPO / "packaging/install/selfhost/selfhost-egress.sh"
    subnet = ip_network(NETWORK["cidr"])
    subprocess.run([
        "unshare", "--mount", "--propagation", "private", "--pid", "--fork", "--mount-proc",
        "--", "/bin/bash", "-euc", '''
            resolv=$(realpath -m /etc/resolv.conf)
            mount --bind "$1" /run
            if [[ $resolv == /run/* ]]; then
                mkdir -p "$(dirname "$resolv")"
                touch "$resolv"
            fi
            mount --bind "$2" "$resolv"
            mount -t sysfs sysfs /sys
            exec /bin/bash "$3" "$4" "$5" "$6"
        ''', "fixture", private_run, resolver, script,
        root / "catalog/network-namespaces", str(subnet), str(subnet[1]),
    ], check=True)
    subprocess.run(["ip", "link", "show", "df-out-host"], check=True, stdout=subprocess.DEVNULL)


def configure_guest_resolver(platform, execution):
    program = REPO / "guest/templates/system-debian/selfhost-dns.py"
    platform.guest(execution, ["/bin/sh", "-ec", '''
        cat > /run/fixture-selfhost-dns.py
        if ! systemctl is-active --quiet selfhost-dns.service; then
            systemd-run --unit=fixture-selfhost-dns /usr/bin/python3 /run/fixture-selfhost-dns.py
        fi
        /usr/bin/python3 /run/fixture-selfhost-dns.py configure
    '''], stdin=program.read_text())


def exercise(platform, serve, tls_origins):
    from sandbox_platform import Client
    from sdk_workflows_live import complete, delete
    from host_bound_subdomains_kvm import verify as verify_host_bound

    grant = platform.change("tokens", "egress-fixture-token", {
        "label": "Egress test client", "scope": {"access": "manage"},
    }, status=200)
    with Client(platform.origin, grant["token"], verify=platform.tls[2]) as client, ExitStack() as cleanup:
        cleanup.callback(client.tokens.revoke, grant["token_id"], grant["revision"])
        source, peer = guests = [machine(platform, label, "native") for label in ("egress source", "egress peer")]
        for mid, _, execution in guests:
            cleanup.callback(delete, client, mid)
            write_service(platform, execution)
            serve(platform, execution, "tcp", SERVICE_PORT)
            configure_guest_resolver(platform, execution)
        prepare_uplink(platform, cleanup)
        addresses = [platform.app(f"machines/{mid}/network") for mid, _, _ in guests]
        assert all(address["state"] == "published" and address["machine_dns_name"] for address in addresses), addresses

        def replace(target, entries):
            mid, _, expected = target
            complete(client, client.machines.set_egress_allow(mid, entries))
            active = client.machines.get_egress_allow(mid)
            assert active["available"] and active["entries"] == entries, active
            _, execution = platform.context(mid)
            assert identity(execution) == identity(expected), (expected, execution)

        def connect(target, destination, allowed=True):
            script = 'exec timeout 5 /usr/bin/perl "$1" send-tcp "$2" "$3" reached'
            if not allowed:
                script = 'if timeout 4 /usr/bin/perl "$1" send-tcp "$2" "$3" unexpected; then echo unexpected; fi'
            output = platform.guest(target[2], ["/bin/sh", "-ec", script, "egress", PROGRAM, str(SERVICE_PORT), destination])
            assert output == (b"reached\n" if allowed else b""), (target[0], destination, allowed, output)

        connect(source, EXACT)
        connect(source, RECORDS[OTHER])
        connect(peer, RECORDS[OTHER])
        replace(source, [EXACT])
        connect(source, EXACT)
        connect(source, OTHER, False)
        connect(source, RECORDS[OTHER], False)
        connect(peer, RECORDS[OTHER])
        replace(peer, ["none"])
        connect(peer, RECORDS[OTHER], False)
        connect(peer, addresses[0]["machine_dns_name"])
        verify_host_bound(client, peer[0], tls_origins)
        connect(source, EXACT)
        replace(source, ["*.wild.egress.test"])
        connect(source, CHILD)
        connect(source, APEX, False)
        replace(source, [RECORDS[EXACT]])
        connect(source, RECORDS[EXACT])
        connect(source, RECORDS[OTHER], False)
        subnet = str(ip_network((ip_address(RECORDS[CHILD]), 31), strict=False))
        replace(source, [subnet])
        connect(source, RECORDS[CHILD])
        connect(source, RECORDS[EXACT], False)
        replace(source, [])
        connect(source, RECORDS[OTHER])
        connect(peer, RECORDS[OTHER], False)
        replace(peer, [])
        connect(peer, RECORDS[OTHER])

    print(json.dumps({"case": "egress-allowlist", "matched": ["hostname", "wildcard", "ip", "cidr"],
                      "live_replacement": True, "private_dns_and_tcp_preserved": True, "host_bound_preserved": True,
                      "independent_machines": True, "machines_reclaimed": True}))


if __name__ == "__main__":
    origin(Path(sys.argv[1]))
