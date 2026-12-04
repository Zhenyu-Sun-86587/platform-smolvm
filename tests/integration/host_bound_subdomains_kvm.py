"""Controlled origins for the optional SDK host-bound secret KVM case."""

from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
from queue import Queue
import secrets
import ssl
import subprocess
from threading import Thread

from sandbox_platform import Client
from sdk_workflows_live import command, delete
from authorized_services_kvm import machine


ALLOWED = "api.bound.example.test"
UNRELATED = "unrelated.example.test"
ORIGIN_IP = "198.51.100.22"


def setup(root, keys, cleanup):
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    subprocess.run(["ip", "addr", "add", ORIGIN_IP + "/32", "dev", "lo"], check=True)
    hosts = root / "fixture-hosts"
    hosts.write_text(Path("/etc/hosts").read_text() + f"\n{ORIGIN_IP} {ALLOWED} {UNRELATED}\n")
    subprocess.run(["mount", "--bind", hosts, "/etc/hosts"], check=True)
    cleanup.callback(subprocess.run, ["umount", "/etc/hosts"], check=True)
    previous = os.environ.get("SSL_CERT_FILE")
    if previous is None:
        cleanup.callback(os.environ.pop, "SSL_CERT_FILE", None)
    else:
        cleanup.callback(os.environ.__setitem__, "SSL_CERT_FILE", previous)
    os.environ["SSL_CERT_FILE"] = str(keys / "ca.pem")

    def openssl(*args):
        subprocess.run(["openssl", *args], cwd=keys, check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=Scoped Secret fixture",
            "-keyout", "secret-origin.key", "-out", "secret-origin.csr")
    (keys / "secret-origin.ext").write_text(f"subjectAltName=DNS:{ALLOWED},DNS:{UNRELATED}\nextendedKeyUsage=serverAuth\n")
    openssl("x509", "-req", "-in", "secret-origin.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial",
            "-days", "1", "-extfile", "secret-origin.ext", "-out", "secret-origin.pem")
    requests = Queue()

    class Origin(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            requests.put((self.headers["Host"], self.headers.get("X-Fixture-Token")))
            self.send_response(204)
            self.end_headers()

    listener = ThreadingHTTPServer((ORIGIN_IP, 443), Origin)
    cleanup.callback(listener.server_close)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(keys / "secret-origin.pem", keys / "secret-origin.key")
    listener.socket = tls.wrap_socket(listener.socket, server_side=True)
    thread = Thread(target=listener.serve_forever, daemon=True)
    thread.start()
    cleanup.callback(thread.join)
    cleanup.callback(listener.shutdown)
    return requests


def exercise(platform, requests):
    grant = platform.change("tokens", "host-bound-subdomains-token", {
        "label": "Isolated host-bound fixture", "scope": {"access": "manage"},
    }, status=200)
    with Client(platform.origin, grant["token"], verify=platform.tls[2]) as client, ExitStack() as cleanup:
        cleanup.callback(client.tokens.revoke, grant["token_id"], grant["revision"])
        mid, _, _ = machine(platform, "host bound subdomains", "native")
        cleanup.callback(delete, client, mid)
        real = secrets.token_urlsafe(20)
        catalog = client.secrets.list()
        selected = client.secrets.set("global", "HOST_BOUND_FIXTURE", real, revision=catalog["revision"],
                                      domains=["*.bound.example.test"], replace_in=["headers"])
        # Route the second origin through the same Guest-trusted TLS path with
        # its own placeholder. It must receive the first credential unchanged.
        client.secrets.set("global", "HOST_BOUND_OTHER", secrets.token_urlsafe(20), revision=selected["revision"],
                           domains=[UNRELATED], replace_in=["headers"])
        trust = client.environment.get_host_bound_trust(mid)
        assert trust["status"] == "trust_required", trust
        installed = client.environment.install_host_bound_trust(mid, revision=trust["machine_revision"],
                                                               execution_epoch=trust["execution_epoch"], confirm=True)
        assert installed["status"] == "installed"
        _, raw_placeholder = command(client, mid, ["/bin/sh", "-ec", 'printf %s "$HOST_BOUND_FIXTURE"'])
        placeholder = raw_placeholder.decode()
        assert placeholder.startswith("SMOLVM_SECRET_") and placeholder != real
        for host, expected in ((ALLOWED, real), (UNRELATED, placeholder)):
            command(client, mid, ["/bin/sh", "-ec",
                                  'curl -fsS --max-time 12 -H "X-Fixture-Token: $HOST_BOUND_FIXTURE" "$1"',
                                  "host-bound", f"https://{host}/"])
            received = requests.get(timeout=10)
            assert received[0] == host and received[1] == expected, f"unexpected credential substitution at {host}"
        for name in ("HOST_BOUND_FIXTURE", "HOST_BOUND_OTHER"):
            catalog = client.secrets.list()
            client.secrets.remove("global", name, revision=catalog["revision"])
        print("45 Guest curl verified the system trust chain and substituted the secret only for the approved subdomain", flush=True)
