#!/usr/bin/env python3
"""Organization 16 acceptance against a local GitHub App HTTPS provider."""

import argparse
from base64 import b64decode, b64encode, urlsafe_b64decode, urlsafe_b64encode
from contextlib import closing, contextmanager, ExitStack
from datetime import datetime, timedelta, timezone
from hmac import compare_digest
from http.client import HTTPSConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import sqlite3
import ssl
from stat import S_IMODE
import subprocess
import sys
import tempfile
from threading import Thread
from urllib.parse import urlsplit
from uuid import uuid4

ACCOUNT = "fixture-org"
INSTALLATION = "/app/installations/11"
APP = {"app_id": 7, "installation_id": 11, "account": ACCOUNT}
HOSTS = {"github.com:443", "api.github.com:443"}
REF = "1234567890123456789012345678901234567890"
FIXTURE = "/run/organization-github-fixture"
CA = FIXTURE + ".pem"
UNIT = "organization-github-fixture"
GIT = ["git", "ls-remote", "--exit-code"]
GH = ["gh", "api"]
GIT_ONLY = "git-app"
GH_INSTALLATION = "gh-app"
PERSONAL = "personal"
RUN_AS_SANDBOX = ["/usr/sbin/runuser", "-u", "sandbox", "--"]


def openssl(*args, **kwargs):
    return subprocess.run(["openssl", *args], stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True, **kwargs).stdout


def create_keys(root):
    openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
            "-subj", "/CN=Organization 16 local provider CA", "-addext", "basicConstraints=critical,CA:TRUE",
            "-keyout", "ca.key", "-out", "ca.pem", cwd=root)
    openssl("req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=Local provider",
            "-keyout", "proxy.key", "-out", "proxy.csr", cwd=root)
    (root / "proxy.ext").write_text("subjectAltName=DNS:github.com,DNS:api.github.com\nextendedKeyUsage=serverAuth\n")
    openssl("x509", "-req", "-in", "proxy.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial",
            "-days", "1", "-extfile", "proxy.ext", "-out", "proxy.pem", cwd=root)
    openssl("genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", "app.key", cwd=root)
    openssl("pkey", "-in", "app.key", "-pubout", "-out", "app.pub", cwd=root)
    (root / "tokens.json").write_text(json.dumps({name: uuid4().hex for name in (GIT_ONLY, GH_INSTALLATION, PERSONAL)}))


def decode_urlsafe(value):
    return urlsafe_b64decode(value + "=" * (-len(value) % 4))


def signed_app(authorization, public_key):
    if not authorization.startswith("Bearer "):
        return False
    try:
        header, claims, signature = authorization[7:].split(".")
        if json.loads(decode_urlsafe(header)).get("alg") != "RS256":
            return False
        claims_json = json.loads(decode_urlsafe(claims))
        now = int(datetime.now(timezone.utc).timestamp())
        if not (claims_json["iss"] == 7 and now - 120 <= claims_json["iat"] <= now < claims_json["exp"] <= now + 600):
            return False
        with tempfile.TemporaryFile() as data:
            data.write(decode_urlsafe(signature))
            data.seek(0)
            openssl("dgst", "-sha256", "-verify", str(public_key), "-signature", f"/proc/self/fd/{data.fileno()}",
                    input=f"{header}.{claims}".encode(), pass_fds=(data.fileno(),))
        return True
    except (ValueError, KeyError, TypeError, subprocess.CalledProcessError):
        return False


class QuietHTTP(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass


class Connect(QuietHTTP):
    def do_CONNECT(self):
        if self.path not in HOSTS:
            self.send_error(403)
            return
        self.send_response_only(200, "Connection Established")
        self.end_headers()
        try:
            with self.server.tls.wrap_socket(self.connection, server_side=True) as tunnel:
                GitHub(tunnel, self.client_address, self.server)
        except (ssl.SSLError, BrokenPipeError, ConnectionResetError):
            pass


class GitHub(QuietHTTP):
    def finish_response(self, status, value, headers=None):
        raw = value if isinstance(value, bytes) else json.dumps(value).encode()
        self.send_response(status)
        self.send_header("Content-Type", "text/plain" if isinstance(value, bytes) else "application/json")
        self.send_header("Content-Length", str(len(raw)))
        for key, item in (headers or {}).items():
            self.send_header(key, item)
        self.end_headers()
        self.wfile.write(raw)

    def token_kind(self):
        mode, _, credential = self.headers.get("Authorization", "").partition(" ")
        try:
            if mode.lower() == "basic":
                credential = b64decode(credential, validate=True).decode().split(":", 1)[1]
            elif mode.lower() not in ("bearer", "token"):
                return "anonymous"
        except (ValueError, IndexError):
            return "invalid"
        for kind, token in self.server.tokens.items():
            if compare_digest(credential.encode(), token.encode()):
                return kind
        return "invalid"

    def audit(self, *fields):
        with (self.server.root / "events").open("a") as log:
            log.write(" ".join(fields) + "\n")

    def app(self, path):
        if not self.server.installations or not signed_app(self.headers.get("Authorization", ""),
                                                          self.server.root / "app.pub"):
            return self.finish_response(401, {"message": "Invalid App JWT"})
        if self.command == "GET" and path == INSTALLATION:
            self.audit("installation", "inspect")
            return self.finish_response(200, {"id": 11, "app_id": 7, "account": {"login": ACCOUNT}})
        if self.command != "POST" or path != INSTALLATION + "/access_tokens":
            return self.finish_response(404, {"message": "Not Found"})
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        repos = request.get("repositories", [])
        if repos and repos != ["approved"]:
            self.audit("deny-token", ",".join(repos))
            return self.finish_response(422, {"message": "Repository outside installation"})
        kind = GIT_ONLY if repos else GH_INSTALLATION
        self.audit("mint", kind)
        expires = datetime.now(timezone.utc) + timedelta(hours=1)
        return self.finish_response(201, {"token": self.server.tokens[kind], "expires_at": expires.isoformat()})

    def do_GET(self):
        path = urlsplit(self.path).path
        host = self.headers.get("Host", "").split(":")[0]
        if host == "api.github.com" and path.startswith("/app/"):
            return self.app(path)
        kind = self.token_kind()
        if host == "api.github.com" and path in ("/", "/user") and kind == PERSONAL:
            return self.finish_response(200, {"login": "local-private-account", "id": 42},
                                        {"X-OAuth-Scopes": "repo, read:org, gist"})
        if host == "api.github.com" and path.startswith(f"/repos/{ACCOUNT}/"):
            repo = path.rsplit("/", 1)[1]
            channel = "gh"
        elif host == "github.com" and path.startswith(f"/{ACCOUNT}/") and path.endswith(".git/info/refs"):
            repo = path.split("/")[2][:-4]
            channel = "git"
        else:
            return self.finish_response(404, {"message": "Not Found"})
        allowed = ((repo == "approved" and kind == (GIT_ONLY if channel == "git" else GH_INSTALLATION)) or
                   (repo == "personal" and kind == PERSONAL))
        self.audit(channel, repo, kind, "allow" if allowed else "deny")
        if allowed and channel == "git":
            return self.finish_response(200, f"{REF}\trefs/heads/main\n".encode())
        if allowed:
            return self.finish_response(200, {"full_name": f"{ACCOUNT}/{repo}"})
        if channel == "git" and kind == "anonymous":
            return self.finish_response(401, b"Authentication required", {"WWW-Authenticate": 'Basic realm="Fixture"'})
        return self.finish_response(404, {"message": "Not Found"})

    def do_POST(self):
        path = urlsplit(self.path).path
        if self.headers.get("Host") == "api.github.com":
            if path == "/graphql" and self.token_kind() == PERSONAL:
                self.rfile.read(int(self.headers["Content-Length"]))
                return self.finish_response(200, {"data": {"viewer": {"login": "local-private-account"}}})
            if path.startswith("/app/"):
                return self.app(path)
        return self.finish_response(404, {"message": "Not Found"})


def provider(root, installations=False):
    listener = ThreadingHTTPServer(("127.0.0.1", 0), Connect)
    listener.tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    listener.tls.load_cert_chain(root / "proxy.pem", root / "proxy.key")
    listener.root = root
    listener.tokens = json.loads((root / "tokens.json").read_text())
    listener.installations = installations
    return listener


@contextmanager
def run_provider(root):
    with provider(root, installations=True) as listener:
        thread = Thread(target=listener.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{listener.server_port}"
        finally:
            listener.shutdown()
            thread.join()


def serve_guest():
    root = Path(FIXTURE)
    with provider(root) as listener:
        (root / "port").write_text(str(listener.server_port))
        listener.serve_forever()


def proxy_env(url, ca):
    return {"HTTPS_PROXY": url, "https_proxy": url, "NO_PROXY": "localhost,127.0.0.1",
            "no_proxy": "localhost,127.0.0.1", "SSL_CERT_FILE": str(ca), "GIT_SSL_CAINFO": str(ca)}


def guest_env(url, ca, home):
    return ["/usr/bin/env", "-i", "PATH=/usr/local/bin:/usr/bin:/bin", f"HOME={home}",
            "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1",
            *[f"{key}={value}" for key, value in proxy_env(url, ca).items()]]


def repo_command(tool, repo):
    if tool == "git":
        return [*GIT, f"https://github.com/{ACCOUNT}/{repo}.git", "refs/heads/main"]
    return [*GH, f"repos/{ACCOUNT}/{repo}", "--jq", ".full_name"]


def test_protocol(root, url):
    env = guest_env(url, root / "ca.pem", root)
    tokens = json.loads((root / "tokens.json").read_text())

    def command(*argv, allowed=True, **kwargs):
        result = subprocess.run([*env, *argv], capture_output=True, timeout=10, **kwargs)
        message = result.stderr.decode(errors="replace")
        for token in tokens.values():
            message = message.replace(token, "<fixture-token>")
        assert (result.returncode == 0) == allowed, (argv, result.returncode, message)
        return result.stdout

    command("gh", "auth", "login", "--hostname", "github.com", "--with-token", "--git-protocol", "https",
            "--insecure-storage", input=tokens[PERSONAL].encode() + b"\n")
    command("gh", "auth", "setup-git", "--hostname", "github.com")
    assert command(*repo_command("git", "personal")).decode().strip() == f"{REF}\trefs/heads/main"
    assert command(*repo_command("gh", "personal")).decode().strip() == f"{ACCOUNT}/personal"
    for tool in ("git", "gh"):
        command(*repo_command(tool, "approved"), allowed=False)

    context = ssl.create_default_context(cafile=str(root / "ca.pem"))
    compact = lambda value: urlsafe_b64encode(json.dumps(value).encode()).rstrip(b"=")
    now = int(datetime.now(timezone.utc).timestamp())
    claims = b".".join((compact({"alg": "RS256"}), compact({"iss": 7, "iat": now - 5, "exp": now + 60})))
    signature = openssl("dgst", "-sha256", "-sign", str(root / "app.key"), input=claims)
    bearer = "Bearer " + (claims + b"." + urlsafe_b64encode(signature).rstrip(b"=")).decode()

    def app_request(path, body=None):
        client = HTTPSConnection("127.0.0.1", urlsplit(url).port, context=context, timeout=5)
        client.set_tunnel("api.github.com", 443)
        try:
            client.request("GET" if body is None else "POST", path, None if body is None else json.dumps(body),
                           {"Authorization": bearer, "Content-Type": "application/json", "Host": "api.github.com"})
            response = client.getresponse()
            return response.status, json.load(response)
        finally:
            client.close()

    assert app_request(INSTALLATION)[0] == 200
    assert app_request(INSTALLATION + "/access_tokens", {"repositories": ["forbidden"]})[0] == 422
    assert app_request(INSTALLATION + "/access_tokens", {"repositories": ["approved"]})[1]["token"] == tokens[GIT_ONLY]
    assert app_request(INSTALLATION + "/access_tokens", {})[1]["token"] == tokens[GH_INSTALLATION]
    events = (root / "events").read_text().splitlines()
    for tool in ("git", "gh"):
        assert f"{tool} personal personal allow" in events, events
        assert f"{tool} approved personal deny" in events, events
    print("Local GitHub App HTTPS protocol and native Git/gh login passed", flush=True)


def setup_guest(platform, ref, provider_root):
    from managed_system_vsock import wait_for

    files = {name: (provider_root / name).read_text() for name in ("proxy.pem", "proxy.key", "tokens.json")}
    files["fixture.py"] = Path(__file__).read_text()
    payload = json.dumps({"files": files, "ca": (provider_root / "ca.pem").read_text()})
    materialize = """
from pathlib import Path
import json, sys
data = json.load(sys.stdin)
root = Path(sys.argv[1])
root.mkdir(mode=0o700)
for name, value in data["files"].items():
    (root / name).write_text(value)
ca = Path(sys.argv[2])
ca.write_text(data["ca"])
ca.chmod(0o644)
"""
    platform.guest(ref, ["/usr/bin/python3", "-c", materialize, FIXTURE, CA], stdin=payload)
    platform.guest(ref, ["/usr/bin/systemd-run", "--quiet", "--unit", UNIT, "--property=RuntimeMaxSec=15min",
                         "/usr/bin/python3", FIXTURE + "/fixture.py", "--serve-guest"])

    def cleanup():
        try:
            platform.guest(ref, ["/bin/sh", "-ec", 'systemctl stop "$1"; rm -r -- "$2" "$3"', "cleanup", UNIT,
                                 FIXTURE, CA])
        except RuntimeError as error:
            print(f"Guest provider cleanup failed before VM teardown: {error}", file=sys.stderr)

    platform.stack.callback(cleanup)
    port = wait_for(lambda: platform.guest(ref, ["/bin/cat", FIXTURE + "/port"]), timeout=15, retry=(RuntimeError,))
    return guest_env(f"http://127.0.0.1:{int(port)}", CA, "/home/sandbox")


def report_failed_launch(platform, operation_id, secrets):
    from managed_system_vsock import worker

    def report(label, value):
        message = json.dumps(value, sort_keys=True) if isinstance(value, dict) else value
        for secret in secrets:
            if secret:
                message = message.replace(secret, "<fixture-secret>")
        print(label, message, file=sys.stderr, flush=True)

    def log_tail(path):
        with path.open("rb") as log:
            log.seek(max(0, path.stat().st_size - 4096))
            return log.read(4096).decode(errors="replace").strip()

    try:
        receipt = worker(platform.worker, "QueryOperation", route_id="deep", bundle_digest=platform.bundle_id,
                         operation_id=operation_id)
        report("GitHub fixture Worker launch receipt", {
            key: receipt[key] for key in ("operation_id", "instance_id", "kind", "phase", "decision", "revision")
            if key in receipt
        })
    except (OSError, RuntimeError, ValueError, KeyError) as error:
        report("GitHub fixture Worker launch receipt unavailable", type(error).__name__)

    catalog = platform.root / "catalog/catalog.sqlite"
    try:
        with closing(sqlite3.connect(catalog.as_uri() + "?mode=ro", uri=True, timeout=2)) as db:
            launch = db.execute("""SELECT incarnation_id, machine_name, vcpus, memory_mib
                                   FROM managed_launches WHERE operation_id=?""", (operation_id,)).fetchone()
    except sqlite3.Error as error:
        report("GitHub fixture launch catalog unavailable", type(error).__name__)
        launch = None
    ids = [operation_id]
    facts = {"fixture_mode": oct(S_IMODE(platform.root.stat().st_mode)),
             "worker_socket_bytes": len(os.fsencode(platform.worker))}
    if launch:
        incarnation, name, cpus, memory = launch
        ids.extend((incarnation, name))
        facts.update(incarnation_id=incarnation, vcpus=cpus, memory_mib=memory)
        if re.fullmatch(r"vmm-[0-9a-f]{32}", incarnation):
            control = Path("/run/smolvm-custom/managed") / platform.serve_id / incarnation / "c.sock"
            facts["vmm_socket_bytes"] = len(os.fsencode(control))
            error_log = platform.root / "state/managed" / (incarnation + ".log")
            try:
                report("GitHub fixture VMM stderr", log_tail(error_log) or "(empty)")
            except OSError as error:
                report("GitHub fixture VMM stderr unavailable", type(error).__name__)
    report("GitHub fixture launch paths", facts)
    for name in ("serve.log", "worker.log"):
        try:
            lines = log_tail(platform.root / name).splitlines()
        except OSError:
            continue
        for line in lines:
            if any(identity in line for identity in ids):
                report(f"GitHub fixture {name}", line)


def exercise(platform, provider_root):
    from managed_system_vsock import wait_for
    from organization_fixture import organization_fixture

    f = organization_fixture(platform)
    tokens = json.loads((provider_root / "tokens.json").read_text())
    secrets = (*tokens.values(), f.admin.password, f.member.password, f.outsider.password)
    path = "integrations/github-app"
    payload = {**APP, "private_key": (provider_root / "app.key").read_text()}
    f.member.change(path, payload, method="PUT", organization=f.primary, status=403)
    assert f.admin.change(path, payload, method="PUT", organization=f.primary) == APP
    assert f.admin.app(path, organization=f.primary) == APP
    f.owner.app(path, organization=f.secondary, status=404)

    def machine(actor, visibility):
        operation = actor.change("machines", {
            "name": f"github-{visibility}-{uuid4().hex[:8]}", "spec": {"version": 1, "base": "t_system"},
            "boot_mode": "system",
            "runtime_instance_id": platform.serve_id, "start": True, "visibility": visibility,
            "resources": {"cpu_count": 1, "memory_mib": 512},
        }, organization=f.primary, status=202)
        operation_id = operation["operation_id"]
        try:
            result = actor.app(f"operations/{operation_id}/wait?until=terminal", organization=f.primary, timeout=175)
        except (OSError, RuntimeError):
            report_failed_launch(platform, operation_id, secrets)
            raise
        if result["state"] != "succeeded":
            report_failed_launch(platform, operation_id, secrets)
            code = (result.get("error") or {}).get("code") or result["state"]
            raise RuntimeError(f"{visibility} machine launch {operation_id} failed with {code}")
        machine_id = result["machine_id"]
        current = actor.app(f"machines/{machine_id}/wait?until=exec", organization=f.primary, timeout=45)
        ref = platform.native(f"/machines/{current['runtime_name']}/execution")
        wait_for((platform.relay_dir / (ref["incarnation_id"] + ".sock")).is_socket, timeout=45)
        return machine_id, ref, setup_guest(platform, ref, provider_root)

    def command(guest, argv):
        machine_id, _, env = guest
        machine_path = f"machines/{machine_id}"
        current = f.member.app(machine_path, organization=f.primary)
        started = f.member.change(machine_path + "/execs", {
            # The System exec transport starts the command as root. Run the
            # installed user-facing tools in sandbox's shell environment.
            "argv": [*RUN_AS_SANDBOX, *env, "/bin/sh", "-c", 'exec "$@"', "github-fixture", *argv],
            "cwd": "/home/sandbox", "wait_seconds": 10, "timeout_seconds": 20,
        }, organization=f.primary, headers={"If-Match": f'"{current["revision"]}"'})
        output = "execs/" + started["exec_id"] + "/output"
        result = wait_for(lambda: value if (value := f.member.app(output, organization=f.primary))["done"] else None,
                          timeout=30)
        return result["exit_code"], {stream: b"".join(b64decode(row["data"]) for row in result["output"]
                                                      if row["stream"] == stream).decode()
                                     for stream in ("stdout", "stderr")}

    def check_repo(guest, tool, repo, allowed):
        code, output = command(guest, repo_command(tool, repo))
        success = f"{REF}\trefs/heads/main" if tool == "git" else f"{ACCOUNT}/{repo}"
        if allowed:
            assert code == 0 and output["stdout"].strip() == success, (tool, repo, code, output)
        else:
            assert code != 0 and success not in output["stdout"], (tool, repo, code, output)

    def events(guest):
        return platform.guest(guest[1], ["/bin/cat", FIXTURE + "/events"]).decode().splitlines()

    private = machine(f.member, "private")
    shared = machine(f.admin, "shared")
    f.member.app(f"machines/{shared[0]}", organization=f.secondary, status=404)
    for guest in (shared, private):
        code, output = command(guest, ["id", "-un"])
        assert code == 0 and output["stdout"] == "sandbox\n", output

    personal_token = tokens[PERSONAL]
    login = [*private[2], "gh", "auth", "login", "--hostname", "github.com", "--with-token",
             "--git-protocol", "https", "--insecure-storage"]
    platform.guest(private[1], [*RUN_AS_SANDBOX, *login], stdin=personal_token + "\n")
    code, output = command(private, ["gh", "auth", "setup-git", "--hostname", "github.com"])
    assert code == 0, output

    for tool in ("git", "gh"):
        check_repo(shared, tool, "approved", True)
        check_repo(shared, tool, "forbidden", False)
        check_repo(private, tool, "personal", True)
        check_repo(private, tool, "approved", False)
    shared_events = events(shared)
    assert "git approved git-app allow" in shared_events, shared_events
    assert "git forbidden anonymous deny" in shared_events, shared_events
    assert "gh approved gh-app allow" in shared_events, shared_events
    assert "gh forbidden gh-app deny" in shared_events, shared_events
    private_events = events(private)
    for tool in ("git", "gh"):
        assert f"{tool} personal personal allow" in private_events, private_events
        assert f"{tool} approved personal deny" in private_events, private_events
    assert all(event.split()[2] in ("anonymous", PERSONAL) for event in private_events), private_events
    app_events = (provider_root / "events").read_text().splitlines()
    assert "installation inspect" in app_events and "deny-token forbidden" in app_events, app_events

    f.admin.change(path, method="DELETE", organization=f.primary, status=204)
    f.admin.app(path, organization=f.primary, status=404)
    for tool in ("git", "gh"):
        check_repo(shared, tool, "approved", False)
        check_repo(private, tool, "personal", True)
    revoked_events = events(shared)[len(shared_events):]
    assert "git approved anonymous deny" in revoked_events, revoked_events
    assert all(event.endswith(" deny") for event in revoked_events), revoked_events
    assert (provider_root / "events").read_text().splitlines() == app_events, "App exchange after revocation"
    print("Organization 16: member Git and gh, repository access, isolated private login, and revocation passed", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image"):
        parser.add_argument("--" + name, type=lambda name: Path(name).resolve(strict=True))
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--check-protocol", action="store_true", help="test the local HTTPS provider without KVM")
    parser.add_argument("--serve-guest", action="store_true", help=argparse.SUPPRESS)
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.serve_guest:
        serve_guest()
        return
    if not args.check_protocol:
        if not all((args.bundle, args.platformd, args.system_image)):
            parser.error("--bundle, --platformd and --system-image are required for KVM acceptance")
        if os.geteuid() != 0 or not Path("/dev/kvm").exists():
            parser.error("requires root and /dev/kvm")
        if not args.isolated:
            os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--net", "--",
                                 sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"])
        if os.stat("/proc/self/ns/net").st_ino == os.stat("/proc/1/ns/net").st_ino:
            parser.error("use a disposable network namespace")
        subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    with tempfile.TemporaryDirectory(prefix="msv-gh-", dir=args.work_dir) as temporary, ExitStack() as stack:
        root = Path(temporary)
        keys = root / "provider"
        keys.mkdir(mode=0o700)
        create_keys(keys)
        url = stack.enter_context(run_provider(keys))
        if args.check_protocol:
            test_protocol(keys, url)
            return

        from managed_system_vsock import Platform, start_fixture_worker_slice

        class GitHubPlatform(Platform):
            def spawn(self, command, log):
                if command[0] != self.args.platformd:
                    return super().spawn(command, log)
                original = self.env
                self.env = {**original, **proxy_env(url, keys / "ca.pem")}
                try:
                    return super().spawn(command, log)
                finally:
                    self.env = original

        # The VMM drops privileges before loading the bundle and connecting to the Worker.
        root.chmod(0o755)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = start_fixture_worker_slice(stack, "smolvmorggithub")
        platform = GitHubPlatform(args, root, stack, use_installation=True)
        platform.start()
        exercise(platform, keys)


if __name__ == "__main__":
    main()
