#!/usr/bin/env python3
"""Exercise candidate sandboxctl on explicitly selected, disposable Platform machines."""

import argparse
import base64
from contextlib import ExitStack, closing
from copy import copy
from datetime import datetime, timedelta, timezone
import hashlib
from http.client import HTTPConnection, HTTPSConnection, IncompleteRead
import json
import os
from pathlib import Path
import secrets
import signal
import ssl
import struct
import subprocess
import sys
import tempfile
from time import monotonic, sleep
from urllib.parse import urlencode, urlsplit
import zlib


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def eventually(probe, message, timeout=60):
    deadline = monotonic() + timeout
    while monotonic() < deadline:
        if value := probe():
            return value
        sleep(1)
    raise RuntimeError(message)


def cli_error(stderr):
    for line in reversed(stderr.splitlines()):
        try:
            decoded = json.loads(line)
        except ValueError:
            continue
        if isinstance(decoded, dict) and isinstance(decoded.get("error"), dict):
            return decoded
    return {}


class CommandFailure(RuntimeError):
    def __init__(self, message, stderr, stdout=b""):
        super().__init__(message)
        self.stdout = stdout
        envelope = cli_error(stderr)
        detail = envelope.get("error", {})
        code = detail.get("code")
        self.operation = detail.get("operation_id")
        self.uncertain = envelope.get("status") not in (401, 403) and code not in (
            "UNAUTHENTICATED", "UNAUTHORIZED", "FORBIDDEN", "PERMISSION_DENIED"
        ) and (
            code in ("OUTCOME_UNKNOWN", "OPERATION_WAIT_TIMEOUT") or
            detail.get("retry") == "verify_original_intent" and detail.get("effect") == "unknown" or
            code == "OPERATION_OBSERVE_FAILED" and self.operation is not None
        )


class API:
    def __init__(self, url, token, ca):
        self.url = url.rstrip("/")
        self.origin = urlsplit(self.url)
        self.headers = {"Authorization": f"Bearer {token}"}
        self.tls = ssl.create_default_context(cafile=ca) if self.origin.scheme == "https" else None

    def request(self, method, path, body=None, *, headers=None, statuses=(200,), anonymous=False):
        origin = self.origin
        connection = (HTTPSConnection(origin.hostname, origin.port, timeout=75, context=self.tls)
                      if self.tls else HTTPConnection(origin.hostname, origin.port, timeout=75))
        auth = {} if anonymous else self.headers
        with closing(connection):
            connection.request(method, "/v1/" + path, None if body is None else json.dumps(body),
                               {**auth, "Content-Type": "application/json", **(headers or {})})
            with connection.getresponse() as reply:
                raw, status, received = reply.read(), reply.status, reply.headers
        if status not in statuses:
            try:
                code = json.loads(raw).get("error", {}).get("code", "")
            except (ValueError, AttributeError):
                code = ""
            raise RuntimeError(f"{method} {path} returned HTTP {status} {code}")
        return (json.loads(raw) if raw else {}), received, status

    def get(self, path):
        return self.request("GET", path)[0]

    def change(self, method, path, body=None, *, revision=None, statuses=(200,)):
        headers = {
            "If-Control-Epoch": self.get("control")["control_epoch"],
            "Idempotency-Key": secrets.token_hex(16),
        }
        if revision is not None:
            headers["If-Match"] = f'"{revision}"'
        return self.request(method, path, body, headers=headers, statuses=statuses)[0]

    def owner_session(self, username, password):
        reply, headers, _ = self.request("POST", "auth/login", {"username": username, "password": password},
                                         headers={"Origin": self.url}, anonymous=True)
        return self.browser_session(headers["Set-Cookie"].split(";", 1)[0], reply["csrf_token"])

    def browser_session(self, cookie, csrf):
        owner = copy(self)
        owner.headers = {"Cookie": cookie, "Origin": self.url, "X-CSRF-Token": csrf}
        return owner


class Fixture:
    def __init__(self, args, root, *, token=None):
        self.args, self.root = args, root
        self.token = os.environ[args.token_env] if token is None else token
        self.api = API(args.url, self.token, args.ca_file)
        self.prefix = "boxd-cli-" + secrets.token_hex(8)
        self.machines = {}
        credentials = {args.token_env, args.owner_password_env, args.denied_token_env}
        self.env = {key: value for key, value in os.environ.items() if not key.startswith("SANDBOX")
                    and key not in credentials}
        self.env.update(HOME=str(root), XDG_CONFIG_HOME=str(root / "xdg"),
                        SANDBOXCTL_CONFIG_DIR=str(root / "ctl"), SANDBOX_TOKEN=self.token,
                        SANDBOX_URL=self.api.url)
        if args.ca_file:
            self.env["SANDBOX_CA_FILE"] = str(args.ca_file)

    def cli(self, *arguments, stdin=None, expected=0, env=None, timeout=260):
        environment = self.env if env is None else env
        result = subprocess.run([self.args.sandboxctl, *arguments], env=environment,
                                input=stdin, capture_output=True, timeout=timeout)
        if result.returncode != expected:
            error = result.stderr.decode(errors="replace")
            for secret in (self.token, environment.get("SANDBOX_TOKEN")):
                if secret:
                    error = error.replace(secret, "<redacted>")
            detail = " ".join(str(part) for part in arguments[:4])
            raise CommandFailure(f"sandboxctl {detail} returned {result.returncode}, expected {expected}: {error[-1200:]}",
                                 result.stderr, result.stdout)
        return result

    def machine_name(self, suffix):
        name = self.prefix + "-" + suffix
        self.machines[name] = None  # Keep the exact name if creation commits before a response is delivered.
        return name

    def record_machine(self, name, raw):
        receipt = json.loads(raw)
        mid = receipt.get("machine_id") or receipt.get("result", {}).get("machine_id")
        require(receipt.get("state") == "succeeded" and mid and mid.startswith("m_"),
                f"{name}: missing successful machine creation receipt")
        self.machines[name] = mid
        return mid

    def new(self, suffix):
        name = self.machine_name(suffix)
        result = self.cli("--json", "new", name, "--template", self.args.template,
                          "--size", self.args.size, "--no-connect")
        return self.record_machine(name, result.stdout)

    def ready(self, mid):
        self.api.get(f"machines/{mid}/wait?until=exec")

    def exec(self, machine, *argv, expected=0):
        return self.cli("exec", "--follow", "--cwd", "/", "--timeout-seconds", "180", machine, "--", *argv,
                        expected=expected)

    def stage_guest_cli(self, machine):
        self.ready(machine)
        remote = f"/tmp/{self.prefix}"
        self.exec(machine, "install", "-d", "-m", "0755", remote)
        self.exec(machine, "install", "-d", "-m", "0700", "-o", "dev", "-g", "dev", remote + "/home")
        self.cli("files", "put", machine, self.args.sandboxctl, remote + "/sandboxctl")
        self.exec(machine, "chmod", "0755", remote + "/sandboxctl")
        return remote

    def as_guest(self, machine, remote, *arguments, expected=0):
        return self.exec(machine, "/usr/sbin/runuser", "-u", "dev", "--", "/usr/bin/env",
                         "-u", "SANDBOX_TOKEN", "-u", "SANDBOX_URL", "-u", "SANDBOX_PROFILE",
                         "-u", "SANDBOXCTL_CONFIG_DIR", "-u", "SANDBOX_CA_FILE", f"HOME={remote}/home",
                         f"XDG_CONFIG_HOME={remote}/home/.config", remote + "/sandboxctl", *arguments,
                         expected=expected)

    def find(self, name):
        cursor, seen, matches = "", set(), []
        while cursor not in seen:
            seen.add(cursor)
            query = urlencode({"view": "identity", "ref": name, "limit": 100, "cursor": cursor})
            page = self.api.get("machines?" + query)
            matches.extend(row["machine_id"] for row in page["items"] if row["name"] == name)
            cursor = page.get("next_cursor")
            if not cursor:
                require(len(matches) <= 1, f"ambiguous fixture machine name {name}")
                return matches[0] if matches else None
        raise RuntimeError(f"repeated machine inventory cursor while cleaning {name}")

    def cleanup(self):
        failed = []
        for name, recorded in reversed(self.machines.items()):
            try:
                self.cleanup_machine(name, recorded)
            except Exception as error:
                failed.append(f"{name}: {error}")
        if failed:
            raise RuntimeError("fixture cleanup failed for " + "; ".join(failed))

    def wait_stop_capability(self, name, mid, view, *, timeout=90):
        generation = view["binding_generation"]
        expected_epoch = None
        deadline = monotonic() + timeout
        while True:
            require(view["machine_id"] == mid and view["name"] == name,
                    f"refusing to delete changed identity for {mid}")
            require(view["binding_generation"] == generation, f"{mid} changed binding while waiting to stop")
            if view["boot_mode"] != "system" or view["power_state"] != "running":
                return view
            binding = view.get("binding") or {}
            require(binding.get("status") == "current" and binding.get("binding_generation") == generation,
                    f"{mid} has no current binding for stop")
            epoch = binding.get("execution_epoch")
            if expected_epoch is None and epoch:
                expected_epoch = epoch
            require(expected_epoch is None or epoch == expected_epoch,
                    f"{mid} changed execution while waiting to stop")
            capability = view["capabilities"].get("lifecycle.stop", {})
            if capability.get("supported"):
                require(epoch, f"{mid} reported lifecycle.stop without a current execution epoch")
                return view
            reason = capability.get("reason_code", "missing capability")
            remaining = deadline - monotonic()
            if reason not in ("STOP_BARRIER_UNAVAILABLE", "CAPABILITY_NOT_VERIFIED") or remaining <= 0:
                raise RuntimeError(f"{mid} lifecycle.stop unavailable for binding {generation}, execution {epoch}: {reason}")
            # A fresh machine read can refresh the Worker observation for this execution.
            sleep(min(1, remaining))
            view = self.api.get(f"machines/{mid}")

    def cleanup_machine(self, name, recorded):
        observed_cleanup = None
        uncertain = False
        for attempt in range(3):
            try:
                mid = self.find(name)
                if mid is None:
                    return
                require(not recorded or recorded == mid, f"refusing to delete changed identity {mid}")
                recorded = mid
                view = self.api.get(f"machines/{mid}")
                operations = (observed_cleanup, view.get("operation_id"))
                for operation in dict.fromkeys(filter(None, operations)):
                    receipt = self.api.get(f"operations/{operation}/wait?until=terminal")
                    if operation == observed_cleanup or uncertain and receipt.get("kind") in ("delete", "stop"):
                        require(receipt.get("state") == "succeeded" and receipt.get("effect") in ("none", "applied"),
                                f"cleanup operation {operation} ended in {receipt.get('state')}/{receipt.get('effect')}")
                    current = self.find(name)
                    if current is None:
                        return
                    require(current == mid, f"refusing to delete changed identity {current}")
                    require(receipt.get("kind") != "delete" or receipt.get("state") != "succeeded",
                            f"delete operation {operation} completed but the machine is still listed")
                if any(operations):
                    view = self.api.get(f"machines/{mid}")
                view = self.wait_stop_capability(name, mid, view)
                self.cli("--json", "--strict-result", "delete", mid, "--force",
                         "--revision", str(view["revision"]), "--generation", str(view["binding_generation"]))
                require(self.find(name) is None, "machine is still listed after delete")
                return
            except CommandFailure as error:
                if not error.uncertain or attempt == 2:
                    raise
                observed_cleanup = error.operation
                uncertain = True
            except subprocess.TimeoutExpired:
                if attempt == 2:
                    raise
                uncertain = True
            except (ConnectionError, TimeoutError, IncompleteRead):
                if attempt == 2:
                    raise
            sleep(2)


def error_code(result, *expected, status=None):
    envelope = cli_error(result.stderr)
    if envelope.get("error", {}).get("code") not in expected or status is not None and envelope.get("status") != status:
        condition = f"HTTP {status} with code" if status is not None else "code"
        raise RuntimeError(f"expected {condition} in {expected}, got {result.stderr[-1200:]!r}")


def guest_copy(fixture):
    source = fixture.new("source")
    unrelated = fixture.new("unrelated")
    remote = fixture.stage_guest_cli(source)

    def guest(*args, expected=0):
        return fixture.as_guest(source, remote, "--json", *args, expected=expected)

    identity = json.loads(guest("identity").stdout)
    require(identity["machine_id"] == source, "the CLI did not use the attested source identity")
    required = {"machine.create", "machine.exec", "machine.files", "machine.delete"}
    require(required.issubset(identity["actions"]), "source template did not provide the ordinary Guest grants")
    name = fixture.machine_name("child")
    child = fixture.record_machine(name, guest("new", name).stdout)
    fixture.ready(child)
    command = json.loads(guest("exec", child, "--", "/bin/printf", "delegated exec").stdout)
    require(command["exit_code"] == 0 and base64.b64decode(command["stdout"]) == b"delegated exec",
            "the Guest could not execute on its own child")

    payload = b"report\r\n\x00\xff\n" + secrets.token_bytes(24)
    tree_payload = b"tree\n" + secrets.token_bytes(24)
    fixture.exec(source, "/usr/sbin/runuser", "-u", "dev", "--", "/usr/bin/python3", "-c", """
import base64, pathlib, sys
home = pathlib.Path(sys.argv[1])
(home / "tree" / "empty").mkdir(parents=True)
(home / "tree" / "nested").mkdir()
(home / "report file.bin").write_bytes(base64.b64decode(sys.argv[2]))
(home / "tree" / "nested" / "sample.bin").write_bytes(base64.b64decode(sys.argv[3]))
""", remote + "/home", base64.b64encode(payload).decode(), base64.b64encode(tree_payload).decode())
    fixture.exec(child, "mkdir", "-p", remote)
    report = remote + "/home/report file.bin"
    tree = remote + "/home/tree"
    guest("cp", report, f"{child}:{remote}/")
    guest("cp", "-r", tree, f"{child}:{remote}/")
    require(fixture.exec(child, "cat", remote + "/report file.bin").stdout == payload, "wrong copied file bytes")
    require(fixture.exec(child, "cat", remote + "/tree/nested/sample.bin").stdout == tree_payload,
            "wrong copied directory bytes")
    fixture.exec(child, "/bin/sh", "-ec", 'test -d "$1" && test -z "$(ls -A -- "$1")"', "empty-dir",
                 remote + "/tree/empty")

    unrelated_name = fixture.prefix + "-unrelated"
    deny_id, deny_name = remote + "/denied-id", remote + "/denied-name"
    fixture.ready(unrelated)
    fixture.exec(unrelated, "mkdir", "-p", deny_id, deny_name)
    for target, directory, codes in (
        (unrelated, deny_id, ("PERMISSION_DENIED",)),
        (unrelated_name, deny_name, ("FORBIDDEN", "PERMISSION_DENIED")),
    ):
        for copy_args in ((report,), ("-r", tree)):
            result = guest("cp", *copy_args, f"{target}:{directory}/", expected=1)
            error_code(result, *codes, status=403)
            require(not result.stdout, "denied copy returned a transfer result")

    for arguments in (
        ("exec", unrelated, "--", "/usr/bin/touch", deny_id + "/exec-marker"),
        ("agent", "start", unrelated, "--harness", "codex"),
        ("delete", unrelated, "--yes"),
    ):
        error_code(guest(*arguments, expected=1), "PERMISSION_DENIED", status=403)
    require(fixture.find(unrelated_name) == unrelated, "the ungranted target was removed")
    require(not fixture.api.get(f"machines/{unrelated}/agents")["items"], "a denied request created an Agent session")
    fixture.exec(unrelated, "/bin/sh", "-ec", '''
for directory do
    test -d "$directory" && test -z "$(ls -A -- "$directory")" || {
        printf 'unexpected effect at %s\n' "$directory" >&2
        exit 1
    }
done
''', "no-denied-writes", deny_id, deny_name)

    if fixture.args.agent:
        marker = fixture.prefix + "-agent"
        result = guest("agent", "run", child, "Reply with this verification marker: " + marker,
                       "--harness", fixture.args.agent, "--cwd", fixture.args.agent_cwd)
        require(marker in json.loads(result.stdout)["reply"], "the delegated Agent did not return the marker")
    else:
        print("Agent denial verified; positive Agent run requires --agent and a prepared harness.", flush=True)
    guest("stop", child)
    receipt = json.loads(guest("delete", child, "--yes").stdout)
    require(receipt["state"] == "succeeded" and fixture.find(name) is None, "the Guest did not delete its child")
    print("Guest CLI: creation, exec, copied bytes, HTTP 403 by ID and name, and no denied writes verified.", flush=True)


GTK_PROBE = r"""
from ctypes import CDLL, CFUNCTYPE, POINTER, byref, c_char_p, c_int, c_uint, c_void_p
import json
from pathlib import Path
import sys

root = Path(sys.argv[1])
gtk = CDLL("libgtk-3.so.0")
gdk = CDLL("libgdk-3.so.0")
glib = CDLL("libglib-2.0.so.0")

def bind(library, name, result, *arguments):
    method = getattr(library, name)
    method.restype = result
    method.argtypes = arguments
    return method

def widget(name, result, *arguments):
    return bind(gtk, name, result, c_void_p, *arguments)

bind(gtk, "gtk_init", None, c_void_p, c_void_p)(None, None)
window = bind(gtk, "gtk_window_new", c_void_p, c_int)(0)
widget("gtk_window_set_title", None, c_char_p)(window, b"CLI desktop fixture")
widget("gtk_window_set_default_size", None, c_int, c_int)(window, 500, 160)
box = bind(gtk, "gtk_box_new", c_void_p, c_int, c_int)(1, 20)
entry_new = bind(gtk, "gtk_entry_new", c_void_p)
first, target = entry_new(), entry_new()
placeholder = widget("gtk_entry_set_placeholder_text", None, c_char_p)
pack = widget("gtk_box_pack_start", None, c_void_p, c_int, c_int, c_uint)
for entry, label in ((first, b"Initially focused"), (target, b"Click and type here")):
    placeholder(entry, label)
    pack(box, entry, 0, 0, 12)
widget("gtk_container_add", None, c_void_p)(window, box)
widget("gtk_widget_show_all", None)(window)
widget("gtk_widget_grab_focus", None)(first)
widget("gtk_window_present", None)(window)

active = widget("gtk_window_is_active", c_int)
has_focus = widget("gtk_widget_has_focus", c_int)
text = widget("gtk_entry_get_text", c_char_p)
window_handle = widget("gtk_widget_get_window", c_void_p)
integer_pointer = POINTER(c_int)
origin = bind(gdk, "gdk_window_get_origin", c_int, c_void_p, integer_pointer, integer_pointer)
translate = widget("gtk_widget_translate_coordinates", c_int, c_void_p, c_int, c_int,
                   integer_pointer, integer_pointer)
width = widget("gtk_widget_get_allocated_width", c_int)
height = widget("gtk_widget_get_allocated_height", c_int)

def publish(name, value):
    draft = root / (name + ".tmp")
    draft.write_text(json.dumps(value))
    draft.replace(root / name)

ready, last = False, None
tick_type = CFUNCTYPE(c_int, c_void_p)

@tick_type
def observe(_):
    global ready, last
    if not ready and (not active(window) or not has_focus(first)):
        return 1
    state = {"first": text(first).decode(), "target": text(target).decode(),
             "target_focused": bool(has_focus(target))}
    if state != last:
        publish("input.json", state)
        last = state
    if not ready:
        x, y, tx, ty = c_int(), c_int(), c_int(), c_int()
        origin(window_handle(window), byref(x), byref(y))
        if translate(target, window, 0, 0, byref(tx), byref(ty)):
            publish("ready.json", {"x": x.value + tx.value + width(target) // 2,
                                   "y": y.value + ty.value + height(target) // 2})
            ready = True
    return 1

bind(glib, "g_timeout_add", c_uint, c_uint, tick_type, c_void_p)(100, observe, None)
bind(gtk, "gtk_main", None)()
"""


def png_dimensions(path):
    data = path.read_bytes()
    require(data[:8] == b"\x89PNG\r\n\x1a\n", f"{path.name}: not a PNG")
    cursor, shape, images = 8, None, 0
    while cursor + 12 <= len(data):
        length, tag = struct.unpack_from(">I4s", data, cursor)
        end = cursor + 8 + length
        require(end + 4 <= len(data) and zlib.crc32(data[cursor + 4:end]) == struct.unpack_from(">I", data, end)[0],
                f"{path.name}: invalid PNG chunk")
        if cursor == 8:
            require(tag == b"IHDR" and length == 13, f"{path.name}: missing PNG header")
            shape = struct.unpack_from(">II", data, cursor + 8)
        if tag == b"IDAT":
            images += 1
        if tag == b"IEND":
            require(length == 0 and end + 4 == len(data) and shape and min(shape) > 0 and images,
                    f"{path.name}: incomplete PNG")
            return shape
        cursor = end + 4
    raise RuntimeError(f"{path.name}: missing PNG end")


def desktop(fixture):
    machine = fixture.new("desktop")
    fixture.ready(machine)
    first, second = fixture.root / "before.png", fixture.root / "after.png"
    fixture.cli("desktop", "screenshot", machine, "-o", first)
    w, h = png_dimensions(first)
    base = f"machines/{machine}/computer"
    current = fixture.api.get(base + "/display")
    key = secrets.token_hex(16)
    generations = {field: current[field] for field in ("binding_generation", "execution_epoch", "display_generation")}
    held = fixture.api.change("POST", base + "/actions", {
        **generations, "action_id": key, "action": {"type": "hold", "width": w, "height": h},
    })
    require(held["status"] == "completed" and fixture.api.get(base + "/display")["held"],
            "the desktop did not enter a held display state")

    script = fixture.root / "input-probe.py"
    script.write_text(GTK_PROBE)
    remote = f"/tmp/{fixture.prefix}"
    fixture.exec(machine, "install", "-d", "-m", "0755", "-o", "sandbox", "-g", "sandbox", remote)
    fixture.cli("files", "put", machine, script, remote + "/input-probe.py")
    fixture.exec(machine, "chmod", "0644", remote + "/input-probe.py")
    unit = fixture.prefix + "-gtk"
    fixture.exec(machine, "systemd-run", "--quiet", "--collect", "--unit=" + unit, "--uid=sandbox",
                 "--setenv=DISPLAY=:54", "--setenv=XAUTHORITY=/run/sandbox-desktop/Xauthority",
                 "--setenv=XDG_RUNTIME_DIR=/run/sandbox-desktop/session",
                 "/usr/bin/python3", remote + "/input-probe.py", remote)

    def read_probe(name):
        raw = fixture.exec(machine, "/bin/sh", "-ec", 'if test -f "$1"; then cat -- "$1"; fi',
                           "read-probe", remote + "/" + name).stdout
        return json.loads(raw) if raw else None

    try:
        point = eventually(lambda: read_probe("ready.json"), "the GTK fixture never received initial focus")
        x, y = point["x"], point["y"]
        require(0 <= x < w and 0 <= y < h, "the input target was outside the captured display")
        fixture.cli("desktop", "click", machine, str(x), str(y))
        eventually(lambda: read_probe("input.json")["target_focused"], "the CLI click did not focus the second field")
        marker = "桌面回读 " + fixture.prefix
        fixture.cli("desktop", "type", machine, "-", stdin=marker.encode())
        expected = {"first": "", "target": marker, "target_focused": True}
        eventually(lambda: read_probe("input.json") == expected, "the focused field did not receive the CLI text")
        fixture.cli("desktop", "screenshot", machine, "-o", second)
        require(png_dimensions(second) == (w, h), "held screenshot size changed")
        require(first.read_bytes() != second.read_bytes(), "the two screenshots show the same image")
    finally:
        fixture.exec(machine, "/bin/sh", "-ec", 'if systemctl --quiet is-active "$1"; then systemctl stop "$1"; fi',
                     "stop-probe", unit)
    released = json.loads(fixture.cli("--json", "desktop", "release", machine).stdout)
    require(released["status"] == "completed" and not fixture.api.get(base + "/display")["held"],
            "the CLI did not release the held display")
    with ExitStack() as credentials:
        if fixture.args.denied_token_env:
            token = os.environ[fixture.args.denied_token_env]
        else:
            scope = {"access": "read", "machine_id": machine}
            issued = fixture.api.change("POST", "tokens", {
                "label": fixture.prefix + "-desktop-read", "scope": scope,
                "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat(),
            })
            credentials.callback(fixture.api.change, "DELETE", f"tokens/{issued['token_id']}",
                                 revision=issued["revision"])
            require(issued["scope"] == scope, "the deny-test token was not scoped to read this test machine")
            token = issued["token"]
        denied_env = {**fixture.env, "SANDBOX_TOKEN": token}
        checks = (("screenshot", machine, "-o", fixture.root / "denied.png"),
                  ("click", machine, str(x), str(y)), ("type", machine, "blocked"), ("release", machine))
        for action in checks:
            error_code(fixture.cli("--json", "desktop", *action, expected=1, env=denied_env),
                       "PERMISSION_DENIED", status=403)
        require(not (fixture.root / "denied.png").exists(), "forbidden capture left a PNG")
    print(f"Desktop CLI: {w}×{h} PNGs, GTK focus and UTF-8 readback, release, and four HTTP 403 checks.", flush=True)


def stop_daemon(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=8)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)


def local_bridge(fixture, owner=None):
    machine = fixture.new("bridge")
    remote = fixture.stage_guest_cli(machine)
    args = fixture.args
    with ExitStack() as resources:
        if owner is None:
            owner = fixture.api.owner_session(args.owner_username, os.environ[args.owner_password_env])
            resources.callback(owner.request, "POST", "auth/logout", {})
        proof = base64.urlsafe_b64encode(secrets.token_bytes(32)).decode().rstrip("=")
        authorization = owner.request("POST", "auth/device-authorizations", {
            "label": fixture.prefix, "platform": "integration", "client_version": "cli-live",
            "exchange_challenge": hashlib.sha256(proof.encode()).hexdigest(),
        }, anonymous=True, statuses=(201,))[0]
        path = f"auth/device-authorizations/{authorization['authorization_id']}"
        owner.change("POST", path + "/decision", {"user_code": authorization["user_code"], "decision": "approved"})
        exchange = owner.request("POST", path + "/exchange", {"exchange_proof": proof}, anonymous=True)[0]
        device = exchange["device"]["device_id"]

        def revoke_device():
            route = f"devices/{device}"
            owner.change("DELETE", route, revision=owner.get(route)["revision"])

        resources.callback(revoke_device)
        grant = owner.change("POST", "guest-grants", {
            "source_machine_id": machine, "action": "local_bridge.read", "scope": "self", "automatic": True,
            "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=15)).isoformat(),
            "maximum_uses": 24, "maximum_concurrent": 4, "limits": {"max_bridge_result_bytes": 1 << 20},
        })
        resources.callback(owner.change, "DELETE", "guest-grants/" + grant["grant_id"], {},
                           revision=grant["revision"])

        home = fixture.root / "bridge"
        profile = home / "ctl/profiles/default"
        for directory in (home, home / "ctl", profile.parent, profile):
            directory.mkdir(mode=0o700)
        saved = profile / "profile.json"
        stored = {"origin": fixture.api.url, "device_id": device, "token": exchange["credential"]}
        if args.ca_file:
            stored["ca_file"] = str(args.ca_file)
        with os.fdopen(os.open(saved, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as handle:
            json.dump(stored, handle)

        env = {key: value for key, value in fixture.env.items() if key not in {"SANDBOX_URL", "SANDBOX_TOKEN"}}
        env.update(HOME=str(home), SANDBOXCTL_CONFIG_DIR=str(home / "ctl"))
        fixture.cli("daemon", "settings", "--ssh-sync=false", "--bridge=true", env=env)
        payload = b"authorized fixture share\n" + secrets.token_hex(16).encode() + b"\n"
        shared = home / "report.txt"
        shared.write_bytes(payload)
        fixture.cli("local", "share", "add", "report", shared, env=env)
        unshared = home / "unshared"
        unshared.write_bytes(b"fixture file without a share")
        daemon = subprocess.Popen([args.sandboxctl, "daemon", "run"], env=env, stdin=subprocess.DEVNULL,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        resources.callback(stop_daemon, daemon)

        def guest(*command, expected=0):
            return fixture.as_guest(machine, remote, "--json", "guest", "local", *command, expected=expected)

        def device_online():
            require(daemon.poll() is None, "the fixture's device daemon exited")
            available = json.loads(guest("devices").stdout)["devices"]
            return any(row["device_id"] == device and row["connected"] for row in available)

        eventually(device_online, "the attested Guest did not discover its fixture device", timeout=25)
        shares = json.loads(guest("ls", "--device", device).stdout)
        require(shares["device_id"] == device and shares["shares"] == ["report"], "unexpected device or shared files")
        require(guest("read", "report", "--device", device).stdout == payload, "shared file bytes differ")
        for name, code in (("unshared", "BRIDGE_SHARE_NOT_FOUND"), ("/etc/passwd", "CLI_ERROR")):
            denied = guest("read", name, "--device", device, expected=1)
            error_code(denied, code)
            require(not denied.stdout, "denied shared path returned bytes")
        print("Guest local: device selection, share list, exact bytes, and denied unshared paths verified.", flush=True)


def machine_reboot(fixture):
    mid = fixture.new("reboot")
    fixture.ready(mid)
    before = fixture.wait_stop_capability(fixture.prefix + "-reboot", mid, fixture.api.get(f"machines/{mid}"))
    boot = fixture.exec(mid, "/bin/cat", "/proc/sys/kernel/random/boot_id").stdout
    payload = secrets.token_hex(24)
    path = "/home/pock/boxd-reboot-fixture"
    fixture.exec(mid, "/bin/sh", "-ec", 'umask 077; printf "%s" "$1" > "$2"; sync', "write", payload, path)

    client = fixture.args.reboot_client
    if client == "cli":
        accepted = json.loads(fixture.cli("--json", "--no-wait", "reboot", mid).stdout)
    elif client == "python":
        from sandbox_platform import Client
        with Client(fixture.api.url, fixture.token, verify=fixture.api.tls or True) as sdk:
            accepted = sdk.machines.reboot(mid)
    else:
        program = """
import { BrowserClient } from './sdk/typescript/dist/index.js'
const client = new BrowserClient(process.env.SANDBOX_URL, process.env.SANDBOX_TOKEN)
try {
  const accepted = await client.machines.reboot(process.env.BOXD_REBOOT_MACHINE)
  process.stdout.write(JSON.stringify(accepted))
} finally { await client.close() }
"""
        env = {**fixture.env, "BOXD_REBOOT_MACHINE": mid}
        if fixture.args.ca_file:
            env["NODE_EXTRA_CA_CERTS"] = str(fixture.args.ca_file)
        result = subprocess.run([fixture.args.node, "--input-type=module", "-e", program],
                                cwd=Path(__file__).resolve().parents[2], env=env, capture_output=True, timeout=75)
        error = result.stderr.decode(errors="replace").replace(fixture.token, "<redacted>")
        require(result.returncode == 0, f"TypeScript SDK reboot failed to return an operation: {error[-1000:]}")
        accepted = json.loads(result.stdout)

    operation = accepted["operation_id"]
    outcome = fixture.api.get(f"operations/{operation}/wait?until=terminal")
    require(outcome["kind"] == "reboot" and outcome["state"] == "succeeded" and outcome["machine_id"] == mid,
            f"reboot operation {operation} did not complete for {mid}: {outcome.get('error')}")
    fixture.ready(mid)
    after = fixture.api.get(f"machines/{mid}")
    require(after["binding_generation"] == before["binding_generation"] and
            after["binding"]["execution_epoch"] == before["binding"]["execution_epoch"] + 1,
            "the reboot did not start a new execution on the original binding")
    require(fixture.exec(mid, "/bin/cat", "/proc/sys/kernel/random/boot_id").stdout != boot, "Guest boot ID is unchanged")
    require(fixture.exec(mid, "/bin/cat", path).stdout == payload.encode(), "persistent file did not survive reboot")
    print(f"Machine reboot ({client}): one operation, new Guest execution and persistent file verified.", flush=True)


def machine_checkpoints(fixture):
    machine = fixture.new("checkpoints")
    fixture.ready(machine)
    disk = "/home/pock/checkpoint-disk-marker"
    memory = "/dev/shm/checkpoint-memory-marker"

    def write(value):
        fixture.exec(machine, "/bin/sh", "-ec", 'printf "%s" "$1" > "$2"; printf "%s" "$1" > "$3"; sync',
                     "write", value, disk, memory)

    def save(label, expected=0):
        result = fixture.cli("--json", "machines", "checkpoint", "save", machine, "--label", label, expected=expected)
        if expected:
            error_code(result, "CHECKPOINT_LIMIT", status=409)
            return None
        saved = json.loads(result.stdout)
        require(saved["state"] == "succeeded", f"checkpoint {label} did not complete")
        return saved["result"]["checkpoint_id"]

    payload = secrets.token_hex(24)
    original = fixture.api.get(f"machines/{machine}")
    write(payload)
    points = [save(f"fixture-{i}") for i in range(10)]
    save("refused-eleventh", expected=1)
    entries = json.loads(fixture.cli("--json", "machines", "checkpoint", "list", machine).stdout)["items"]
    require({entry["snapshot_id"] for entry in entries} == set(points), "original machine checkpoint list differs")
    fixture.cli("--json", "machines", "checkpoint", "delete", machine, points[1])
    save("replacement")

    refused = fixture.cli("--json", "new", fixture.machine_name("refused-checkpoint"), "--from-snapshot", points[0], expected=1)
    error_code(refused, "CHECKPOINT_REQUIRES_SOURCE", status=409)
    other = fixture.new("unrelated-checkpoint")
    refused = fixture.cli("--json", "machines", "checkpoint", "rollback", other, points[0], expected=1)
    error_code(refused, "NOT_FOUND", status=404)

    write("after-checkpoint")
    rolled = json.loads(fixture.cli("--json", "machines", "checkpoint", "rollback", machine, points[0]).stdout)
    require(rolled["state"] == "succeeded" and rolled["machine_id"] == machine, "rollback changed the machine ID")
    fixture.ready(machine)
    current = fixture.api.get(f"machines/{machine}")
    require(current["name"] == original["name"] and current.get("web_url") == original.get("web_url"), "rollback changed the machine address")
    for path in (disk, memory):
        require(fixture.exec(machine, "/bin/cat", path).stdout == payload.encode(), f"checkpoint did not restore {path}")
    print("Machine checkpoints: quota, delete and replace, original-only rollback, disk and memory bytes verified.", flush=True)


def stopped_machine_resize(fixture):
    machine = fixture.new("stopped-resize")
    fixture.ready(machine)
    path = f"machines/{machine}"
    before = fixture.wait_stop_capability(fixture.prefix + "-stopped-resize", machine, fixture.api.get(path))
    cpus_path = "/sys/devices/system/cpu/online"
    require(fixture.exec(machine, "/bin/cat", cpus_path).stdout.strip() == b"0", "expected a one-CPU initial Guest")

    def guest_memory_kib():
        return int(fixture.exec(machine, "/bin/cat", "/proc/meminfo").stdout.splitlines()[0].split()[1])

    old_memory = guest_memory_kib()
    fixture.cli("--json", "machines", "stop", machine)
    stopped = fixture.api.get(path)
    require(stopped["power_state"] == "stopped", "cold resize requires a stopped Guest")
    response = fixture.cli("--json", "machines", "resize", machine, "--cpus", "2", "--memory-mib", "1536")
    receipt = json.loads(response.stdout)
    require(receipt["state"] == "succeeded" and receipt["result"]["status"] == "applies_on_start",
            "cold resize did not save a next-launch configuration")
    after = fixture.api.get(path)
    require(after["power_state"] == "stopped" and after["binding_generation"] == before["binding_generation"] and
            after["binding"]["execution_epoch"] == stopped["binding"]["execution_epoch"], "resize changed the stopped execution")
    requested = fixture.api.get(f"{path}/resources")["requested"]
    require(requested["cpu_count"] == 2 and requested["memory_mib"] == 1536, "saved configuration differs")
    fixture.cli("--json", "machines", "start", machine)
    fixture.ready(machine)
    started = fixture.api.get(path)
    require(started["binding_generation"] == before["binding_generation"] and
            started["binding"]["execution_epoch"] > stopped["binding"]["execution_epoch"], "cold start changed machine binding")
    require(fixture.exec(machine, "/bin/cat", cpus_path).stdout.strip() == b"0-1", "Guest did not boot with two online CPUs")
    require(guest_memory_kib() >= old_memory + 384 * 1024, "Guest did not boot with the increased RAM")
    print("Stopped resource change: CLI saved CPU/RAM without starting the machine and the next Guest boot used both.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--case", choices=("guest", "desktop", "bridge", "reboot", "checkpoint", "stopped-resize"), required=True)
    parser.add_argument("--url", required=True, help="Explicit origin of an isolated Platform installation")
    parser.add_argument("--sandboxctl", type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--template", required=True, help="Registered System template for the chosen case")
    parser.add_argument("--token-env", default="SANDBOX_TOKEN", help="Environment variable containing the fixture token")
    parser.add_argument("--ca-file", type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--size", default="1c1g")
    parser.add_argument("--agent", help="Optional prepared Guest Agent harness for the guest case")
    parser.add_argument("--agent-cwd", default="/home/pock")
    parser.add_argument("--denied-token-env", help="Desktop case: env variable containing a token without tunnel access")
    parser.add_argument("--owner-username", help="Bridge case: owner authorized to create a temporary device and grant")
    parser.add_argument("--owner-password-env", default="BOXD_CLI_TEST_OWNER_PASSWORD", help="Bridge case: owner password env variable")
    parser.add_argument("--reboot-client", choices=("cli", "python", "typescript"), default="cli")
    parser.add_argument("--node", default="node", help="Node binary for the TypeScript reboot case")
    args = parser.parse_args()
    origin = urlsplit(args.url)
    if (origin.scheme not in {"http", "https"} or not origin.hostname or origin.username is not None or
            origin.path not in {"", "/"} or origin.query or origin.fragment or
            origin.scheme == "http" and origin.hostname not in {"localhost", "127.0.0.1", "::1"}):
        parser.error("--url must be an HTTPS origin or a loopback HTTP origin")
    if not os.environ.get(args.token_env):
        parser.error(f"set {args.token_env} to a manage credential for the isolated Platform")
    if args.case == "bridge" and not (args.owner_username and os.environ.get(args.owner_password_env)):
        parser.error(f"bridge requires --owner-username and {args.owner_password_env}")
    if args.denied_token_env and not os.environ.get(args.denied_token_env):
        parser.error(f"set {args.denied_token_env} to a credential without desktop access")
    os.umask(0o077)

    def terminate(_signal, _frame):
        raise SystemExit("interrupted; cleaning fixture resources")

    signal.signal(signal.SIGTERM, terminate)
    with tempfile.TemporaryDirectory(prefix="df-cli-") as directory, ExitStack() as stack:
        fixture = Fixture(args, Path(directory))
        print(f"Fixture {fixture.prefix} ({args.case})", flush=True)
        stack.callback(fixture.cleanup)
        cases = {"guest": guest_copy, "desktop": desktop, "bridge": local_bridge,
                 "reboot": machine_reboot, "checkpoint": machine_checkpoints, "stopped-resize": stopped_machine_resize}
        cases[args.case](fixture)


if __name__ == "__main__":
    main()
