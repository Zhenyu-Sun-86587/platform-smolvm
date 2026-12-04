#!/usr/bin/env python3
"""Read two real local daemons through one isolated Worker-attested KVM Guest."""

import argparse
import base64
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
import json
import os
import pwd
from pathlib import Path
import secrets
import shlex
import shutil
import subprocess
import sys
import tempfile

from authorized_services_kvm import tls_setup
from boxd_plan_cli_live import Fixture as LiveCLI
from boxd_plan_cli_live import local_bridge, machine_checkpoints, machine_reboot, stopped_machine_resize
from fork_states_cli_kvm import FORK_NETWORK, FORK_POWERS, exercise_fork_states
from guest_automatic_identity_kvm import guest_request
from guest_self_delete_kvm import create_machine, device_login
from managed_system_vsock import Platform, request, wait_for
from m02_claude_clipboard import png as claude_image
from volume_create_cli_kvm import exercise_create_volumes


BRIDGE = "guest/local-bridge"
ACTION = "local_bridge.read"
GUEST_CLI = "/usr/local/bin/sandboxctl"
PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGM4YywIAALfARHxk3LHAAAAAElFTkSuQmCC")
SYSTEM_PATH = "/usr/sbin:/usr/bin:/sbin:/bin"
EXT4_SCENARIOS = {"device-browser", "cli-reboot", "cli-checkpoint", "cli-stopped-resize", "cli-create-volumes", "cli-fork-states"}


def due(seconds):
    return (datetime.now(timezone.utc) + timedelta(seconds=seconds)).isoformat(timespec="milliseconds")


def ext4_mount_evidence(path):
    mount = subprocess.check_output(["findmnt", "--noheadings", "--raw", "--output", "FSTYPE,TARGET",
                                     "--target", path], text=True).strip()
    filesystem, _, target = mount.partition(" ")
    if filesystem != "ext4":
        raise RuntimeError(f"{path} must be on ext4 for this scenario (found {mount})")
    return f"{path.name}={filesystem} mount={target}"


class Device:
    def __init__(self, platform, ca, label, *, ordinary_user=False):
        self.id, self.credential = device_login(platform, label)
        self.home = platform.root / label
        self.home.mkdir(mode=0o700)
        self.config = self.home / "c"
        profile = self.config / "profiles/default"
        profile.mkdir(parents=True, mode=0o700)
        for directory in (self.config, profile.parent):
            directory.chmod(0o700)
        self.process_identity = {}
        if ordinary_user:
            try:
                account = pwd.getpwnam("dev")
            except KeyError:
                account = pwd.getpwnam("nobody")
            assert account.pw_uid != 0
            self.process_identity = {"user": account.pw_uid, "group": account.pw_gid, "extra_groups": []}
            copied_ca = self.home / "ca.pem"
            shutil.copyfile(ca, copied_ca)
            ca = copied_ca
        config_file = profile / "profile.json"
        config_file.touch(mode=0o600)
        config_file.write_text(json.dumps(dict(origin=platform.origin, token=self.credential,
                                               device_id=self.id, ca_file=str(ca))))
        if ordinary_user:
            for target in (self.home, self.config, profile.parent, profile, config_file, ca):
                os.chown(target, account.pw_uid, account.pw_gid)
        self.env = dict(PATH=os.defpath, HOME=str(self.home), XDG_CONFIG_HOME=str(self.config),
                        XDG_CACHE_HOME=str(self.home / "cache"), SSH_ASKPASS_REQUIRE="never",
                        TMPDIR=str(self.home))
        self.cli = platform.args.sandboxctl
        self.body = (label + " line one\n" + label + " line two\n").encode()
        self.daemon = None

    def run(self, args, code=0):
        out = subprocess.run(args, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=35,
                             **self.process_identity)
        error = out.stderr.decode(errors="replace").replace(self.credential, "<redacted>")
        assert out.returncode == code, (args, code, out.returncode, error)
        return out.stdout

    def ctl(self, *args, code=0):
        return self.run([self.cli, "--config-dir", self.config, *args], code)

    def start(self, stack, *, browser=None, seed_shares=True):
        if browser:
            bin_dir = self.home / "bin"
            bin_dir.mkdir(mode=0o700)
            wrapper = bin_dir / "google-chrome"
            wrapper.write_text("#!/bin/sh\nexec " + shlex.quote(str(browser)) + ' "$@"\n')
            wrapper.chmod(0o700)
            for target in (bin_dir, wrapper):
                os.chown(target, self.process_identity["user"], self.process_identity["group"])
            self.env["PATH"] = str(bin_dir) + ":" + self.env["PATH"]
        self.ctl("daemon", "settings", "--ssh-sync=false", "--bridge=true")
        if browser:
            self.ctl("daemon", "settings", "--browser=true")
        if seed_shares:
            saved = self.home / "shared.txt"
            saved.write_bytes(self.body)
            self.ctl("local", "share", "add", "report", saved)
            image = self.home / "sample.png"
            image.write_bytes(PNG)
            self.ctl("local", "clipboard", "publish", image)
        log = stack.enter_context((self.home / "daemon.log").open("wb"))
        self.daemon = subprocess.Popen([self.cli, "--config-dir", self.config, "daemon", "run"],
                                       env=self.env, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                       **self.process_identity)
        stack.callback(self.stop)

    def stop(self):
        if self.daemon is not None and self.daemon.poll() is None:
            self.daemon.terminate()
            try:
                self.daemon.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.daemon.kill()
                self.daemon.wait(timeout=5)


def guest_probe(platform, execution):
    wait_for(lambda: platform.guest(execution, ["cat", "/proc/1/comm"]) == b"systemd\n",
             retry=(RuntimeError, OSError), timeout=30)
    wait_for((platform.relay_dir / (execution["incarnation_id"] + ".sock")).is_socket, timeout=25)
    return wait_for(lambda: platform.place_probe(execution, platform.args.probe),
                    timeout=25, retry=(RuntimeError, OSError))


def exercise(platform, ca, stack):
    node = create_machine(platform, "m02-bridge")
    machine = "machines/" + node
    _, execution = platform.context(node)
    probe = guest_probe(platform, execution)
    alpha, beta = (Device(platform, ca, label) for label in ("alpha", "beta"))

    def call(method, path, *, token=None, body=None, headers=None):
        return guest_request(platform, execution, probe, method, path, token=token, body=body, headers=headers)

    def checked(method, path, status=200, **kwargs):
        actual, raw = call(method, path, **kwargs)
        assert actual == status, (method, path, actual, status, raw)
        return json.loads(raw)

    denied_status, _ = call("POST", "guest/credential", body={"action": ACTION})
    assert denied_status in (401, 403), denied_status
    grant = platform.change("guest-grants", "m02-approve-bridge", {
        "source_machine_id": node, "action": ACTION, "scope": "self", "automatic": True,
        "expires_at": due(900), "maximum_uses": 24, "maximum_concurrent": 4,
        "limits": {"max_bridge_result_bytes": 1 << 20},
    }, status=200)["grant_id"]

    def mint():
        return checked("POST", "guest/credential", body={"action": ACTION, "grant_id": grant})["token"]

    token = mint()

    def guest_devices():
        return checked("GET", BRIDGE + "/devices", token=token)

    def online(device):
        devices = platform.app("local-bridge/devices")["devices"]
        return any(item["device_id"] == device.id and item["connected"] for item in devices)

    def payload(kind="file_read", **fields):
        base = {"request_id": "br_" + secrets.token_hex(16), "type": kind, "expires_at": due(90)}
        if kind == "file_read":
            base["share"] = "report"
        return {**base, **fields}

    def denied(body, code):
        status, raw = call("POST", BRIDGE + "/requests", token=token, body=body)
        assert status >= 400 and json.loads(raw)["error"]["code"] == code, (status, raw)

    def result_for(route):
        status, raw = call("GET", route, token=token)
        if status == 202:
            return None
        assert status == 200, (status, raw)
        return raw

    alpha.start(stack)
    wait_for(lambda: online(alpha), timeout=12)
    denied(payload(device=beta.id), "BRIDGE_DEVICE_OFFLINE")
    beta.start(stack)
    wait_for(lambda: online(beta), timeout=12)
    assert guest_devices()["default_device_id"] == beta.id
    implicit = payload()
    selected = checked("POST", BRIDGE + "/requests", 202, token=token, body=implicit)
    assert selected["device_id"] == beta.id and not selected.get("source_device_id"), selected
    implicit_route = BRIDGE + "/requests/" + implicit["request_id"]
    assert wait_for(lambda: result_for(implicit_route), timeout=12) == beta.body
    print("Two connected daemons, unbound most-recent default and explicit offline selection verified", flush=True)

    explicit = payload("clipboard_png", device="alpha")
    selected = checked("POST", BRIDGE + "/requests", 202, token=token, body=explicit)
    assert selected["device_id"] == alpha.id, selected
    route = BRIDGE + "/requests/" + explicit["request_id"]
    assert wait_for(lambda: result_for(route), timeout=12) == PNG
    original = checked("GET", route + "/receipt", token=token)
    assert original["request_id"] == explicit["request_id"] and original["state"] == "complete", original
    token = mint()
    replay = checked("POST", BRIDGE + "/requests", 202, token=token, body=explicit)
    assert replay["request_id"] == original["request_id"] and replay["device_id"] == alpha.id, replay
    assert result_for(route) == PNG
    for body, headers in ((payload(source_device_id=alpha.id), {}),
                          (payload(), {"X-Sandbox-Bridge-Source-Proof": alpha.id})):
        status, _ = call("POST", BRIDGE + "/requests", token=token, body=body, headers=headers)
        assert status in (400, 401, 403), status
    print("Explicit PNG selection, original receipt after token renewal, and unverified sources rejected", flush=True)

    def terminal(device, *command):
        def api(method, path, body=None, extra=None):
            headers = {"Authorization": "Bearer " + device.credential, **(extra or {})}
            return request(platform.api_connection(), method, "/v1/" + path, body, headers)[0]

        started = api("POST", machine + "/execs", {"argv": command, "tty": True, "timeout_seconds": 25},
                      {"If-Control-Epoch": platform.epoch, "Idempotency-Key": secrets.token_hex(16)})

        def finished():
            final = api("GET", "execs/" + started["exec_id"] + "/output")
            if final.get("state") not in {"starting", "running", "reserved"}:
                return final

        return wait_for(finished, timeout=25)

    def guest_cli(*command):
        return [GUEST_CLI, "guest", "local", *command]

    cli_receipt = platform.guest(execution, guest_cli("receipt", explicit["request_id"], "--grant", grant, "--json"))
    assert json.loads(cli_receipt)["request_id"] == explicit["request_id"], cli_receipt

    def make_beta_default():
        selected = payload(device=beta.id)
        checked("POST", BRIDGE + "/requests", 202, token=token, body=selected)
        selected_route = BRIDGE + "/requests/" + selected["request_id"]
        assert wait_for(lambda: result_for(selected_route), timeout=12) == beta.body
        wait_for(lambda: guest_devices().get("default_device_id") == beta.id, timeout=12)

    def terminal_bytes(result):
        output = b"".join(base64.b64decode(chunk["data"]) for chunk in result["output"])
        assert result["exit_code"] == 0, output
        return output

    make_beta_default()
    pty = terminal(alpha, *guest_cli("devices"), "--json")
    assert json.loads(terminal_bytes(pty))["source_device_id"] == alpha.id, pty
    pty = terminal(alpha, *guest_cli("read", "report", "--head", "1"))
    assert terminal_bytes(pty).endswith(b"alpha line one\r\n"), pty
    pty = terminal(alpha, *guest_cli("read", "report", "--head", "1", "--device", "beta"))
    assert terminal_bytes(pty).endswith(b"beta line one\r\n"), pty
    print("API PTY inherits alpha with beta online and honors an explicit beta selection", flush=True)

    path = alpha.home / "ssh-config"
    path.write_text("# fixture user config\n")
    path.chmod(0o600)
    alpha.ctl("ssh-config", "sync", "--install", "--ssh-config", path)
    assert "Include " in path.read_text() and "# fixture user config" in path.read_text()
    alias = "m02-bridge.sandbox"
    ssh = ["ssh", "-F", path, "-oBatchMode=yes", alias]
    make_beta_default()
    observed = json.loads(alpha.run([*ssh, *guest_cli("devices"), "--json"]))
    assert observed["source_device_id"] == alpha.id, observed
    assert alpha.run([*ssh, *guest_cli("read", "report")]) == alpha.body
    alpha.stop()
    assert alpha.run([*ssh, "exit 24"], code=24) == b""
    source = alpha.home / "shared.txt"
    remote = alias + ":/tmp/m02-scp-sample"
    downloaded = alpha.home / "downloaded.txt"
    alpha.run(["scp", "-q", "-F", path, "-oBatchMode=yes", source, remote])
    alpha.run(["scp", "-q", "-F", path, "-oBatchMode=yes", remote, downloaded])
    assert downloaded.read_bytes() == alpha.body
    alpha.ctl("local", "device", "revoke", alpha.id)
    denied(payload(device=alpha.id), "BRIDGE_DEVICE_DISABLED")
    alpha.run(["ssh", "-F", path, "-oBatchMode=yes", alias, "true"], code=255)
    assert beta.ctl("ssh", node, "--", *guest_cli("read", "report")) == beta.body
    print("Stock OpenSSH Include binds its source and retains exit status and scp after stopping the daemon",
          flush=True)

    identity = beta.home / "native-ssh"
    beta.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", identity])
    public_key = identity.with_suffix(".pub")
    beta.ctl("account", "link-ssh-key", public_key)
    key_fields = public_key.read_bytes().split()[:2]
    authorized_keys = "/etc/ssh/sandbox-managed/authorized_keys"
    wait_for(lambda: key_fields in [line.split()[:2] for line in platform.guest(execution, ["cat", authorized_keys]).splitlines()],
             timeout=25, retry=(RuntimeError, OSError))
    native_ssh = r"""umask 077
directory=$(mktemp -d /tmp/m02-native-ssh.XXXXXXXX)
trap 'rm -r -- "$directory"' EXIT
cat > "$directory/id"
printf '[127.0.0.1]:2222 %s\n' "$(ssh-keygen -y -f /etc/ssh/sandbox-managed/host_ed25519_key)" > "$directory/known"
ssh -F /dev/null -p 2222 -o BatchMode=yes -o IdentitiesOnly=yes -o IdentityAgent=none \
    -o StrictHostKeyChecking=yes -o GlobalKnownHostsFile=/dev/null \
    -o "UserKnownHostsFile=$directory/known" -i "$directory/id" root@127.0.0.1 "$@"
"""
    unbound = platform.guest(execution, ["/bin/sh", "-ec", native_ssh, "native-ssh", *guest_cli("devices", "--json")],
                             identity.read_text())
    observed = json.loads(unbound)
    assert not observed.get("source_device_id") and observed["default_device_id"] == beta.id, observed
    print("Native OpenSSH with a linked key authenticates and reports an unbound bridge source", flush=True)

    old_epoch = execution["execution_epoch"]
    platform.complete(platform.change(machine + "/stop", "m02-stop", {}, platform.app(machine)))
    platform.complete(platform.change(machine + "/start", "m02-start", {}, platform.app(machine)))
    _, execution = platform.context(node)
    assert execution["execution_epoch"] > old_epoch
    probe = guest_probe(platform, execution)
    assert call("GET", implicit_route + "/receipt", token=token)[0] in (401, 403)
    token = mint()
    assert call("GET", implicit_route + "/receipt", token=token)[0] in (401, 403, 404)
    print("Restarted Guest cannot recover a receipt from the previous execution", flush=True)


def exercise_device_browser(platform, ca, stack):
    machine_id = create_machine(platform, "m02-device-browser")
    wait_for(lambda: platform.app("machines/" + machine_id).get("task_metadata_status") == "complete", timeout=35)
    _view, execution = platform.context(machine_id)
    platform.change("guest-grants", "m02-browser-grant", {
        "source_machine_id": machine_id, "action": ACTION, "automatic": True, "scope": "self",
        "maximum_uses": 20, "expires_at": due(1200),
    }, status=200)
    def revoke(device):
        route = "devices/" + device.id
        current = platform.app(route)
        platform.app(route, "DELETE", headers={
            "If-Control-Epoch": platform.epoch, "If-Match": f'"{current["revision"]}"',
            "Idempotency-Key": "m02-revoke-browser-device-" + device.id,
        })

    alpha, beta = (Device(platform, ca, label, ordinary_user=True) for label in ("alpha", "beta"))
    stack.callback(revoke, alpha)
    stack.callback(revoke, beta)
    if platform.args.browser_sandbox:
        helper_dir = platform.root / "chrome-sandbox"
        helper_dir.mkdir(mode=0o750)
        os.chown(helper_dir, 0, alpha.process_identity["group"])
        helper = helper_dir / "chrome-sandbox"
        shutil.copyfile(platform.args.browser_sandbox, helper)
        os.chown(helper, 0, 0)
        helper.chmod(0o4755)
        stack.callback(helper.unlink, missing_ok=True)
        alpha.env["CHROME_DEVEL_SANDBOX"] = str(helper)
    alpha.start(stack, browser=platform.args.browser_executable, seed_shares=False)
    beta.start(stack, seed_shares=False)
    def ready():
        devices = {row["device_id"]: row for row in platform.app("local-bridge/devices")["devices"]}
        return (devices.get(alpha.id, {}).get("connected") and devices.get(beta.id, {}).get("connected")
                and "browser_cdp" in devices[alpha.id]["capabilities"]
                and "browser_cdp" not in devices[beta.id]["capabilities"])
    wait_for(ready, timeout=20)

    script = r"""
import assert from "node:assert/strict";
import { GuestClient } from "/opt/sandbox-automation/node_modules/@sandbox-platform/client/dist/node-guest.js";
import { chromium } from "/opt/sandbox-browser/playwright/index.mjs";
const [enabled, disabled] = process.argv.slice(2);
const bridge = new GuestClient().localBridge;
await assert.rejects(bridge.connectBrowser(chromium, { device: disabled }), /BRIDGE_CAPABILITY_DISABLED/);
const browser = await bridge.connectBrowser(chromium, { device: enabled });
try {
  const page = await browser.contexts()[0].newPage();
  await page.goto("data:text/html,<title>Authorized device Chrome</title><h1>Browser relay</h1>");
  assert.equal(await page.title(), "Authorized device Chrome");
  await page.goto("chrome://sandbox");
  assert.match(await page.locator("body").innerText(), /Seccomp-BPF sandbox\s+Yes/i);

} finally {
  await browser.close();
}
console.log("Playwright used only the explicitly selected device’s dedicated Chrome");
"""
    test_path = "/tmp/m02-local-browser.mjs"
    platform.guest(execution, ["/bin/sh", "-ec", 'cat > "$1"', "stage", test_path], stdin=script)
    output = platform.guest(execution, ["/opt/sandbox-automation/bin/node", test_path, alpha.id, beta.id])
    assert b"dedicated Chrome" in output, output
    profile = alpha.config / "profiles/default" / f"chrome-{alpha.id}"
    assert profile.is_dir() and (profile / "Default").is_dir(), profile
    assert not (beta.config / "profiles/default" / f"chrome-{beta.id}").exists()
    alpha.ctl("daemon", "settings", "--browser=false")
    wait_for(lambda: all("browser_cdp" not in row.get("capabilities", [])
                         for row in platform.app("local-bridge/devices")["devices"]), timeout=15)
    denied = platform.guest(execution, ["/bin/sh", "-ec",
        'if "$@" 2>&1; then exit 7; fi', "expect-denial", GUEST_CLI, "guest", "local", "browser", alpha.id])
    assert b"BRIDGE_CAPABILITY_DISABLED" in denied, denied
    print(output.decode().strip(), flush=True)


def exercise_claude_clipboard(platform, ca, stack):
    node = create_machine(platform, "m02-clipboard")
    machine = "machines/" + node
    grant = platform.change("guest-grants", "m02-live-clipboard-grant", {
        "source_machine_id": node, "action": ACTION, "scope": "self", "automatic": True,
        "expires_at": due(300), "maximum_uses": 12,
    }, status=200)
    alpha, beta = (Device(platform, ca, label) for label in ("alpha", "beta"))
    # Run an independent X clipboard in the fixture network namespace.
    reader, writer = os.pipe()
    path = platform.root / "xvfb.log"
    with os.fdopen(reader, "r") as display_name, path.open("wb") as log:
        try:
            display = subprocess.Popen([platform.args.xvfb, "-displayfd", str(writer), "-nolisten", "tcp",
                                        "-screen", "0", "640x480x24", "-noreset"],
                                       pass_fds=(writer,), stderr=log)
        finally:
            os.close(writer)
        stack.callback(display.wait, 5)
        stack.callback(display.terminate)
        line = display_name.readline().strip()
    assert line.isdecimal(), path.read_text(errors="replace")
    alpha.env["DISPLAY"] = ":" + line
    alpha.env["PATH"] = str(platform.args.clipboard_xclip.parent) + os.pathsep + SYSTEM_PATH
    selection = subprocess.Popen([platform.args.clipboard_xclip, "-quiet", "-selection", "clipboard",
                                  "-i", "-t", "image/png"], env=alpha.env, stdin=subprocess.PIPE,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    stack.callback(selection.wait, 5)
    stack.callback(selection.terminate)
    selection.stdin.write(claude_image())
    selection.stdin.close()
    wait_for(lambda: subprocess.check_output([platform.args.clipboard_xclip, "-selection", "clipboard",
                                               "-o", "-t", "image/png"], env=alpha.env) == claude_image(),
             timeout=8, retry=(subprocess.CalledProcessError,))
    alpha.start(stack)
    beta.start(stack)
    wait_for(lambda: sum(item["connected"] for item in platform.app("local-bridge/devices")["devices"]) == 2, timeout=12)
    for device in (beta, alpha):
        scopes = json.loads(device.ctl("connect", node, "--", GUEST_CLI, "guest", "local", "devices", "--json"))
        assert scopes["source_device_id"] == device.id, scopes
    run_probe = "exec /usr/bin/python3 -B /opt/m02-clipboard/fixture.py /opt/m02-clipboard/claude --managed"
    output = alpha.ctl("connect", node, "--", "/bin/bash", "-lc", shlex.quote(run_probe))
    assert all(("native " + mode).encode() in output for mode in ("image", "plain", "mixed")), output
    print(output.decode(), end="", flush=True)

    # Beta can run its managed terminal but has no live clipboard; it must
    # not get Alpha's picture. Revoking the machine grant also blocks Alpha.
    fetch = "! xclip -selection clipboard -o -t image/png"
    assert beta.ctl("connect", node, "--", "/bin/bash", "-lc", shlex.quote(fetch)) == b""
    diagnostic = (r'out=$(/usr/local/bin/sandboxctl --json guest local clipboard read --current 2>&1); '
                  r'rc=$?; printf "%s\n" "$out"; exit "$rc"')
    denial = beta.ctl("connect", node, "--", "/bin/bash", "-lc", shlex.quote(diagnostic), code=1)
    assert b"BRIDGE_CAPABILITY_DISABLED" in denial, denial
    platform.app("guest-grants/" + grant["grant_id"], "DELETE", {}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": "m02-live-clipboard-revoke",
        "If-Match": f'"{grant["revision"]}"',
    }, status=200)
    assert alpha.ctl("connect", node, "--", "/bin/bash", "-lc", shlex.quote(fetch)) == b""
    platform.complete(platform.change(machine + "/stop", "m02-clipboard-stop", {}, platform.app(machine)))
    platform.complete(platform.change(machine, "m02-clipboard-delete", {}, platform.app(machine), method="DELETE"))
    assert not platform.app("machines")["items"]
    print("Managed connect used Alpha's live clipboard; unrelated device and revoked grant got no PNG", flush=True)


def exercise_live_cli(platform, ca):
    reboot = platform.args.scenario == "cli-reboot"
    checkpoint = platform.args.scenario == "cli-checkpoint"
    stopped_resize = platform.args.scenario == "cli-stopped-resize"
    creation_volumes = platform.args.scenario == "cli-create-volumes"
    fork_states = platform.args.scenario == "cli-fork-states"
    with ExitStack() as resources:
        token = platform.change("tokens", "m02-cli-live-manage", {
            "label": "M02 temporary CLI manage", "scope": {"access": "manage"},
            "expires_at": due(1800 if reboot or checkpoint or fork_states else 900),
        }, status=200)
        resources.callback(platform.app, "tokens/" + token["token_id"], "DELETE", {}, {
            "If-Control-Epoch": platform.epoch, "Idempotency-Key": "m02-live-revoke",
            "If-Match": f'"{token["revision"]}"',
        })
        if reboot:
            sdk = Path(__file__).resolve().parents[2] / "sdk/python"
            sys.path[:0] = [str(sdk), str(platform.args.python_deps)]
        for client in ("cli", "python", "typescript") if reboot else (None,):
            root = platform.root / ("cli-live" if client is None else "reboot-" + client)
            root.mkdir(mode=0o700)
            args = argparse.Namespace(url=platform.origin, sandboxctl=platform.args.sandboxctl,
                                      ca_file=ca, template="t_system", size="1c1g",
                                      token_env="SANDBOX_TOKEN", owner_password_env=None, denied_token_env=None,
                                      reboot_client=client, node=platform.args.node)
            fixture = LiveCLI(args, root, token=token["token"])
            with ExitStack() as machine:
                if creation_volumes:
                    exercise_create_volumes(fixture, platform, machine)
                    continue
                machine.callback(fixture.cleanup)
                if reboot:
                    machine_reboot(fixture)
                elif checkpoint:
                    machine_checkpoints(fixture)
                elif stopped_resize:
                    stopped_machine_resize(fixture)
                elif fork_states:
                    exercise_fork_states(fixture, platform)
                else:
                    owner = fixture.api.browser_session(platform.cookie, platform.csrf)
                    local_bridge(fixture, owner)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image", "sandboxctl"):
        parser.add_argument("--" + name, type=lambda path: Path(path).resolve(strict=True), required=True)
    parser.add_argument("--probe", type=lambda path: Path(path).resolve(strict=True), help="Guest relay probe for the full scenario")
    parser.add_argument("--scenario", choices=("full", "cli-live", "claude-clipboard", "device-browser", "cli-reboot", "cli-checkpoint", "cli-stopped-resize", "cli-create-volumes", "cli-fork-states"), default="full",
                        help="Select an isolated Guest, device, or lifecycle check")
    parser.add_argument("--fork-power", choices=FORK_POWERS,
                        help="Limit cli-fork-states to one source state. Defaults to all source states.")
    parser.add_argument("--node", type=lambda path: Path(path).resolve(strict=True), help="Offline Node binary for cli-reboot")
    parser.add_argument("--python-deps", type=lambda path: Path(path).resolve(strict=True), help="Offline Python dependency directory for cli-reboot")
    for tool in ("claude-native", "clipboard-xclip", "xvfb"):
        parser.add_argument("--" + tool, type=lambda path: Path(path).resolve(strict=True))
    parser.add_argument("--browser-executable", type=lambda path: Path(path).resolve(strict=True),
                        help="Offline Chrome/Chromium executable for the authorized local device")
    parser.add_argument("--browser-sandbox", type=lambda path: Path(path).resolve(strict=True),
                        help="Matching Chromium SUID sandbox helper for the isolated device-browser fixture")
    parser.add_argument("--work-dir", type=Path,
                        help="Defaults to /var/tmp on ext4 for lifecycle checks, /dev/shm for device checks")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.scenario == "full" and args.probe is None:
        parser.error("--probe is required for the full scenario")
    if args.scenario == "claude-clipboard" and not (args.claude_native and args.clipboard_xclip and args.xvfb):
        parser.error("--claude-native, --clipboard-xclip and --xvfb are required for claude-clipboard")
    if args.scenario == "cli-reboot" and (args.node is None or args.python_deps is None):
        parser.error("cli-reboot requires --node and --python-deps")
    if args.scenario == "device-browser" and not args.browser_executable:
        parser.error("--browser-executable is required for device-browser")
    if args.fork_power and args.scenario != "cli-fork-states":
        parser.error("--fork-power requires --scenario cli-fork-states")
    use_ext4 = args.scenario in EXT4_SCENARIOS
    if args.work_dir is None:
        args.work_dir = Path("/var/tmp" if use_ext4 else "/dev/shm")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create isolated mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable,
                        "-B", __file__, *sys.argv[1:], "--isolated"], check=True, env={"PATH": SYSTEM_PATH})
        return
    with tempfile.TemporaryDirectory(prefix="m02-", dir=args.work_dir) as tmp, ExitStack() as stack:
        root = Path(tmp)
        if use_ext4:
            ext4_mount_evidence(root)
        root.chmod(0o755)
        home = root / "home"
        home.mkdir(mode=0o700)
        os.environ.clear()
        os.environ.update(PATH=SYSTEM_PATH, HOME=str(home), XDG_CONFIG_HOME=str(home), XDG_CACHE_HOME=str(home),
                          TMPDIR=str(home))
        if args.scenario != "full":
            unit = f"smolvmcli{os.getpid()}_{secrets.token_hex(4)}.slice"
            subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                            "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                            unit, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                           check=True, stdout=subprocess.DEVNULL)
            stack.callback(subprocess.run, ["systemctl", "stop", unit], check=True)
            os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        if args.scenario in ("full", "claude-clipboard", "device-browser"):
            image = root / "system.ext4"
            subprocess.run(["cp", "--reflink=auto", "--sparse=always", args.system_image, image], check=True)
            if args.scenario == "claude-clipboard":
                with image.open("r+b") as disk:
                    disk.truncate(image.stat().st_size + args.claude_native.stat().st_size + (128 << 20))
                subprocess.run(["resize2fs", image], check=True)
            batch = root / "guest-cli.debugfs"
            commands = [f"rm {GUEST_CLI}", f"write {args.sandboxctl} {GUEST_CLI}", f"set_inode_field {GUEST_CLI} mode 0100755"]
            if args.scenario == "claude-clipboard":
                identity = Path(__file__).resolve().parents[2] / "guest/templates/guest-identity/clipboard"
                guest_tools = "/usr/local/share/sandbox-platform/agent-tools"
                commands.extend([f"mkdir {guest_tools}", f"mkdir {guest_tools}/clipboard", "mkdir /opt/m02-clipboard"])
                for source, target, mode in (
                    (args.claude_native, "/opt/m02-clipboard/claude", "0755"),
                    (Path(__file__).with_name("m02_claude_clipboard.py").resolve(), "/opt/m02-clipboard/fixture.py", "0644"),
                    (identity / "profile.sh", "/etc/profile.d/51-sandbox-agent-clipboard.sh", "0644"),
                    (identity / "xclip", f"{guest_tools}/clipboard/xclip", "0755"),
                ):
                    commands.extend([f'write "{source}" {target}', f"set_inode_field {target} mode 010{mode}"])
            batch.write_text("\n".join(commands) + "\n")
            subprocess.run(["debugfs", "-w", "-f", batch, image], check=True, stdout=subprocess.DEVNULL)
            args.system_image = image
        keys, tls, gateway = tls_setup(root)
        networks = (FORK_NETWORK,) if args.scenario == "cli-fork-states" else ()
        platform = Platform(args, root, stack, networks, state_tmpfs=not use_ext4, use_installation=True, managed_ssh=True,
                            tls=tls, gateway=gateway, default_network=FORK_NETWORK["network_id"] if networks else None)
        try:
            platform.start()
            if use_ext4:
                print("Fixture state mounts", ext4_mount_evidence(root / "platform"),
                      ext4_mount_evidence(root / "catalog"), flush=True)
            if args.scenario == "claude-clipboard":
                exercise_claude_clipboard(platform, keys / "ca.pem", stack)
            elif args.scenario == "device-browser":
                exercise_device_browser(platform, keys / "ca.pem", stack)
            elif args.scenario != "full":
                exercise_live_cli(platform, keys / "ca.pem")
            else:
                exercise(platform, keys / "ca.pem", stack)
            print(args.scenario, "KVM passed with bundle", platform.bundle_id, flush=True)
        except BaseException:
            for log in ("platform.log", "worker.log", "serve.log", "alpha/daemon.log", "beta/daemon.log"):
                if (file := root / log).exists():
                    print(log, file.read_text(errors="replace")[-3500:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
