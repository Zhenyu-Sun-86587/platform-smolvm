#!/usr/bin/env python3
"""Cross-process Agent subscription login against platformd and isolated HTTPS providers."""

import argparse
import asyncio
import base64
from collections import Counter
from contextlib import ExitStack
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import inspect
import json
import os
from pathlib import Path
from secrets import token_urlsafe
import socket
import ssl
import subprocess
import sys
import tempfile
from threading import Thread
from urllib.parse import parse_qsl, urlencode, urlsplit
from urllib.request import urlopen
from uuid import uuid4

from managed_system_vsock import request, wait_for


HERE = Path(__file__).resolve().parent
HOSTS = ("auth.openai.com", "claude.com", "platform.claude.com", "api.anthropic.com",
         "accounts.google.com", "oauth2.googleapis.com")
PROVIDERS = {"codex": "codex", "claude": "claude-code", "antigravity": "antigravity"}
GOOGLE_CLIENT = "fixture-google"
GOOGLE_SECRET = "fixture-google-secret"
DEVICE_VERIFIER = "fixture-device-verifier"


def pkce(verifier):
    return base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")


class ProviderFixture(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def reply(self, payload, status=200):
        data = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        url = urlsplit(self.path)
        route = (self.headers["Host"].split(":")[0], url.path)
        if route == ("auth.openai.com", "/codex/device"):
            code = dict(parse_qsl(url.query))["user_code"]
            self.server.devices[code][3] = True
            self.server.counts["codex_browser"] += 1
            self.reply({"verified": True})
            return
        if route == ("api.anthropic.com", "/api/oauth/profile"):
            assert self.headers["Authorization"] == "Bearer fixture-claude-code-access"
            self.server.counts["claude_profile"] += 1
            self.reply({"account": {"email": "claude@example.test"},
                        "organization": {"organization_type": "claude_max"}})
            return
        browser = {
            ("claude.com", "/cai/oauth/authorize"): "claude-code",
            ("accounts.google.com", "/o/oauth2/v2/auth"): "antigravity",
        }
        if route not in browser:
            self.reply({"error": "unexpected fixture route"}, 404)
            return
        provider, fields = browser[route], dict(parse_qsl(url.query))
        assert fields["response_type"] == "code" and fields["code_challenge_method"] == "S256"
        assert fields["state"] and fields["code_challenge"]
        code = "fixture-" + uuid4().hex
        self.server.flows[code] = (provider, fields)
        self.server.counts[provider + "_browser"] += 1
        if provider == "claude-code":
            callback = code + "#" + fields["state"]
        else:
            assert fields["client_id"] == GOOGLE_CLIENT
            callback = fields["redirect_uri"] + "?" + urlencode({"code": code, "state": fields["state"]})
        self.reply({"callback": callback})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        mime = self.headers.get_content_type()
        fields = json.loads(raw) if mime == "application/json" else dict(parse_qsl(raw.decode()))
        route = (self.headers["Host"].split(":")[0], self.path)
        if route == ("auth.openai.com", "/api/accounts/deviceauth/usercode"):
            assert mime == "application/json" and fields["client_id"]
            code = "FIX-" + uuid4().hex[:6]
            device = "device-" + code
            self.server.devices[code] = [device, fields["client_id"], 0, False]
            self.server.counts["codex_start"] += 1
            self.reply({"device_auth_id": device, "user_code": code, "interval": 1,
                        "verification_uri": "https://auth.openai.com/codex/device"})
            return
        if route == ("auth.openai.com", "/api/accounts/deviceauth/token"):
            user_code = fields["user_code"]
            device = self.server.devices[user_code]
            assert mime == "application/json" and fields["device_auth_id"] == device[0]
            device[2] += 1
            if device[2] == 1:
                self.server.counts["codex_pending"] += 1
                self.reply({"error": "authorization_pending"}, 403)
            else:
                assert device[2] == 2 and device[3]
                self.server.counts["codex_approved"] += 1
                self.reply({"authorization_code": user_code, "code_verifier": DEVICE_VERIFIER})
            return
        tokens = {
            ("auth.openai.com", "/oauth/token"): ("codex", "application/json"),
            ("platform.claude.com", "/v1/oauth/token"): ("claude-code", "application/json"),
            ("oauth2.googleapis.com", "/token"): ("antigravity", "application/x-www-form-urlencoded"),
        }
        if route not in tokens:
            self.reply({"error": "unexpected fixture route"}, 404)
            return
        provider, expected_mime = tokens[route]
        assert mime == expected_mime and fields["grant_type"] == "authorization_code"
        if provider == "codex":
            _, client_id, polls, verified = self.server.devices.pop(fields["code"])
            assert verified and polls == 2 and fields["client_id"] == client_id and fields["code_verifier"] == DEVICE_VERIFIER
            assert fields["redirect_uri"] == "https://auth.openai.com/deviceauth/callback"
        else:
            expected_provider, flow = self.server.flows.pop(fields["code"])
            assert expected_provider == provider and fields["client_id"] == flow["client_id"]
            assert fields["redirect_uri"] == flow["redirect_uri"] and pkce(fields["code_verifier"]) == flow["code_challenge"]
            if provider == "claude-code":
                assert fields["state"] == flow["state"]
            else:
                assert fields["client_secret"] == GOOGLE_SECRET
        self.server.counts[provider + "_exchange"] += 1
        email = {} if provider == "claude-code" else {"email": provider + "@example.test"}
        self.reply({"access_token": f"fixture-{provider}-access", "refresh_token": "fixture-refresh",
                    "expires_in": 3600, **email})


class CLI:
    def __init__(self, binary, env):
        self.command = [binary, "--json", "--wait-timeout", "15s", "agent", "login"]
        self.env = env

    def call(self, *args, code=None):
        proc = subprocess.run([*self.command, *args], env=self.env, text=True, input=code,
                              capture_output=True, timeout=25)
        assert proc.returncode == 0, (args, proc.stderr)
        return json.loads(proc.stdout)

    def start_login(self, provider):
        return self.call("start", provider)

    def get_login(self, provider):
        return self.call("status", provider)

    def wait_for_login(self, provider, flow):
        return self.call("wait", provider, flow)

    def complete_login(self, provider, flow, code):
        return self.call("complete", provider, flow, code=code + "\n")

    def logout(self, provider):
        return self.call("revoke", provider)


async def exercise(agents, tls):
    async def call(fn, *args):
        value = fn(*args)
        return await value if inspect.isawaitable(value) else value

    for provider, canonical in PROVIDERS.items():
        before = await call(agents.get_login, provider)
        assert before["provider"] == canonical and not before["connected"], before
        method = "device_code" if provider == "codex" else "oauth_pkce"
        assert method in before["supported_methods"], before
        started = await call(agents.start_login, provider)
        assert (started["provider"], started["method"]) == (canonical, method), started
        flow = started["flow_id"]
        if provider == "codex":
            url = started["verification_uri"] + "?" + urlencode({"user_code": started["user_code"]})
            with urlopen(url, context=tls, timeout=5) as response:
                assert json.load(response)["verified"]
            connected = await call(agents.wait_for_login, provider, flow)
        else:
            with urlopen(started["authorize_url"], context=tls, timeout=5) as response:
                code = json.load(response)["callback"]
            connected = await call(agents.complete_login, provider, flow, code)
        email = canonical if provider != "claude" else "claude"
        after = await call(agents.get_login, canonical)
        for account in (connected, after):
            assert account["connected"] and account["auth_method"] == method and account["account_email"] == email + "@example.test", account
            assert "fixture-refresh" not in json.dumps(account) and "fixture-" + canonical + "-access" not in json.dumps(account)
        revoked = await call(agents.logout, provider)
        assert revoked["provider"] == canonical and revoked["disconnected"], revoked
        assert not (await call(agents.get_login, provider))["connected"]


def stop(proc):
    proc.terminate()
    try:
        proc.wait(timeout=5)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()


def run(args, root, stack):
    from sandbox_platform import AsyncClient, Client

    # The parent launches both namespaces. Refuse direct execution before binding any files.
    assert all(os.readlink(f"/proc/self/ns/{name}") != os.readlink(f"/proc/1/ns/{name}") for name in ("mnt", "net"))
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    hosts = root / "hosts"
    hosts.write_text("127.0.0.1 localhost " + " ".join(HOSTS) + "\n")
    subprocess.run(["mount", "--bind", hosts, "/etc/hosts"], check=True)
    stack.callback(subprocess.run, ["umount", "/etc/hosts"], check=True)
    cert, key = root / "provider.pem", root / "provider.key"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-subj", "/CN=Agent subscription protocol fixture", "-keyout", key, "-out", cert,
                    "-addext", "subjectAltName=" + ",".join("DNS:" + host for host in HOSTS)],
                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    tls_server = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls_server.load_cert_chain(cert, key)
    tls_client = ssl.create_default_context(cafile=str(cert))
    provider = stack.enter_context(ThreadingHTTPServer(("127.0.0.1", 443), ProviderFixture))
    provider.socket = tls_server.wrap_socket(provider.socket, server_side=True)
    provider.counts, provider.devices, provider.flows = Counter(), {}, {}
    thread = Thread(target=provider.serve_forever, daemon=True)
    thread.start()
    stack.callback(thread.join, 5)
    stack.callback(provider.shutdown)

    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]
    address = f"127.0.0.1:{port}"
    origin = "http://" + address
    password, secret = token_urlsafe(), root / "owner-password"
    secret.touch(mode=0o600)
    secret.write_text(password)
    config = root / "platform.json"
    config.write_text(json.dumps({"state_dir": str(root / "state"),
        "api": {"listen": address, "public_origin": origin},
        "runtime": {"socket": str(root / "absent.sock"), "data_dir": str(root / "runtime"),
                    "status_socket": "", "local_image_dir": str(root / "images")}}))
    for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
        os.environ.pop(name, None)
    env = {**os.environ, "HOME": str(root), "XDG_CONFIG_HOME": str(root / "config"),
           "SANDBOXCTL_CONFIG_DIR": str(root / "cli"), "SANDBOX_OWNER_USER": "owner",
           "SANDBOX_OWNER_PASSWORD_FILE": str(secret), "SSL_CERT_FILE": str(cert), "NODE_EXTRA_CA_CERTS": str(cert),
           "SANDBOX_ANTIGRAVITY_CLIENT_ID": GOOGLE_CLIENT, "SANDBOX_ANTIGRAVITY_CLIENT_SECRET": GOOGLE_SECRET}
    with (root / "platform.log").open("w+") as log:
        proc = subprocess.Popen([args.platformd, "--config", config], env=env, stdout=log, stderr=log)
        try:
            def login():
                if proc.poll() is not None:
                    raise RuntimeError("candidate platformd exited before login")
                return request(http.client.HTTPConnection(address), "POST", "/v1/auth/login",
                               {"username": "owner", "password": password}, {"Origin": origin})
            owner, cookie = wait_for(login, timeout=20)
            headers = {"Origin": origin, "Cookie": cookie.split(";")[0], "X-CSRF-Token": owner["csrf_token"]}
            control, _ = request(http.client.HTTPConnection(address), "GET", "/v1/control", headers=headers)
            headers.update({"If-Control-Epoch": control["control_epoch"], "Idempotency-Key": "agent-fixture-token"})
            token, _ = request(http.client.HTTPConnection(address), "POST", "/v1/tokens",
                               {"label": "Isolated Agent login test", "scope": {"access": "manage"}}, headers)
            cli_env = {**env, "SANDBOX_URL": origin, "SANDBOX_TOKEN": token["token"]}
            asyncio.run(exercise(CLI(args.sandboxctl, cli_env), tls_client))
            with Client(origin, token["token"]) as client:
                asyncio.run(exercise(client.agents, tls_client))

            async def asynchronous():
                async with AsyncClient(origin, token["token"]) as client:
                    await exercise(client.agents, tls_client)
            asyncio.run(asynchronous())
            subprocess.run([args.node, HERE / "agent_subscription_login.mjs"], env=cli_env, check=True, timeout=35)

            expected = {key: 4 for key in (
                "codex_start", "codex_browser", "codex_pending", "codex_approved", "codex_exchange",
                "claude-code_browser", "claude-code_exchange", "claude_profile",
                "antigravity_browser", "antigravity_exchange",
            )}
            assert provider.counts == expected and not provider.devices and not provider.flows, provider.counts
            print(json.dumps({"case": "agent_subscription_login", "clients": ["cli", "python", "async-python", "typescript"],
                              "provider_requests": expected, "platformd_sha256": hashlib.sha256(args.platformd.read_bytes()).hexdigest()}))
        except Exception:
            log.seek(0)
            print(log.read()[-5000:], file=sys.stderr)
            raise
        finally:
            stop(proc)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for argument in ("platformd", "sandboxctl", "node"):
        parser.add_argument("--" + argument, required=True, type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0:
        parser.error("requires root to create private mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--",
                        sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="agent-subscription-") as temp, ExitStack() as stack:
        run(args, Path(temp), stack)


if __name__ == "__main__":
    main()
