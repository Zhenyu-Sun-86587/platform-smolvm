#!/usr/bin/env python3
"""Verify organization 20/21 with real Tailscale or NetBird peers and a KVM Guest.

Pass --provider tailscale or --provider netbird and the workspace
organization-test-tools directory to --tools. --network-only checks enrollment
and overlay traffic without a Platform or KVM Guest. Full runs also require
--bundle, --platformd and --system-image.
"""

import argparse
from contextlib import ExitStack, closing
from dataclasses import dataclass
import http.client
from http.server import BaseHTTPRequestHandler, HTTPServer
import importlib.util
import ipaddress
import json
import os
from pathlib import Path
import re
import shlex
import socket
import ssl
import subprocess
import sys
import tempfile
from threading import Thread
from urllib.parse import urlsplit
from uuid import uuid4

from authorized_services_kvm import NETWORK, SERVICE_PORT, tls_setup, write_service
from managed_system_vsock import Platform, start_fixture_worker_slice, wait_for
from organization_fixture import organization_fixture, report_failed_launch
from sdk_batch02_ingress_kvm import serve


PUBLIC = "198.18.0.1"
LAN = "nb-test-lan"  # Shared with the offline NetBird controller fixture.
TUNNELS = {"tailscale": "tailscale0", "netbird": "wt0"}
CLIENTS = ("member-a", "member-b")
CREDENTIAL = re.compile(r'(?i)(?:hskey|tskey)-[^\s,"]+')


def run(arguments, *, timeout=25, env=None, data=None):
    result = subprocess.run(arguments, input=data, capture_output=True, text=True, env=env, timeout=timeout)
    if result.returncode:
        detail = CREDENTIAL.sub("<test-key>", result.stderr.strip())[-500:]
        raise RuntimeError(f"{Path(arguments[0]).name} exited {result.returncode}: {detail}")
    return result.stdout


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=4)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def load_helper(directory, name):
    spec = importlib.util.spec_from_file_location(name, directory / (name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@dataclass
class Node:
    name: str
    directory: Path
    enter: tuple = ()
    overlay: str = ""

    def hosts(self, host, address):
        current = self.directory / "hosts"
        current.write_text("127.0.0.1 localhost\n" + f"{address} {host}\n")
        return current

    def command(self, arguments, hosts=None):
        prefix = self.enter
        if hosts:
            # The read-only root mount does not expose usable devices. Give
            # clients a private /dev for OpenSSH's /dev/null and randomness.
            prefix += ("bwrap", "--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev",
                       "--ro-bind", str(hosts), "/etc/hosts", "--")
        return [*prefix, *arguments]


def network_nodes(area, stack):
    nodes = {"edge": Node("edge", area / "edge")}
    nodes["edge"].directory.mkdir(mode=0o700)
    for index, name in enumerate((*CLIENTS, "outsider"), start=2):
        keeper = subprocess.Popen(["unshare", "--net", "sleep", "infinity"])
        stack.callback(stop, keeper)
        namespace = Path(f"/proc/{keeper.pid}/ns/net")
        wait_for(lambda: namespace.stat().st_ino != os.stat("/proc/self/ns/net").st_ino, timeout=5)
        directory = area / name
        directory.mkdir(mode=0o700)
        node = Node(name, directory, ("nsenter", "--net=" + str(namespace), "--"))
        nodes[name] = node
        outside, inside = f"vpn-lan{index}", "underlay0"
        run(["ip", "link", "add", outside, "type", "veth", "peer", "name", inside])
        run(["ip", "link", "set", outside, "master", LAN, "up"])
        run(["ip", "link", "set", inside, "netns", str(keeper.pid)])
        run(node.command(["ip", "link", "set", "lo", "up"]))
        run(node.command(["ip", "addr", "add", f"198.18.0.{index}/24", "dev", inside]))
        run(node.command(["ip", "link", "set", inside, "up"]))
    return nodes


def tunnel_address(node, interface):
    try:
        links = json.loads(run(node.command(["ip", "-j", "-4", "addr", "show", "dev", interface])))
    except RuntimeError:
        return None
    network = ipaddress.ip_network("100.64.0.0/10")
    for link in links:
        for entry in link["addr_info"]:
            address = entry.get("local")
            if address and ipaddress.ip_address(address) in network:
                return address
    return None


def peer_daemon(node, stack, command, sock, env, *, current_sysfs=False):
    # Limit the daemon's writable state to its own fixture directory.
    sandbox = ["bwrap", "--die-with-parent", "--ro-bind", "/", "/",
               "--dev-bind", "/dev", "/dev", "--tmpfs", "/var/lib",
               "--tmpfs", "/run", "--tmpfs", "/tmp", "--tmpfs", "/var/log",
               "--bind", str(node.directory), str(node.directory)]
    if current_sysfs:
        sysfs = node.directory / "sysfs"
        sysfs.mkdir()
        run(node.command(["mount", "-t", "sysfs", "-o", "ro,nosuid,nodev,noexec", "sysfs", sysfs]))
        stack.callback(run, ["umount", sysfs])
        for path in ("devices/virtual/net", "class/net"):
            sandbox.extend(("--ro-bind", str(sysfs / path), "/sys/" + path))
    sandbox.append("--")
    with (node.directory / "daemon.log").open("w") as log:
        proc = subprocess.Popen(node.command(sandbox + command), env=env, stdout=log, stderr=log)
    stack.callback(stop, proc)

    def ready():
        if proc.poll() is not None:
            detail = CREDENTIAL.sub("<test-key>", (node.directory / "daemon.log").read_text(errors="replace"))[-500:]
            raise RuntimeError(f"{node.name} VPN daemon exited: {detail}")
        return sock.is_socket()

    wait_for(ready, timeout=10, interval=.05)
    return sandbox


def tailnet(area, tools, callback):
    import yaml

    helper = load_helper(tools, "check-tailnet")
    programs = tools / "bin"
    run(["ip", "link", "add", LAN, "type", "bridge"])
    run(["ip", "addr", "add", PUBLIC + "/24", "dev", LAN])
    run(["ip", "link", "set", LAN, "up"])
    cert, private = area / "server.crt", area / "server.key"
    run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
         "-subj", "/CN=Tailnet CI", "-addext", "subjectAltName=IP:" + PUBLIC,
         "-keyout", private, "-out", cert])
    env = {**os.environ, "SSL_CERT_FILE": str(cert), "XDG_CACHE_HOME": str(area)}
    config = area / "headscale.yaml"
    url = "https://" + PUBLIC + ":8443"
    settings = yaml.safe_load((tools / "headscale-config-example.yaml").read_text())
    settings.update(server_url=url, listen_addr=PUBLIC + ":8443", tls_cert_path=str(cert),
                    tls_key_path=str(private), unix_socket=str(area / "headscale.sock"), disable_check_updates=True)
    settings["noise"]["private_key_path"] = str(area / "noise.key")
    settings["database"]["sqlite"]["path"] = str(area / "network.db")
    settings["derp"].update(urls=[], auto_update_enabled=False)
    settings["derp"]["server"].update(enabled=True, private_key_path=str(area / "derp.key"), ipv4=PUBLIC)
    settings["dns"].update(base_domain="fixture.test", override_local_dns=False, nameservers={"global": [], "split": {}})
    settings["logtail"]["enabled"] = False
    config.write_text(yaml.safe_dump(settings))
    with ExitStack() as stack:
        helper.serve(stack, [programs / "headscale", "serve", "-c", config],
                     area / "headscale.sock", area / "headscale.log", env)
        ctl = [programs / "headscale", "-c", config, "-o", "json"]
        user = json.loads(helper.run(ctl + ["users", "create", "fixture"], env))
        key = json.loads(helper.run(ctl + ["preauthkeys", "create", "--user", str(user["id"]), "--reusable"], env))
        auth = area / "test-auth"
        auth.write_text(key["key"])
        auth.chmod(0o600)
        nodes = network_nodes(area, stack)
        for name in ("edge", *CLIENTS):
            node = nodes[name]
            sock = node.directory / "daemon.sock"
            sandbox = peer_daemon(node, stack, [programs / "tailscaled", "--no-logs-no-support", "--tun=tailscale0",
                                   "--state=" + str(node.directory / "state"), "--statedir=" + str(node.directory),
                                   "--socket=" + str(sock)], sock, env, current_sysfs=True)
            try:
                run(node.command(sandbox + [programs / "tailscale", "--socket=" + str(sock), "up", "--login-server=" + url,
                    "--auth-key=file:" + str(auth), "--hostname=" + name, "--accept-dns=false", "--netfilter-mode=off", "--timeout=18s"]),
                    env=env)
            except RuntimeError as error:
                log = CREDENTIAL.sub("<test-key>", (node.directory / "daemon.log").read_text(errors="replace"))[-2200:]
                raise RuntimeError(f"{name} enrollment failed: {error}\n{log}") from None
            node.overlay = wait_for(lambda: tunnel_address(node, TUNNELS["tailscale"]), timeout=15)
        registered = json.loads(helper.run(ctl + ["nodes", "list"], env))
        assert len(registered) == 3
        callback(nodes, "")


def netbird(area, tools, callback):
    helper = load_helper(tools, "check-netbird")

    def peers(area, binary, cert, url, key, list_peers):
        auth = area / "test-auth"
        auth.write_text(key)
        auth.chmod(0o600)
        env = {**os.environ, "SSL_CERT_FILE": str(cert)}
        with ExitStack() as stack:
            nodes = network_nodes(area, stack)
            for name in ("edge", *CLIENTS):
                node = nodes[name]
                sock = node.directory / "daemon.sock"
                cli = [binary, "--daemon-addr", "unix://" + str(sock), "--log-file", "console"]
                sandbox = peer_daemon(node, stack, cli + ["service", "run", "-c", str(node.directory / "config.json")],
                                      sock, env)
                run(node.command(sandbox + cli + ["up", "--management-url", url, "--hostname", name,
                                 "--setup-key-file", str(auth), "--disable-dns"]), env=env)
                node.overlay = wait_for(lambda: tunnel_address(node, TUNNELS["netbird"]), timeout=15)

            def connected():
                online = {peer["ip"] for peer in list_peers() if peer["connected"]}
                return all(nodes[name].overlay in online for name in ("edge", *CLIENTS))

            wait_for(connected, timeout=20)
            callback(nodes, url)

    # Reuse the fixture's TLS controller, bridge, official admin bootstrap and
    # setup key, then use two independent client namespaces and an outsider.
    helper.test_peers = peers
    helper.check(area, tools / "bin" / "netbird-server", peers=True)


def inspect_transport(spec):
    """Run inside the requesting node so the socket opens on its own route."""
    hostname, port = spec["host"], spec["port"]
    target = spec.get("address") or hostname
    payload = spec.get("payload", "").encode()
    timeout = spec.get("timeout", 8)
    protocol = spec["protocol"]
    if protocol == "https":
        context = ssl.create_default_context(cafile=spec["ca"])
        connection = http.client.HTTPSConnection(hostname, port, context=context, timeout=timeout)
        connection._create_connection = lambda _, timeout=None, source_address=None: socket.create_connection(
            (target, port), timeout, source_address)
        with closing(connection):
            connection.request(spec.get("method", "POST"), spec.get("path", "/"),
                               body=payload, headers=spec.get("headers", {}))
            response = connection.getresponse()
            return {"status": response.status, "forwarding": response.getheader("X-Sandbox-Forwarding"),
                    "body": response.read().decode("utf-8", errors="replace")}
    if protocol == "tcp":
        with socket.create_connection((target, port), timeout) as connection:
            connection.sendall(payload)
            with connection.makefile("rb") as reply:
                return {"body": reply.readline(4096).decode()}
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as connection:
        connection.settimeout(timeout)
        connection.connect((target, port))
        connection.send(payload)
        return {"body": connection.recv(4096).decode()}


def probe(node, cert, protocol, host, port, *, hosts=None, **options):
    arguments = node.command([sys.executable, "-B", __file__, "--probe"], hosts)
    data = json.dumps({"protocol": protocol, "host": host, "port": port, "ca": str(cert), **options})
    return json.loads(run(arguments, data=data, timeout=20))


class VPNPlatform(Platform):
    def api_connection(self, timeout=15):
        return http.client.HTTPSConnection(PUBLIC, self.port, context=self.tls[2], timeout=timeout)

    def spawn(self, command, log):
        if log == "worker.log":
            self.worker.parent.chmod(0o711)
        if log == "platform.log":
            config = Path(command[-1])
            settings = json.loads(config.read_text())
            bind = "0.0.0.0" if self.args.listen_any else PUBLIC
            self.origin = f"https://{PUBLIC}:{self.port}"
            settings["api"].update(listen=f"{bind}:{self.port}", public_origin=self.origin)
            config.chmod(0o600)
            config.write_text(json.dumps(settings))
        return super().spawn(command, log)


def gateway_tls(root):
    keys, tls, gateway = tls_setup(root)
    extensions = keys / "vpn-server.ext"
    extensions.write_text(f"subjectAltName=IP:{PUBLIC},IP:127.0.0.1,DNS:*.{gateway['apps_domain']}\nextendedKeyUsage=serverAuth\n")
    run(["openssl", "x509", "-req", "-in", keys / "server.csr", "-CA", keys / "ca.pem",
         "-CAkey", keys / "ca.key", "-CAcreateserial", "-days", "1", "-extfile", extensions, "-out", tls[0]])
    gateway.update(raw_public_host=PUBLIC, raw_port_range=[46040, 46059])
    return keys, tls, gateway


def witness_network(provider, nodes):
    addresses = {nodes[name].overlay for name in ("edge", *CLIENTS)}
    assert len(addresses) == 3, addresses
    for name in CLIENTS:
        args = nodes[name].command(["ping", "-I", TUNNELS[provider], "-c", "2", "-W", "2", nodes["edge"].overlay])
        wait_for(lambda: run(args, timeout=8), timeout=35, retry=(RuntimeError, subprocess.TimeoutExpired))
    assert run(nodes["outsider"].command(["ping", "-c", "1", "-W", "2", PUBLIC]))
    print(json.dumps({"vpn": provider, "gateway": nodes["edge"].overlay,
                      "enrolled_clients": len(CLIENTS), "overlay_round_trips": True, "outsider_underlay": True}), flush=True)


def verify_overlay_https(provider, nodes, root):
    root.mkdir()
    keys, tls, gateway = gateway_tls(root)
    host = "verify." + gateway["apps_domain"]

    class Receipt(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def do_POST(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"overlay\n")

    address = nodes["edge"].overlay
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(*tls[:2])
    with HTTPServer((address, 0), Receipt, bind_and_activate=False) as server:
        server.socket.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, TUNNELS[provider].encode() + b"\0")
        server.server_bind()
        server.server_activate()
        server.socket = context.wrap_socket(server.socket, server_side=True)
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            for name in CLIENTS:
                node = nodes[name]
                reply = probe(node, keys / "ca.pem", "https", host, server.server_port, hosts=node.hosts(host, address))
                assert (reply["status"], reply["body"]) == (200, "overlay\n"), reply
            denied = probe(nodes["outsider"], keys / "ca.pem", "https", host, server.server_port, address=PUBLIC, timeout=2)
            assert denied.get("error") in ("ConnectionRefusedError", "TimeoutError"), denied
        finally:
            server.shutdown()
            thread.join()
    print(json.dumps({"vpn": provider, "tls_verified_on_overlay": True, "test_listener_publicly_unreachable": True}), flush=True)


def ssh_identity(platform, reference, keys):
    key = keys / "vpn-ssh"
    run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key])
    command = [
        "/bin/sh", "-ec", '''
        install -d -m 0700 /root/.ssh
        install -d -m 0755 /run/sshd
        printf '%s\n' "$1" > /root/.ssh/authorized_keys
        chmod 0600 /root/.ssh/authorized_keys
        ssh-keygen -A
        systemctl start ssh.service || systemctl start sshd.service
        cat /etc/ssh/ssh_host_ed25519_key.pub
        ''', "vpn-ssh", key.with_suffix(".pub").read_text().strip(),
    ]
    host_key = platform.guest(reference, command).decode().split()[:2]
    wait_for(lambda: b":0016 " in platform.guest(reference, ["cat", "/proc/net/tcp"]), timeout=18)
    assert len(host_key) == 2 and host_key[0] == "ssh-ed25519", host_key
    return key, " ".join(host_key)


def launch(platform, account, organization, name):
    accepted = account.change("machines", {
        "name": name, "template_id": "t_system", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 1, "memory_mib": 512},
        "lifecycle_policy": {"auto_standby": False, "auto_hibernate": False},
    }, organization=organization, status=202)
    operation_id = accepted["operation_id"]
    try:
        settled = account.app(f"operations/{operation_id}/wait?until=terminal",
                              organization=organization, timeout=175)
        assert settled["state"] == "succeeded", settled
    except (AssertionError, OSError, RuntimeError):
        report_failed_launch(platform, operation_id, (account.password, account.cookie, account.csrf),
                             sanitize=lambda message: CREDENTIAL.sub("<test-key>", message))
        raise
    mid = settled["machine_id"]
    path = "machines/" + mid
    view = account.app(path, organization=organization)
    reference = platform.native(f"/machines/{view['runtime_name']}/execution")
    wait_for(lambda: platform.guest(reference, ["cat", "/proc/1/comm"]) == b"systemd\n", retry=(RuntimeError, OSError))
    return path, view, reference


def exercise(platform, keys, nodes, management_url, enrollment):
    fixture = organization_fixture(platform)
    primary, secondary = fixture.primary, fixture.secondary
    member, admin, owner = fixture.member, fixture.admin, fixture.owner
    edge, outsider = nodes["edge"], nodes["outsider"]
    case = platform.args.provider
    ca = keys / "ca.pem"
    path, machine, reference = launch(platform, member, primary, "vpn-fixture-primary")
    second_path, _, second_ref = launch(platform, member, secondary, "vpn-fixture-secondary")
    def setup_https(organization, target, ref):
        write_service(platform, ref)
        serve(platform, ref, "http", SERVICE_PORT + 1)
        info = member.app(target + "/ingress", organization=organization)["settings"]
        member.change(target + "/ingress/settings", {
            "https_mode": "manual", "https_port": SERVICE_PORT + 1,
            "https_protocol": "http", "https_public": True,
        }, method="PUT", organization=organization, headers={"If-Match": f'"{info["revision"]}"'})

    setup_https(primary, path, reference)
    setup_https(secondary, second_path, second_ref)
    host = urlsplit(wait_for(lambda: member.app(path, organization=primary).get("web_url"))).hostname
    second_host = urlsplit(wait_for(lambda: member.app(second_path, organization=secondary).get("web_url"))).hostname
    app_domain = platform.gateway["apps_domain"]
    assert (host, second_host) == (f"vpn-fixture-primary.{app_domain}", f"vpn-fixture-secondary.{app_domain}")
    unknown = f"unknown-{uuid4().hex}.{app_domain}"

    def https(node, machine_host, receipt, **options):
        return probe(node, ca, "https", machine_host, platform.port, path="/receipt/" + receipt, **options)

    def reaches(reply, receipt):
        assert (reply["status"], reply["body"]) == (200, receipt + "\n"), reply

    reaches(https(outsider, host, "before-vpn", address=PUBLIC), "before-vpn")
    reaches(https(outsider, second_host, "other-organization", address=PUBLIC), "other-organization")
    setting = {"provider": case, "interface": TUNNELS[case], "address": edge.overlay}
    if management_url:
        setting["management_url"] = management_url
    enrollment.write_text(json.dumps([{"organization_id": primary, **setting}]))
    admin.change("organization/vpn", setting, method="PUT", organization=primary)

    def active():
        state = admin.app("organization/vpn", organization=primary)
        if state["state"] == "listener_error":
            raise AssertionError(state)
        return state if state["state"] == "active" else None

    registered = wait_for(active, timeout=22)
    assert registered["vpn"]["provider"] == case and registered["vpn"]["address"] == edge.overlay, registered
    if management_url:
        assert registered["vpn"]["management_url"] == management_url, registered
    record = [item for item in registered["dns_records"] if item["name"] == host and item["type"] == "A"]
    assert len(record) == 1 and record[0]["value"] == edge.overlay, registered

    wrong = https(outsider, unknown, "unknown-public", address=PUBLIC)
    denied = https(outsider, host, "forced-public", address=PUBLIC)
    assert wrong["status"] == 404 and denied == wrong and wrong["forwarding"] == "not_started", (wrong, denied)

    api_host = urlsplit(platform.origin).netloc
    management = probe(outsider, ca, "https", PUBLIC, platform.port, address=PUBLIC,
                       method="GET", path="/v1/" + path,
                       headers={"Host": api_host, "Cookie": member.cookie, "X-Sandbox-Organization": primary})
    assert management["status"] == 200 and json.loads(management["body"])["machine_id"] == machine["machine_id"]
    cross = https(nodes[CLIENTS[0]], second_host, "cross-vpn", address=edge.overlay)
    private_unknown = https(nodes[CLIENTS[0]], unknown, "unknown-private", address=edge.overlay)
    assert cross == private_unknown and cross["status"] == 404, (cross, private_unknown)
    reaches(https(outsider, second_host, "other-stays-public", address=PUBLIC), "other-stays-public")

    duplicate = owner.change("organization/vpn", setting, method="PUT", organization=secondary, status=409)
    assert duplicate["error"]["code"] == "CONFLICT", duplicate
    assert owner.app("organization/vpn", organization=secondary)["state"] == "disabled"
    assert active()["vpn"]["provider"] == case

    serve(platform, reference, "tcp", SERVICE_PORT)
    serve(platform, reference, "udp", SERVICE_PORT)
    ssh_key, ssh_host_key = ssh_identity(platform, reference, keys)
    known = keys / "vpn-known-hosts"
    known.write_text(f"{host} {ssh_host_key}\n")
    mappings = {}
    for guest_port, protocols in ((22, ["tcp"]), (SERVICE_PORT, ["tcp", "udp"])):
        suffix = f"{path}/ingress/raw/{guest_port}"
        mappings[guest_port] = member.change(suffix, {"protocols": protocols}, method="PUT", organization=primary)["public_port"]

    def raw_listening():
        rows = member.app(path + "/ingress", organization=primary)["raw_ports"]
        return len(rows) == 2 and all(p["listener"] == "listening" for row in rows for p in row["state"].values())

    wait_for(raw_listening, timeout=18)
    port = mappings[SERVICE_PORT]
    for name in CLIENTS:
        node = nodes[name]
        hosts = node.hosts(host, record[0]["value"])
        reaches(https(node, host, name + "-https", hosts=hosts), name + "-https")
        for protocol in ("tcp", "udp"):
            payload = f"{name}-{protocol}\n"
            raw = probe(node, ca, protocol, host, port, hosts=hosts, payload=payload)
            assert raw == {"body": payload}, raw
        ssh_receipt = name + "-ssh"
        result = run(node.command(["ssh", "-F", "/dev/null", "-i", ssh_key, "-p", str(mappings[22]),
            "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "ConnectTimeout=8",
            "-o", "StrictHostKeyChecking=yes", "-o", f"UserKnownHostsFile={known}", "-o", f"HostKeyAlias={host}",
            "-o", "HostKeyAlgorithms=ssh-ed25519", f"root@{host}", "echo " + shlex.quote(ssh_receipt)], hosts))
        assert result == ssh_receipt + "\n", result

    for protocol, public_port in (("tcp", mappings[22]), ("tcp", port), ("udp", port)):
        blocked = probe(outsider, ca, protocol, host, public_port, address=PUBLIC, payload="must-not-arrive\n", timeout=2)
        assert blocked.get("error") in ("ConnectionRefusedError", "ConnectionResetError", "TimeoutError"), blocked

    owner.change("organization/vpn", None, method="DELETE", organization=primary, status=204)
    reaches(https(outsider, host, "restored-public", address=PUBLIC), "restored-public")
    print(json.dumps({"organization": 20 if case == "tailscale" else 21, "provider": case,
                      "enrolled_clients": 2, "verified_hostname": host, "external_404_equals_unknown": True,
                      "public_management": True, "overlapping_organization_denied": True,
                      "ssh": True, "tcp": True, "udp": True, "disable_restores_public_https": True}), flush=True)


def expose_network_sysfs(root, stack):
    # A network namespace inherits the parent's sysfs mount. The gateway
    # checks the live interface type, so publish this namespace's sysfs view
    # while preserving the fixture's other kernel filesystems.
    sysfs = root / "network-sysfs"
    sysfs.mkdir()
    run(["mount", "-t", "sysfs", "-o", "ro,nosuid,nodev,noexec", "sysfs", sysfs])
    stack.callback(run, ["umount", sysfs])
    for path in ("devices/virtual/net", "class/net"):
        target = Path("/sys") / path
        run(["mount", "--bind", sysfs / path, target])
        stack.callback(run, ["umount", target])


def prepare_platform_paths(root):
    # The per-VM UID needs search permission to load the bundle and reach the
    # Worker socket. The VPN provider and control keys have private directories.
    root.chmod(0o711)
    runtime = root / "platform"
    runtime.mkdir()
    runtime.chmod(0o711)
    control = root / "control"
    control.mkdir(mode=0o700)
    return runtime, control


def start_platform(args, root, nodes, url):
    root, control = prepare_platform_paths(root)
    with ExitStack() as stack:
        expose_network_sysfs(root, stack)
        assert (Path("/sys/class/net") / TUNNELS[args.provider] / "type").read_text().strip() == "65534"
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = start_fixture_worker_slice(stack, "smolvmorgvpn")
        enrollment = control / "organization-vpn-enrollments.json"
        enrollment.touch(mode=0o600)
        enrollment.write_text("[]")
        os.environ["SANDBOX_ORGANIZATION_VPN_ENROLLMENTS"] = str(enrollment)
        keys, tls, gateway = gateway_tls(control)
        platform = VPNPlatform(args, root, stack, (NETWORK,), tls=tls, gateway=gateway,
                               default_network=NETWORK["network_id"], use_installation=True)
        try:
            platform.start()
            exercise(platform, keys, nodes, url, enrollment)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                log = root / name
                if log.exists():
                    print(name, CREDENTIAL.sub("<test-key>", log.read_text(errors="replace")[-1600:]), file=sys.stderr)
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--provider", choices=TUNNELS, required=True)
    readable = lambda value: Path(value).resolve(strict=True)
    parser.add_argument("--tools", type=readable, required=True)
    for option in ("bundle", "platformd", "system-image"):
        parser.add_argument("--" + option, type=readable)
    parser.add_argument("--network-only", action="store_true")
    parser.add_argument("--listen-any", action="store_true", help="Exercise the wildcard listener on a candidate that supports it")
    parser.add_argument("--work-dir", default=Path("/var/tmp"), type=readable)
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/net/tun").exists():
        parser.error("requires root and /dev/net/tun")
    if not args.network_only and (not all((args.bundle, args.platformd, args.system_image)) or not Path("/dev/kvm").exists()):
        parser.error("full runs need /dev/kvm, --bundle, --platformd and --system-image")
    if not args.isolated:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--net", "--",
                             sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"])
    if os.stat("/proc/self/ns/net").st_ino == os.stat("/proc/1/ns/net").st_ino:
        parser.error("use a disposable network namespace")
    run(["ip", "link", "set", "lo", "up"])
    with tempfile.TemporaryDirectory(prefix="org-vpn-", dir=args.work_dir) as temporary:
        root = Path(temporary)
        peers = root / "peers"
        peers.mkdir(mode=0o700)

        def ready(nodes, url):
            witness_network(args.provider, nodes)
            if args.network_only:
                verify_overlay_https(args.provider, nodes, root / "https-smoke")
            else:
                start_platform(args, root, nodes, url)

        (tailnet if args.provider == "tailscale" else netbird)(peers, args.tools, ready)


if __name__ == "__main__":
    if sys.argv[1:] == ["--probe"]:
        try:
            print(json.dumps(inspect_transport(json.load(sys.stdin))))
        except (OSError, http.client.HTTPException) as error:
            print(json.dumps({"error": type(error).__name__, "description": str(error)}))
    else:
        main()
