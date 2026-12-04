#!/usr/bin/env python3
"""Exercise the Guest delete-self CLI and management receipt across a real KVM stop."""

import argparse
import base64
from contextlib import ExitStack, closing
from datetime import datetime, timedelta, timezone
import gzip
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

from guest_automatic_identity_kvm import guest_request
from managed_system_vsock import Platform, request, wait_for


GUEST_CLI = "/tmp/m01-fixture-sandboxctl"
SELF_DELETE = "guest/self-delete"
DEVICE_AUTH = "auth/device-authorizations"


def create_machine(platform, name):
    return platform.complete(platform.change("machines", name, {
        "name": name, "template_id": "t_system", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 1, "memory_mib": 768},
    }))["machine_id"]


def device_login(platform, label):
    proof = base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("=")
    started, _ = request(platform.api_connection(), "POST", "/v1/" + DEVICE_AUTH, {
        "label": label, "platform": "linux/amd64", "client_version": "m01-kvm",
        "exchange_challenge": hashlib.sha256(proof.encode()).hexdigest(),
    }, status=201)
    authorization = f"{DEVICE_AUTH}/{started['authorization_id']}"
    platform.change(authorization + "/decision", "approve-" + label, {
        "user_code": started["user_code"], "decision": "approved",
    }, status=200)
    exchanged, _ = request(platform.api_connection(), "POST", f"/v1/{authorization}/exchange",
                           {"exchange_proof": proof})
    return exchanged["device"]["device_id"], exchanged["credential"]


def management_cli(platform, credential, *args):
    env = {k: v for k, v in os.environ.items() if not k.startswith("SANDBOX")}
    env["SANDBOX_TOKEN"] = credential
    result = subprocess.run([
        platform.args.sandboxctl, "--url", platform.origin, "--json",
        "--config-dir", platform.root / "cli-config", *args,
    ], env=env, capture_output=True, timeout=20)
    assert result.returncode == 0, result.stderr.decode(errors="replace").replace(credential, "<redacted>")
    return json.loads(result.stdout)


def account_and_keys(platform, neighbor_execution):
    device, credential = device_login(platform, "m01-device")
    other_device, other_credential = device_login(platform, "m01-other-device")
    account = management_cli(platform, credential, "account", "get")
    browser = platform.app("account")
    assert account["username"] == "owner" and account["device_id"] == device, account
    assert account["principal_id"] == browser["principal_id"] and account["installation_id"] == browser["installation_id"]
    assert account["can_link_ssh_key"] is True and browser["can_link_ssh_key"] is False
    config = management_cli(platform, credential, "account", "config")
    assert config["default_template_id"] is None and config["default_zone"] is None and config["requires_template"] is True
    template, = config["templates"]
    assert template["template_id"] == "t_system" and template["boot_mode"] == "system", config
    assert config["placement"]["default_system_mode"] == "explicit_runtime", config
    assert platform.serve_id in config["placement"]["local_runtime_ids"], config

    def new_key(name):
        private = platform.root / name
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", private],
                       check=True, timeout=10)
        return private.with_suffix(".pub")

    first, second = new_key("device-key-one"), new_key("device-key-two")
    linked = management_cli(platform, credential, "account", "link-ssh-key", first)
    replay = management_cli(platform, credential, "account", "link-ssh-key", first)
    independent = management_cli(platform, other_credential, "account", "link-ssh-key", first)
    assert linked["id"] == replay["id"] and linked["revision"] == replay["revision"]
    assert linked["device_id"] == device and independent["device_id"] == other_device
    assert linked["id"] != independent["id"]
    replacement = management_cli(platform, credential, "account", "link-ssh-key", second)
    assert replacement["id"] != linked["id"]
    assert management_cli(platform, credential, "account", "ssh-key")["id"] == replacement["id"]
    assert management_cli(platform, other_credential, "account", "ssh-key")["id"] == independent["id"]

    keys = {b" ".join(key.read_bytes().split()[:2]) for key in (first, second)}

    def installed():
        authorized = platform.guest(neighbor_execution, ["cat", "/etc/ssh/sandbox-managed/authorized_keys"])
        return keys.issubset({b" ".join(line.split()[:2]) for line in authorized.splitlines()})

    wait_for(installed, timeout=20, retry=(OSError, RuntimeError))
    ssh = r"""umask 077
directory=$(mktemp -d /tmp/m01-ssh.XXXXXXXX)
trap 'rm -r -- "$directory"' EXIT
cat > "$directory/id"
printf '[127.0.0.1]:2222 %s\n' "$(ssh-keygen -y -f /etc/ssh/sandbox-managed/host_ed25519_key)" > "$directory/known"
ssh -F /dev/null -p 2222 -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
    -o "UserKnownHostsFile=$directory/known" -i "$directory/id" root@127.0.0.1 id -u
"""
    for path in (first.with_suffix(""), second.with_suffix("")):
        assert platform.guest(neighbor_execution, ["/bin/sh", "-ec", ssh], path.read_text()) == b"0\n"
    print("Personal account, actual System template and runtime, repeat and replace per device, stock OpenSSH",
          flush=True)
    return credential


def exercise(platform):
    name = "m01-self-delete"
    victim = create_machine(platform, name)
    neighbor = create_machine(platform, "m01-neighbor")
    _, neighbor_execution = platform.context(neighbor)
    if platform.args.check_account_ssh:
        credential = account_and_keys(platform, neighbor_execution)
    else:
        _, credential = device_login(platform, "m01-self-delete-client")
    epoch = platform.epoch
    key = "confirmed-self-delete"
    victim_path = "machines/" + victim
    receipt_path = victim_path + "/guest-self-delete-operation"
    relay_request_path = "/v1/" + SELF_DELETE
    headers = {"If-Control-Epoch": epoch, "Idempotency-Key": key}
    _, execution = platform.context(victim)

    def probe_for(ref):
        wait_for((platform.relay_dir / (ref["incarnation_id"] + ".sock")).is_socket, timeout=20)
        wait_for(lambda: platform.guest(ref, ["cat", "/proc/1/comm"]) == b"systemd\n",
                 timeout=25, retry=(OSError, RuntimeError))
        return wait_for(lambda: platform.place_probe(ref, platform.args.probe),
                        timeout=15, retry=(OSError, RuntimeError))

    probe = probe_for(execution)

    def mint(expected):
        status, response = guest_request(platform, execution, probe, "POST", "guest/credential",
                                         body={"action": "machine.delete", "target_machine_id": victim})
        assert status == expected, status
        if status == 200:
            return json.loads(response)["token"]

    mint(403)
    expiry = (datetime.now(timezone.utc) + timedelta(minutes=15)).isoformat()
    platform.change("guest-grants", "m01-self-delete-policy", {
        "source_machine_id": victim, "action": "machine.delete", "automatic": True,
        "scope": "self", "expires_at": expiry, "maximum_uses": 3, "maximum_concurrent": 1,
    }, status=200)
    stale = mint(200)

    stop_ready = platform.wait_capability(victim_path, "lifecycle.stop")
    assert stop_ready["capabilities"]["lifecycle.stop"]["supported"], stop_ready
    platform.complete(platform.change(victim_path + "/stop", "fixture-stop", {}, stop_ready))
    platform.complete(platform.change(victim_path + "/start", "fixture-start", {}, platform.app(victim_path)))
    _, fresh = platform.context(victim)
    assert fresh["execution_epoch"] > execution["execution_epoch"]
    execution, probe = fresh, probe_for(fresh)
    active = mint(200)
    ready_for_self_delete = platform.wait_capability(victim_path, "lifecycle.stop")
    assert ready_for_self_delete["capabilities"]["lifecycle.stop"]["supported"], ready_for_self_delete

    def guest_delete(body, token=active, request_headers=headers):
        return guest_request(platform, execution, probe, "POST", SELF_DELETE, token=token,
                             body=body, headers=request_headers)[0]

    assert guest_delete({"confirm": name}, token=stale) == 401
    assert guest_delete({"confirm": "m01-neighbor"}) == 400
    assert guest_delete({"confirm": name, "machine_id": neighbor}) == 400
    assert guest_delete({"confirm": name},
                        request_headers={**headers, "X-Guest-Target-Machine": neighbor}) == 400
    with closing(platform.api_connection()) as public:
        public.request("POST", relay_request_path, body='{"confirm":true}',
                       headers={**headers, "Authorization": "Bearer " + credential,
                                "Content-Type": "application/json"})
        assert public.getresponse().status == 404
    platform.app(receipt_path, headers=headers, status=404)
    assert platform.app(victim_path)["power_state"] == "running"
    print("No policy, stale execution, missing confirmation, alternate body/header targets and public submission denied",
          flush=True)

    db_path = platform.root / "platform" / "platform.db"
    wait_for(lambda: not platform.app(victim_path).get("operation_id"), timeout=25)
    # Exercise the same candidate CLI inside the Guest and in management.
    compressed = gzip.compress(platform.args.sandboxctl.read_bytes(), compresslevel=1)
    platform.guest(execution, ["/bin/sh", "-ec", 'umask 077; : > "$1.gz"', "prepare", GUEST_CLI])
    for offset in range(0, len(compressed), 32768):
        data = base64.b64encode(compressed[offset:offset + 32768]).decode()
        platform.guest(execution, ["/bin/sh", "-ec", 'base64 -d >> "$1.gz"', "append", GUEST_CLI], data)
    platform.guest(execution, ["/bin/sh", "-ec", 'gzip -d "$1.gz"; chmod 700 "$1"', "install", GUEST_CLI])
    # Hold the normal retirement-dispatch transaction after the durable stop checkpoint.
    # This barrier only affects the disposable SQLite fixture.
    with closing(sqlite3.connect(db_path)) as db, db:
        db.execute("""CREATE TRIGGER kvm_hold_guest_retirement BEFORE UPDATE ON operations
            WHEN OLD.stage='guest_self_stopped' AND NEW.stage='worker_retirement'
            BEGIN SELECT RAISE(ABORT, 'KVM fixture holding retirement'); END""")

    def before_retirement():
        try:
            row = platform.app(receipt_path, headers=headers)
        except RuntimeError as err:
            if err.args and isinstance(err.args[0], tuple) and err.args[0][1] == 404:
                return None
            raise
        assert row["state"] in {"queued", "dispatching", "observing"}, row
        return row if row["stage"] == "guest_self_stopped" else None

    accepted = json.loads(platform.guest(execution, [
        GUEST_CLI, "guest", "delete-self", name, "--yes", "--json",
        "--control-epoch", epoch, "--idempotency-key", key,
    ]))
    assert accepted["machine_id"] == victim and accepted["kind"] == "delete", accepted
    assert accepted["state"] == "queued" and accepted["stage"] == "guest_receipt_pending", accepted
    checkpoint = wait_for(before_retirement, timeout=35)
    original = checkpoint["operation_id"]
    assert original == accepted["operation_id"]
    assert checkpoint["machine_id"] == victim and checkpoint["kind"] == "delete"
    assert checkpoint["effect"] == "partial" and checkpoint["source_disposition"] == "EXITED", checkpoint
    assert platform.app(victim_path)["power_state"] == "stopped"

    stop = platform.native("/operations/" + original + "-stop")
    assert stop["phase"] == "COMPLETED" and stop["kind"] == "stop", stop
    assert stop["expected_execution_epoch"] == execution["execution_epoch"], stop
    print(f"Guest transport ended after Worker stop {stop['operation_id']}; original {original} observed partial",
          flush=True)

    platform.platform.kill()
    platform.platform.wait(timeout=10)
    with closing(sqlite3.connect(db_path)) as db, db:
        db.execute("DROP TRIGGER kvm_hold_guest_retirement")
    platform.platform = platform.spawn(platform.platform_command, "platform.log")
    wait_for(lambda: platform.app("control"), timeout=15)

    terminal = platform.complete({"operation_id": original})
    recovered = management_cli(platform, credential, "operations", "guest-self-delete", victim,
                               "--control-epoch", epoch, "--idempotency-key", key)
    assert terminal["operation_id"] == recovered["operation_id"] == original
    assert terminal["state"] == recovered["state"] == "succeeded"
    assert terminal["effect"] == recovered["effect"] == "applied"
    assert platform.app(victim_path)["deleted_at"]
    assert platform.app("machines/" + neighbor)["power_state"] == "running"
    assert platform.guest(neighbor_execution, ["id", "-u"]) == b"0\n"
    retirement = platform.native("/operations/" + original)
    assert retirement["kind"] == "retire_instance" and retirement["phase"] == "COMPLETED", retirement
    with closing(sqlite3.connect(db_path)) as db:
        ids = db.execute("SELECT id FROM operations WHERE machine_id=? AND kind='delete'", (victim,)).fetchall()
        assert ids == [(original,)], ids
        intents = db.execute("SELECT operation_id FROM idempotency WHERE key=? AND scope=?",
                             (key, "POST " + relay_request_path)).fetchall()
        assert intents == [(original,)], intents
    print(f"Reopened Platform retired only {victim} under {original}; verified owner lookup and surviving Guest",
          platform.bundle_id, flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image", "probe", "sandboxctl"):
        parser.add_argument("--" + name, type=lambda path: Path(path).resolve(strict=True), required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--check-account-ssh", action="store_true", help="also exercise the managed SSH key fixture")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create isolated mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable,
                        "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="m01-self-delete-", dir=args.work_dir) as tmp, ExitStack() as stack:
        root = Path(tmp)
        root.chmod(0o755)
        unit = f"smolvmguestdelete{os.getpid()}_{os.urandom(4).hex()}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        unit, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        stack.callback(subprocess.run, ["systemctl", "stop", unit], check=False)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        platform = Platform(args, root, stack, use_installation=True, managed_ssh=args.check_account_ssh)
        try:
            platform.start()
            exercise(platform)
        except BaseException:
            for name in ("platform.log", "serve.log", "worker.log"):
                if (log := root / name).exists():
                    print(name, log.read_text(errors="replace")[-3000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
