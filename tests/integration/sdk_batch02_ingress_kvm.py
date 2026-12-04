#!/usr/bin/env python3
"""Verify HTTPS, raw ingress, and private network policy on isolated KVM."""

import argparse
import base64
from contextlib import ExitStack, closing
from datetime import datetime, timedelta, timezone
import http.client
from ipaddress import ip_network
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile

from authorized_services_kvm import (
    NETWORK, PROGRAM, RECEIPTS, SERVICE_PORT, create_service, identity, machine, tls_setup, token,
    wait_for, write_service,
)
from guest_automatic_identity_kvm import guest_request
from managed_system_vsock import Platform, vsock_probe_binary
import sdk_bot_ingress_fixture


def serve(platform, ref, protocol, port):
    platform.guest(ref, ["systemd-run", "--unit=sdk-batch02-" + protocol, "/usr/bin/perl", PROGRAM, protocol, str(port)])
    table = "udp" if protocol == "udp" else "tcp"
    wait_for(lambda: f":{port:04X}".encode() in platform.guest(ref, ["cat", f"/proc/net/{table}"]))


def public_http(platform, host, receipt, credential=None):
    context = platform.tls[2]
    with socket.create_connection(("127.0.0.1", platform.port), timeout=45) as plain:
        with context.wrap_socket(plain, server_hostname=host) as conn:
            auth = f"Authorization: Bearer {credential}\r\n" if credential else ""
            conn.sendall(f"POST /receipt/{receipt} HTTP/1.1\r\nHost: {host}\r\n{auth}Content-Length: 0\r\nConnection: close\r\n\r\n".encode())
            with closing(http.client.HTTPResponse(conn)) as response:
                response.begin()
                return response.status, response.read()


def anonymous_management(platform, path):
    with closing(platform.api_connection()) as conn:
        conn.request("GET", "/v1/" + path)
        response = conn.getresponse()
        response.read()
        assert response.status == 401, (path, response.status)


def raw_echo(public_port, protocol, payload, timeout):
    kind = socket.SOCK_DGRAM if protocol == "udp" else socket.SOCK_STREAM
    with socket.socket(socket.AF_INET, kind) as conn:
        conn.settimeout(timeout)
        conn.connect(("127.0.0.1", public_port))
        conn.sendall(payload)
        return conn.recv(4096)


def named_https(platform, mid, ref, vanity=None):
    program = r"""
use IO::Socket::INET;
my ($port, $label) = @ARGV;
my $listener = IO::Socket::INET->new(LocalPort=>$port, Listen=>4, ReuseAddr=>1) or die $!;
while (my $client = $listener->accept()) {
    while (my $line = <$client>) { last if $line eq "\r\n"; }
    my $size = length($label);
    print $client "HTTP/1.1 200 OK\r\nContent-Length: $size\r\nConnection: close\r\n\r\n$label";
    close $client;
}
"""
    path = f"machines/{mid}"
    for offset, label in enumerate(("api", "web", "new-api")):
        port = SERVICE_PORT + offset
        platform.guest(ref, ["systemd-run", "--unit=named-https-" + label, "/usr/bin/perl", "-e", program, str(port), label])
        wait_for(lambda: f":{port:04X}".encode() in platform.guest(ref, ["cat", "/proc/net/tcp"]))

    def publish(label, port):
        operation = platform.complete(platform.change(path + "/services", "publish-" + label,
                                      dict(name=label, guest_port=port, protocol="http"), platform.app(path)))
        return platform.app(f"services/{operation['result']['service_id']}")

    api, web = publish("api", SERVICE_PORT), publish("web", SERVICE_PORT + 1)
    auth = token(platform, mid)
    if vanity is not None:
        from custom_proxy_domains_kvm import HOST

        domain = path + "/ingress/domains/" + HOST
        plan = platform.app(domain + "/plan?proxy_subdomains=true")
        assert plan["proxy_subdomains"] and any(record["name"] == "*." + HOST for record in plan["dns_records"]), plan
        initial = platform.change(domain, "confirm-proxy-subdomains", {"confirm": True, "proxy_subdomains": True},
                                  status=200, method="PUT")
        assert initial["state"] == "pending_dns", initial
        for record in plan["dns_records"]:
            vanity[record["name"]] = record["value"]
        wait_for(lambda: any(domain["host"] == HOST and domain["state"] == "active"
                             for domain in platform.app(path + "/ingress")["domains"]), timeout=60)
        assert public_http(platform, "api." + HOST, "private-custom-proxy")[0] == 401
        assert public_http(platform, HOST, "custom-main", auth) == (200, b"web")
        assert public_http(platform, "api." + HOST, "custom-api", auth) == (200, b"api")
        print(json.dumps({"case": "custom-proxy-domains", "hosts": [HOST, "api." + HOST],
                          "tls_verified": True, "correct_guest_ports": [web["guest_port"], api["guest_port"]]}))
        return
    for service, label in [(api, "api"), (web, "web")]:
        host = service["public_host"]
        assert host == f"{label}.sdk-batch02-ingress.owned-services.test", host
        assert public_http(platform, host, label)[0] == 401
        assert public_http(platform, host, label, auth) == (200, label.encode())
    service_path = "services/" + api["service_id"]
    headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "switch-api-port",
               "If-Match": f'"{api["revision"]}"'}
    platform.complete(platform.app(service_path, "PATCH", {"guest_port": SERVICE_PORT + 2}, headers, status=202))
    updated = platform.app(service_path)
    assert updated["public_host"] == api["public_host"] and updated["guest_port"] == SERVICE_PORT + 2
    assert public_http(platform, updated["public_host"], "switched", auth) == (200, b"new-api")
    assert public_http(platform, web["public_host"], "unchanged", auth) == (200, b"web")
    print(json.dumps({"case": "named-https", "hosts": [api["public_host"], web["public_host"]], "changed_port": updated["guest_port"]}))


def configure_named_https_certificate(platform_root, keys, gateway):
    helper = Path(__file__).resolve().parents[2] / "packaging/install/selfhost/selfhost_helper.py"
    command = [sys.executable, "-B", helper]
    subprocess.check_output([*command, "gen-server-tls", "--tls-dir", keys,
                             "--host", "127.0.0.1", "--apps-domain", gateway["apps_domain"]])
    config = platform_root / "generated-named-service.json"
    subprocess.check_output([*command, "write-platform-config", "--out", config,
                             "--state-dir", platform_root / "platform", "--templates-file", platform_root / "templates.json",
                             "--listen", "127.0.0.1:8333", "--public-origin", "https://127.0.0.1:8333",
                             "--tls-cert", keys / "server.pem", "--tls-key", keys / "server.key",
                             "--apps-domain", gateway["apps_domain"], "--official-sock", platform_root / "official.sock",
                             "--official-data-dir", platform_root / "official"])
    gateway.update(json.loads(config.read_text())["gateway"])
    assert gateway["named_service_tls"]["mode"] == "local_ca"


def private_policy(platform, case):
    isolated = case == "isolated-network"
    dns_field = "dns_name" if isolated else "machine_dns_name"
    peer, _, peer_ref = machine(platform, "allowed peer", "native")
    peer_path = f"machines/{peer}"
    write_service(platform, peer_ref)
    serve(platform, peer_ref, "tcp", SERVICE_PORT)

    def published_address():
        result = platform.app(peer_path + "/network")
        return result if result.get("state") == "published" and result.get(dns_field) else None

    address = wait_for(published_address)
    name = address[dns_field]
    if not isolated:
        assert name == "allowed-peer.machine.private", address

    def assert_policy(mid, networks):
        policy = platform.app(f"machines/{mid}/networks")
        assert policy["isolated"] and policy["networks"] == networks and policy["status"] == "applied", policy
        assert not platform.app(f"machines/{mid}/guest-access")["enabled"]

    def allow(machine_path, key, network="team"):
        network_path = machine_path + "/networks"
        revision = platform.app(network_path)["policy_revision"]
        result = platform.app(network_path, "PUT", {"networks": [network]},
                              {"If-Control-Epoch": platform.epoch, "Idempotency-Key": key,
                               "If-Match": f'"{revision}"'})
        assert result["status"] == "applied", result

    def stop(machine_path, key):
        ready = platform.wait_capability(machine_path, "lifecycle.stop", timeout=120)
        platform.complete(platform.change(machine_path + "/stop", f"stop-{key}", {}, ready))

    def delete(machine_path, key):
        platform.complete(platform.change(machine_path, f"delete-{key}", {}, platform.app(machine_path), method="DELETE"))

    def remove(machine_path, key):
        stop(machine_path, key)
        delete(machine_path, key)

    def current_exec(mid):
        ready = platform.app(f"machines/{mid}/wait?until=exec", timeout=120)["binding"]
        _, execution = platform.context(mid)
        assert execution["execution_epoch"] == ready["execution_epoch"], (ready, execution)
        return execution

    accepted = platform.change("machines", "create-network-source", dict(name="network test source", template_id="t_system",
                               runtime_instance_id=platform.serve_id, boot_mode="system", isolated=isolated, start=True,
                               resources=dict(cpu_count=1, memory_mib=512),
                               spec={"version": 1, "env": {"FIXTURE_VALUE": "captured"}, "labels": {"source": "original"}}))
    platform.complete(accepted)
    source = accepted["machine_id"]
    path = f"machines/{source}"
    ref = current_exec(source)
    write_service(platform, ref)
    if isolated:
        assert_policy(source, [])
        probe_binary = vsock_probe_binary(platform.args, platform.root)
        probe = platform.place_probe(ref, probe_binary)
        wait_for((platform.relay_dir / (ref["incarnation_id"] + ".sock")).is_socket)
        for action in ("machine.read", "local_bridge.read"):
            status, body = guest_request(platform, ref, probe, "POST", "guest/credential",
                                         body={"action": action, "target_machine_id": source})
            assert status == 403 and json.loads(body)["error"]["code"] == "PERMISSION_DENIED", (action, status)
        expires = (datetime.now(timezone.utc) + timedelta(minutes=15)).isoformat()
        platform.change("guest-grants", "source-read-grant", {
            "source_machine_id": source, "action": "machine.read", "scope": "self", "automatic": True,
            "expires_at": expires, "maximum_uses": 5,
        }, status=200)
        status, body = guest_request(platform, ref, probe, "POST", "guest/credential",
                                     body={"action": "machine.read", "target_machine_id": source})
        assert status == 200, (status, body)
        source_credential = json.loads(body)
        status, body = guest_request(platform, ref, probe, "GET", path, token=source_credential["token"])
        assert status == 200 and json.loads(body)["machine_id"] == source, status

        def reject_source_token(target_ref):
            assert datetime.fromisoformat(source_credential["expires_at"]) > datetime.now(timezone.utc)
            target_probe = platform.place_probe(target_ref, probe_binary)
            wait_for((platform.relay_dir / (target_ref["incarnation_id"] + ".sock")).is_socket)
            status, _ = guest_request(platform, target_ref, target_probe, "GET", path, token=source_credential["token"])
            assert status in (401, 403), status
    else:
        assert platform.app(path + "/guest-access")["enabled"]
        assert platform.guest(ref, ["/usr/bin/perl", PROGRAM, "send-tcp", str(SERVICE_PORT), name, "default-network"]) == b"default-network\n"
        allow(peer_path, "peer-team")

    platform.guest(ref, ["/bin/sh", "-ec", 'if getent ahostsv4 "$1" >/dev/null; then exit 1; fi', "dns", name])
    platform.guest(ref, ["/bin/sh", "-ec", 'if timeout 2 /usr/bin/perl "$1" send-tcp "$2" "$3" blocked; then exit 1; fi',
                         "tcp", PROGRAM, str(SERVICE_PORT), address["private_ipv4"]])
    if isolated:
        allow(peer_path, "peer-team")
    allow(path, "source-team")
    if isolated:
        assert_policy(source, ["team"])
    names = platform.guest(ref, ["getent", "ahostsv4", name]).decode().splitlines()
    assert {line.split()[0] for line in names} == {address["private_ipv4"]}, names
    assert platform.guest(ref, ["/usr/bin/perl", PROGRAM, "send-tcp", str(SERVICE_PORT), name, "named-success"]) == b"named-success\n"
    if not isolated:
        platform.complete(platform.change(peer_path, "rename-peer", {"name": "renamed peer"}, platform.app(peer_path), method="PATCH"))
        new_name = "renamed-peer.machine.private"
        renamed = wait_for(lambda: (item if (item := published_address()) and item[dns_field] == new_name else None))
        assert renamed["private_ipv4"] == address["private_ipv4"], renamed
        platform.guest(ref, ["/bin/sh", "-ec", 'if getent ahostsv4 "$1" >/dev/null; then exit 1; fi', "dns", name])
        assert platform.guest(ref, ["/usr/bin/perl", PROGRAM, "send-tcp", str(SERVICE_PORT), new_name, "renamed"]) == b"renamed\n"
        remove(peer_path, "peer")
        remove(path, "source")
        print(json.dumps({"case": case, "peer_dns": name, "default_network_tcp": True,
                          "denied_dns_and_tcp": True, "authorized_peer_tcp": True, "renamed_dns": new_name,
                          "machines_reclaimed": True}))
        return
    remove(peer_path, "peer")
    fork_view = platform.wait_capability(path, "state.independent_fork")
    fork = platform.complete(platform.change(path + "/forks", "fork-isolated",
                             {"child_name": "isolated fork", "isolated": False, "require_independent": True}, fork_view))
    child, = fork["children"]
    assert_policy(child["machine_id"], ["team"])
    reject_source_token(current_exec(child["machine_id"]))
    remove(f"machines/{child['machine_id']}", "fork")

    captured = platform.complete(platform.change(path + "/snapshots", "capture-isolated",
                                 {"name": "isolation-fixture", "purpose": "clone", "capture_mode": "vm", "staged": True}, platform.app(path)))
    snap = captured["result"]["snapshot_id"]
    snapshot_path = f"snapshots/{snap}"
    capture_revision = platform.app(snapshot_path)["revision"]
    try:
        stop(path, "source")
        other, _, other_ref = machine(platform, "restore peer", "native")
        other_path = f"machines/{other}"
        write_service(platform, other_ref)
        serve(platform, other_ref, "tcp", SERVICE_PORT)
        allow(other_path, "restore-peer", "restore-only")
        other_address = platform.app(other_path + "/network")
        assert other_address["state"] == "published", other_address

        for variant, networks in (("cleared", []), ("authorized", ["restore-only"])):
            restored = platform.change("restores", "restore-" + variant, {
                "from_snapshot": f"isolation-fixture@{snap}", "name": "isolated restore " + variant, "isolated": False,
                "spec": {"version": 1, "networks": networks, "env": {"FIXTURE_VALUE": variant}, "labels": {"copy": variant}},
            })
            platform.complete(restored)
            target = restored["machine_id"]
            target_path = f"machines/{target}"
            ready = platform.app(target_path + "/wait?until=exec", timeout=120)
            assert ready["binding"]["execution_epoch"] == 1, ready
            check = ('getent ahostsv4 "$2" >/dev/null; timeout 4 /usr/bin/perl "$1" send-tcp "$3" "$2" reached' if networks else
                     'if getent ahostsv4 "$2" >/dev/null; then exit 1; fi; '
                     'if timeout 2 /usr/bin/perl "$1" send-tcp "$3" "$4" denied; then exit 1; fi')
            command = ["/bin/sh", "-ec", 'printf "%s\n" "$FIXTURE_VALUE"; ' + check,
                       "network", PROGRAM, other_address["dns_name"], str(SERVICE_PORT), other_address["private_ipv4"]]
            headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "first-exec-" + variant,
                       "If-Match": f'"{ready["revision"]}"'}
            started = platform.app(target_path + "/exec", "POST", {"argv": command, "wait_seconds": 10}, headers)
            output_path = f"execs/{started['exec_id']}/output"
            output = wait_for(lambda: (page if (page := platform.app(output_path)).get("done") else None), timeout=35)
            assert output["exit_code"] == 0 and not output.get("gap"), output
            stdout = b"".join(base64.b64decode(item["data"]) for item in output["output"] if item["stream"] == "stdout")
            assert stdout == (variant + ("\nreached\n" if networks else "\n")).encode(), stdout
            assert_policy(target, networks)
            assert platform.app(target_path)["labels"] == {"source": "original", "copy": variant}
            _, target_ref = platform.context(target)
            assert target_ref["execution_epoch"] == ready["binding"]["execution_epoch"], (ready, target_ref)
            reject_source_token(target_ref)
            remove(target_path, "restore-" + variant)
        remove(other_path, "restore-peer")
        assert_policy(source, ["team"])
        assert platform.app(path)["labels"] == {"source": "original"}
        assert platform.app(snapshot_path)["revision"] == capture_revision
    finally:
        revision = platform.app(snapshot_path)["revision"]
        headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "delete-isolation-fixture",
                   "If-Match": f'"{revision}"'}
        platform.complete(platform.app(snapshot_path, "DELETE", {}, headers, status=202))
    delete(path, "source")
    print(json.dumps({"case": case, "peer_dns": name, "denied_dns_and_tcp": True, "denied_guest_credentials": True,
                      "authorized_peer_tcp": True, "source_token_rejected": True, "fork_kept_isolation": True,
                      "first_exec_restores": ["cleared", "authorized"], "machines_reclaimed": True}))


def egress_allowlist(platform):
    from sandbox_platform import Client
    from sdk_workflows_live import complete, delete

    grant = platform.change("tokens", "egress-fixture-token", {
        "label": "Egress test client", "scope": {"access": "manage"},
    }, status=200)
    with Client(platform.origin, grant["token"], verify=platform.tls[2]) as client, ExitStack() as cleanup:
        cleanup.callback(client.tokens.revoke, grant["token_id"], grant["revision"])
        machines = []
        for label in ("egress source", "egress peer", "egress alternate"):
            mid, _, execution = machine(platform, label, "native")
            cleanup.callback(delete, client, mid)
            address = platform.app(f"machines/{mid}/network")
            assert address["state"] == "published" and address["machine_dns_name"], address
            machines.append((mid, execution, address))
            write_service(platform, execution)
            serve(platform, execution, "tcp", SERVICE_PORT)

        source, peer, alternate = machines
        peer_name = peer[2]["machine_dns_name"]
        peer_ip = peer[2]["private_ipv4"]
        alternate_ip = alternate[2]["private_ipv4"]

        def replace(target, entries):
            mid, expected, _ = target
            rules = client.networks.get_egress_allowlist(mid)
            assert rules["available"], rules
            complete(client, client.networks.set_egress_allowlist(mid, entries, revision=rules["revision"]))
            active = client.networks.get_egress_allowlist(mid)
            assert active["available"] and active["entries"] == entries, active
            _, execution = platform.context(mid)
            assert identity(execution) == identity(expected), (expected, execution)

        def connect(target, destination, allowed=True):
            script = 'exec timeout 4 /usr/bin/perl "$1" send-tcp "$2" "$3" reached'
            if not allowed:
                script = 'if timeout 2 /usr/bin/perl "$1" send-tcp "$2" "$3" unexpected; then echo unexpected; fi'
            output = platform.guest(target[1], ["/bin/sh", "-ec", script, "egress", PROGRAM, str(SERVICE_PORT), destination])
            assert output == (b"reached\n" if allowed else b""), (target[0], destination, allowed, output)

        connect(source, peer_name)
        connect(source, alternate_ip)
        connect(peer, alternate_ip)
        replace(source, [peer_name])
        connect(source, peer_name)
        connect(source, alternate_ip, False)
        connect(peer, alternate_ip)
        replace(peer, ["none"])
        connect(peer, alternate_ip, False)
        connect(source, peer_name)
        replace(source, ["*.machine.private"])
        connect(source, alternate[2]["machine_dns_name"])
        replace(source, [peer_ip])
        connect(source, peer_ip)
        connect(source, alternate_ip, False)
        subnet = str(ip_network(alternate_ip + "/31", strict=False))
        replace(source, [subnet])
        connect(source, alternate_ip)
        replace(source, [])
        connect(source, peer_ip)
        connect(source, alternate_ip)
        connect(peer, alternate_ip, False)
        replace(peer, [])
        connect(peer, alternate_ip)

    print(json.dumps({"case": "egress-allowlist", "matched": ["hostname", "wildcard", "ip", "cidr"],
                      "hot_replacement": True, "independent_machines": True, "machines_reclaimed": True}))


def exercise(platform, case, sandboxctl, vanity=None):
    if case in ("private-dns", "isolated-network"):
        return private_policy(platform, case)
    if case == "egress-allowlist":
        return egress_allowlist(platform)
    mid, _, ref = machine(platform, "sdk batch02 ingress", "native")
    if case in ("named-https", "custom-proxy-domains"):
        return named_https(platform, mid, ref, vanity)
    path = f"machines/{mid}"
    host = f"vm-{mid.removeprefix('m_')}.owned-services.test"
    write_service(platform, ref)
    serve(platform, ref, "http", SERVICE_PORT + 1)
    service_id = create_service(platform, mid, "http", SERVICE_PORT + 1)
    if case == "https-public":
        assert public_http(platform, host, "anonymous-default") == (200, b"anonymous-default\n")
        private_host = platform.app("services/" + service_id)["public_host"]
        assert public_http(platform, private_host, "private-address")[0] == 401
        anonymous_management(platform, path)
        anonymous_management(platform, path + "/ssh-tunnel")
        print(json.dumps({"case": case, "machine_id": mid, "result": "anonymous default HTTPS, private named service, API and SSH fenced"}))
        return

    serve(platform, ref, "tcp", SERVICE_PORT)
    serve(platform, ref, "udp", SERVICE_PORT)
    protocols = {"protocols": ["tcp", "udp"]}
    if case == "guest-raw":
        cli = platform.place_probe(ref, sandboxctl)
        command = [str(cli), "--json", "guest", "publish-port", str(SERVICE_PORT), "--protocol", "tcp,udp"]
        guest_version = platform.guest(ref, [str(cli), "version"]).strip()
        assert guest_version == subprocess.check_output([sandboxctl, "version"]).strip()
        denied = platform.native(f"/instances/{ref['instance_id']}/guest/exec",
                                 dict(expected=ref, request=dict(command=command, timeout_seconds=30)))["result"]
        assert denied["exit_code"] != 0, denied
        error = json.loads(base64.b64decode(denied["stderr"]))
        assert error["status"] == 403 and error["error"]["code"] == "PERMISSION_DENIED", error
        assert platform.app(path + "/ingress")["raw_ports"] == []
        platform.change("guest-grants", "guest-raw-self", {
            "source_machine_id": mid, "action": "machine.ingress.publish", "automatic": True, "scope": "self",
            "maximum_uses": 2, "expires_at": "2090-01-01T00:00:00Z",
        }, status=200)
        mapping = json.loads(platform.guest(ref, command))
    else:
        mapping = platform.change(path + f"/ingress/raw/{SERVICE_PORT}", "sdk-raw", protocols, method="PUT", status=200)
    port = mapping["public_port"]
    wait_for(lambda: all(state["listener"] == "listening" for state in platform.app(path + "/ingress")["raw_ports"][0]["state"].values()))

    def access_activity():
        return platform.app(path + "/metrics")["platform"]

    def no_access_activity():
        activity = access_activity()
        return activity["active_access_holds"] == 0 and activity["wake_waiters"] == 0

    for protocol in ("tcp", "udp"):
        if case == "raw-standby":
            wait_for(lambda: platform.app(path + "/ingress")["raw_ports"][0]["wake_support"] == "standby")
            machine_view = platform.wait_capability(path, "lifecycle.standby")
            platform.complete(platform.change(path + "/standby", "park-" + protocol, {}, machine_view))
            assert platform.app(path)["power_state"] == "standby"
        payload = f"first-{protocol}\n".encode()
        assert raw_echo(port, protocol, payload, 40) == payload
        assert identity(platform.context(mid)[1]) == identity(ref)
        receipts = platform.guest(ref, ["cat", RECEIPTS]).decode().splitlines()
        assert receipts.count(payload.decode().strip()) == 1, receipts
        if case == "raw-standby":
            if protocol == "udp":
                # UDP has no FIN. Its public flow holds the live execution until the gateway's idle deadline.
                activity = access_activity()
                assert activity["active_access_holds"] > 0, activity
            wait_for(no_access_activity, timeout=55, interval=0.5)
    if case == "raw-standby":
        platform.complete(platform.change(path + "/hibernate", "hibernate", {}, platform.app(path)))
        asleep = platform.app(path)
        assert asleep["power_state"] == "hibernated"
        for protocol in ("tcp", "udp"):
            try:
                reply = raw_echo(port, protocol, b"must-not-wake\n", 2)
            except (TimeoutError, ConnectionError):
                reply = b""
            assert not reply, (protocol, reply)
            assert platform.app(path)["power_state"] == "hibernated"
        assert public_http(platform, host, "https-wakes") == (200, b"https-wakes\n")
        _, recovered = platform.context(mid)
        assert recovered["execution_epoch"] > ref["execution_epoch"]
    print(json.dumps({"case": case, "machine_id": mid, "tcp_first_packet": True, "udp_first_datagram": True,
                      "gateway_holds_drained": case == "raw-standby",
                      "hibernate_wake_via_https": case == "raw-standby"}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image"):
        parser.add_argument("--" + name, type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--sandboxctl", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--probe", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--cc", default="cc")
    parser.add_argument("--node", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--chromium", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--case", choices=("https-public", "named-https", "custom-proxy-domains", "https-bot", "raw-standby", "guest-raw", "host-bound-subdomains",
                                          "private-dns", "isolated-network", "egress-allowlist"), required=True)
    parser.add_argument("--work-dir", default="/var/tmp", type=Path)
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.case == "guest-raw" and args.sandboxctl is None:
        parser.error("guest-raw requires --sandboxctl")
    if args.case == "https-bot" and (args.node is None or args.chromium is None):
        parser.error("https-bot requires --node and --chromium")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("Linux KVM and root are required")
    if not args.isolated:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--net", "--",
                              sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"])
    with tempfile.TemporaryDirectory(prefix="sdk-ingress-", dir=args.work_dir) as directory, ExitStack() as stack:
        root = Path(directory)
        root.chmod(0o755)
        slice_name = f"smolvmsdkingress{os.getpid()}_{os.urandom(4).hex()}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        slice_name, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        stack.callback(subprocess.run, ["systemctl", "stop", slice_name], check=True)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = slice_name
        keys, tls, gateway = tls_setup(root)
        if args.case in ("https-public", "named-https"):
            configure_named_https_certificate(root, keys, gateway)
        provider = sdk_bot_ingress_fixture.setup(root, keys, gateway, stack) if args.case == "https-bot" else None
        if args.case == "host-bound-subdomains":
            import host_bound_subdomains_kvm

            tls_origins = host_bound_subdomains_kvm.setup(root, keys, stack)
        vanity = None
        if args.case == "custom-proxy-domains":
            import custom_proxy_domains_kvm

            vanity = custom_proxy_domains_kvm.setup(keys, gateway, stack)
        gateway.update(raw_public_host="127.0.0.1", raw_port_range=[46040, 46059])
        platform = Platform(args, root, stack, (NETWORK,), tls=tls, gateway=gateway, default_network=NETWORK["network_id"])
        try:
            platform.start()
            if provider is not None:
                sdk_bot_ingress_fixture.exercise(platform, provider)
            elif args.case == "host-bound-subdomains":
                host_bound_subdomains_kvm.exercise(platform, tls_origins)
            else:
                exercise(platform, args.case, args.sandboxctl, vanity)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                if (root / name).exists():
                    print(name, (root / name).read_text(errors="replace")[-1800:], file=sys.stderr)
            raise
        finally:
            platform.kill_vms()


if __name__ == "__main__":
    main()
