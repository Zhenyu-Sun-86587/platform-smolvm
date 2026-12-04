"""Controlled Turnstile protocol for the isolated default HTTPS KVM case."""

import base64
from contextlib import closing, suppress
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import ssl
import subprocess
import sys
from threading import Thread
from urllib.parse import parse_qs

from authorized_services_kvm import SERVICE_PORT, identity, machine, wait_for


PROVIDER = "challenges.cloudflare.com"
ACTION = "sandbox_default_https"
BROWSER_JS = b"""
function prepareChallenge() {
  const widget = document.querySelector(".cf-turnstile");
  if (!widget || widget.dataset.sitekey !== "local-fixture" ||
      widget.dataset.action !== "sandbox_default_https") return;
  const field = document.createElement("input");
  field.type = "hidden";
  field.name = "cf-turnstile-response";
  field.value = "local-fixture:" + window.location.hostname;
  widget.replaceWith(field);
}
if (document.readyState === "loading") {
  window.addEventListener("DOMContentLoaded", prepareChallenge, { once: true });
} else {
  prepareChallenge();
}
"""


def openssl(*arguments, data=None):
    return subprocess.run(["openssl", *arguments], input=data, check=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout


def key_pin(certificate):
    key = openssl("x509", "-in", certificate, "-pubkey", "-noout")
    der = openssl("pkey", "-pubin", "-outform", "DER", data=key)
    return base64.b64encode(hashlib.sha256(der).digest()).decode()


def setup(root, keys, gateway, stack):
    """Keep the standard provider URL and TLS verification inside this namespace."""
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    hosts = root / "hosts"
    hosts.write_text(f"127.0.0.1 {PROVIDER}\n" + Path("/etc/hosts").read_text())
    subprocess.run(["mount", "--bind", hosts, "/etc/hosts"], check=True)
    stack.callback(subprocess.run, ["umount", "/etc/hosts"], check=True)
    certificate, key, csr, extensions = (keys / name for name in ("provider.pem", "provider.key", "provider.csr", "provider.ext"))
    openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=" + PROVIDER, "-keyout", key, "-out", csr)
    extensions.write_text(f"subjectAltName=DNS:{PROVIDER}\nextendedKeyUsage=serverAuth\n")
    ca = keys / "ca.pem"
    openssl("x509", "-req", "-in", csr, "-CA", ca, "-CAkey", keys / "ca.key", "-CAcreateserial",
            "-days", "1", "-extfile", extensions, "-out", certificate)
    secret = secrets.token_urlsafe()
    secret_file = keys / "bot-secret"
    secret_file.write_text(secret)
    secret_file.chmod(0o600)
    gateway["bot_protection"] = {"site_key": "local-fixture", "secret_file": str(secret_file), "hostname": gateway["apps_domain"]}
    os.environ["SSL_CERT_FILE"] = str(ca)
    os.environ["NO_PROXY"] = ",".join((PROVIDER, "127.0.0.1", os.environ.get("NO_PROXY", "")))
    confirmations = []

    class Validator(BaseHTTPRequestHandler):
        def log_message(self, *_args):
            pass

        def respond(self, content_type, payload):
            self.send_response(200)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def do_GET(self):
            if self.path == "/turnstile/v0/api.js":
                self.respond("application/javascript", BROWSER_JS)
            else:
                self.send_error(404)

        def do_POST(self):
            if self.path != "/turnstile/v0/siteverify":
                self.send_error(404)
                return
            fields = parse_qs(self.rfile.read(int(self.headers["Content-Length"])).decode())
            prefix, _, host = fields.get("response", [""])[0].partition(":")
            allowed = (fields.get("secret") == [secret] and prefix == "local-fixture"
                       and host.startswith("vm-") and host.endswith("." + gateway["apps_domain"]))
            if allowed:
                confirmations.append(host)
            self.respond("application/json", json.dumps({"success": allowed, "hostname": host, "action": ACTION}).encode())

    server = ThreadingHTTPServer(("127.0.0.1", 443), Validator)
    stack.callback(server.server_close)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(certificate, key)
    server.socket = tls.wrap_socket(server.socket, server_side=True)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    stack.callback(thread.join)
    stack.callback(server.shutdown)
    pins = ",".join((key_pin(keys / "server.pem"), key_pin(certificate)))
    return pins, confirmations


def navigation(platform, host, receipt):
    with socket.create_connection(("127.0.0.1", platform.port), timeout=25) as raw:
        with platform.tls[2].wrap_socket(raw, server_hostname=host) as conn:
            with closing(http.client.HTTPConnection(host, platform.port)) as client:
                client.sock = conn
                client.request("GET", f"/receipt/{receipt}", headers={"Connection": "close"})
                with closing(client.getresponse()) as response:
                    return response.status, response.getheader("X-Sandbox-Forwarding"), response.read()


GUEST_HTTP = r"""
use IO::Socket::INET;
my $listener = IO::Socket::INET->new(LocalPort=>$ARGV[0], Listen=>8, ReuseAddr=>1) or die $!;
while (my $client = $listener->accept()) {
    my $line = <$client>;
    if (!defined($line)) {
        close $client;
        next;
    }
    while (my $header = <$client>) { last if $header eq "\r\n"; }
    my ($method, $path) = $line =~ /^(GET|HEAD) (\S+) HTTP\/1\.[01]\r?\n$/;
    my ($status, $body) = ("404 Not Found", "not found\n");
    if (defined($path) && $path eq "/") {
        ($status, $body) = ("200 OK", "ready\n");
    } elsif (defined($path) && $path =~ /^\/receipt\/([a-z0-9-]+)$/) {
        ($status, $body) = ("200 OK", "$1\n");
    }
    my $size = length($body);
    print $client "HTTP/1.1 $status\r\nContent-Type: text/plain\r\nContent-Length: $size\r\nConnection: close\r\n\r\n";
    print $client $body if !defined($method) || $method ne "HEAD";
    close $client;
}
"""


def exercise(platform, provider):
    pins, confirmations = provider
    mid, _, ref = machine(platform, "browser-bot-check", "native")
    source = "machines/" + mid
    platform.guest(ref, ["systemd-run", "--unit=sdk-bot-http", "/usr/bin/perl", "-e", GUEST_HTTP, str(SERVICE_PORT)])
    wait_for(lambda: f":{SERVICE_PORT:04X}".encode() in platform.guest(ref, ["cat", "/proc/net/tcp"]))

    def hostname(machine_id):
        return f"vm-{machine_id.removeprefix('m_')}.{platform.gateway['apps_domain']}"

    host = hostname(mid)

    def setting(mode):
        ingress = platform.app(source + "/ingress")
        assert ingress["bot_protection_available"], ingress
        headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "bot-mode-" + mode,
                   "If-Match": f'"{ingress["settings"]["revision"]}"'}
        value = platform.app(source + "/ingress/settings", "PUT", {
            "https_mode": "manual", "https_port": SERVICE_PORT, "https_protocol": "http", "bot_protection": mode,
        }, headers)
        assert value["bot_protection"] == mode and value["https_public"], value

    def reaches(target, receipt):
        status, _, body = navigation(platform, target, receipt)
        assert status == 200 and body == f"{receipt}\n".encode(), (status, body)

    def challenged(target, receipt):
        status, forwarding, body = navigation(platform, target, receipt)
        assert (status, forwarding) == (503, "not_started") and b"Browser check" in body, (status, forwarding)

    def solve(target, receipt, machine_path):
        script = Path(__file__).with_name("sdk-bot-browser-live.mjs")
        url = f"https://{target}:{platform.port}/receipt/{receipt}"
        count = len(confirmations)
        command = [platform.args.node, script, platform.args.chromium, platform.root, pins, url, receipt]
        with subprocess.Popen(command, start_new_session=True) as browser:
            try:
                status = browser.wait(timeout=65)
            except subprocess.TimeoutExpired:
                with suppress(ProcessLookupError):
                    os.killpg(browser.pid, signal.SIGKILL)
                raise
        if status != 0:
            print(json.dumps({"browser_verifier_confirmations": len(confirmations) - count,
                              "power_after_submit": platform.app(machine_path)["power_state"]}), flush=True)
            raise subprocess.CalledProcessError(status, command)
        assert confirmations[count:] == [target], confirmations

    def stop(path, key):
        ready = platform.wait_capability(path, "lifecycle.stop", timeout=120)
        platform.complete(platform.change(path + "/stop", "stop-" + key, {}, ready))

    def delete(path, key):
        platform.complete(platform.change(path, "delete-" + key, {}, platform.app(path), method="DELETE"))

    def reclaim(path, key):
        if platform.app(path)["power_state"] != "stopped":
            stop(path, key)
        delete(path, key)

    def cleanup(callback, *arguments):
        primary = sys.exception()
        try:
            callback(*arguments)
        except Exception as error:
            if primary is None:
                raise
            primary.add_note(f"Cleanup of {arguments[0]} failed: {error}")

    setting("off")
    reaches(host, "off")
    setting("sleep_only")
    reaches(host, "running-sleep-only")
    platform.complete(platform.change(source + "/standby", "bot-standby", {},
                                      platform.wait_capability(source, "lifecycle.standby")))
    challenged(host, "standby-without-cookie")
    assert platform.app(source)["power_state"] == "standby" and not confirmations
    solve(host, "standby-browser", source)
    assert identity(platform.context(mid)[1]) == identity(ref)
    setting("on")
    challenged(host, "on-without-cookie")
    solve(host, "on-browser", source)

    capture = platform.complete(platform.change(source + "/snapshots", "capture-bot", {
        "name": "fixed-bot-check", "capture_mode": "vm", "purpose": "clone", "staged": True,
    }, platform.app(source)))
    snap = capture["result"]["snapshot_id"]
    snapshot_path = f"snapshots/{snap}"

    def delete_snapshot(path):
        revision = platform.app(path)["revision"]
        headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "delete-fixed-bot",
                   "If-Match": f'"{revision}"'}
        platform.complete(platform.app(path, "DELETE", {}, headers, status=202))

    try:
        # Changing the source after capture must not rewrite the fixed version.
        ingress = platform.app(source + "/ingress")["settings"]
        headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "source-disable-after-capture",
                   "If-Match": f'"{ingress["revision"]}"'}
        platform.app(source + "/ingress/settings", "PUT", {"bot_protection": "off"}, headers)
        stop(source, "source")
        restored = platform.change("restores", "restore-bot", {
            "from_snapshot": f"fixed-bot-check@{snap}", "name": "restored browser bot check",
        })
        target = restored["machine_id"]
        target_path = "machines/" + target
        try:
            platform.complete(restored)
            target_host = hostname(target)
            settings = platform.app(target_path + "/ingress")["settings"]
            assert settings["bot_protection"] == "on" and settings["https_public"], settings
            assert (settings["https_mode"], settings["https_port"], settings["https_protocol"]) == ("manual", SERVICE_PORT, "http"), settings
            challenged(target_host, "restore-without-cookie")
            solve(target_host, "restore-browser", target_path)
        finally:
            cleanup(reclaim, target_path, "restore")
    finally:
        cleanup(delete_snapshot, snapshot_path)
    delete(source, "source")
    print(json.dumps({"case": "https-bot", "controlled_verifier": True, "real_chromium_form": True, "off_and_running_passed": True,
                      "standby_unchanged_before_verification": True, "woke_same_execution": True,
                      "fixed_restore_inherited_challenge_and_manual_upstream": True, "machines_and_snapshot_reclaimed": True}))
