#!/usr/bin/env python3
"""Verify default HTTPS, raw standby wake, and Guest raw publication on KVM."""

import argparse
import base64
from contextlib import ExitStack, closing
import http.client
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
from managed_system_vsock import Platform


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


def named_https(platform, mid, ref):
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


def exercise(platform, case, sandboxctl):
    mid, _, ref = machine(platform, "sdk batch02 ingress", "native")
    if case == "named-https":
        return named_https(platform, mid, ref)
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
    parser.add_argument("--case", choices=("https-public", "named-https", "raw-standby", "guest-raw"), required=True)
    parser.add_argument("--work-dir", default="/var/tmp", type=Path)
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.case == "guest-raw" and args.sandboxctl is None:
        parser.error("guest-raw requires --sandboxctl")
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
        configure_named_https_certificate(root, keys, gateway)
        gateway.update(raw_public_host="127.0.0.1", raw_port_range=[46040, 46059])
        platform = Platform(args, root, stack, (NETWORK,), tls=tls, gateway=gateway)
        try:
            platform.start()
            exercise(platform, args.case, args.sandboxctl)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                if (root / name).exists():
                    print(name, (root / name).read_text(errors="replace")[-1800:], file=sys.stderr)
            raise
        finally:
            platform.kill_vms()


if __name__ == "__main__":
    main()
