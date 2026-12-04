#!/usr/bin/env python3
"""Create real fixed versions for the Mac menu, then replay the recorded command."""

import argparse
import base64
from contextlib import ExitStack
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile

from authorized_services_kvm import machine
from boxd_plan_cli_live import Fixture
from managed_system_vsock import Platform, wait_for


MARKER = "/var/lib/snapshot-menu-acceptance"
SNAPSHOT_NAME = "snapshot-menu-fixture"
FIXTURE_ORIGIN = "https://snapshot-menu.invalid"


def menu_snapshot(item):
    # Only send the fields the macOS picker needs. The VM metadata, source
    # machine, Platform address and temporary credentials stay in Linux.
    result = {key: item[key] for key in ("snapshot_id", "snapshot_version", "label", "created_at",
                                       "state", "capture_mode", "task_content", "residency")}
    version = result["snapshot_version"]
    result["snapshot_version"] = {key: version[key] for key in ("name", "current")}
    resources = item["capture_summary"]["configuration"]["spec"]["resources"]
    result["capture_summary"] = {"configuration": {"spec": {"resources": {
        key: resources[key] for key in ("cpu_count", "memory_mib", "storage_gib") if key in resources
    }}}}
    assert result["state"] == "ready" and result["capture_mode"] == "vm", result
    assert resources["cpu_count"] == 1 and resources["memory_mib"] == 512, resources
    return result


def replay_arguments(receipt, fixture_id, chosen):
    assert receipt["fixture_id"] == fixture_id, "receipt is for another isolated Platform run"
    argv = receipt["argv"]
    assert isinstance(argv, list) and len(argv) == 14, argv
    assert argv[:3] == ["--profile", "fixture", "--config-dir"] and str(argv[3]).startswith("/"), argv
    assert argv[4:6] == ["--url", FIXTURE_ORIGIN], argv
    assert argv[6:-1] == ["--json", "--strict-result", "machines", "create", "--from-snapshot", chosen, "--"], argv
    assert isinstance(argv[-1], str) and re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", argv[-1]), argv
    return argv[6:]


def save_capture(platform, source, version, secret):
    source_path = f"machines/{source}"
    _, ref = platform.context(source)
    platform.guest(ref, ["/bin/sh", "-ec", 'umask 022; base64 -d > "$1"; sync "$1"', "snapshot", MARKER],
                   stdin=base64.b64encode(secret).decode("ascii"))
    receipt = platform.complete(platform.change(source_path + "/snapshots", f"save-{version}",
                                {"name": SNAPSHOT_NAME, "purpose": "clone", "capture_mode": "vm"},
                                platform.app(source_path)))
    return receipt["result"]["snapshot_id"]


def reclaim_menu_snapshots(platform, recorded):
    if not recorded:
        return
    path = f"snapshot-names/{SNAPSHOT_NAME}"
    view = platform.app(path + "/versions")
    current = view["current_snapshot_id"]
    # The current VM version stays pinned by its alias until the private
    # Worker and state tree are disposed.
    for label, snapshot in recorded.items():
        if snapshot == current:
            continue
        snapshot_path = f"snapshots/{snapshot}"
        item = platform.app(snapshot_path)
        headers = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "delete-" + label,
                   "If-Match": f'"{item["revision"]}"'}
        platform.complete(platform.app(snapshot_path, "DELETE", {}, headers, status=202))
    final = platform.app(path + "/versions")
    assert [item["snapshot_id"] for item in final["items"]] == [current], final
    print(json.dumps({"menu_snapshots_deleted": sorted(set(recorded.values()) - {current}),
                      "temporary_current": current}), flush=True)


def exercise(platform, args, stack):
    token = platform.change("tokens", "snapshot-menu-user", {
        "label": "Isolated snapshot menu acceptance", "scope": {"access": "manage"},
    }, status=200)
    revoke = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "snapshot-menu-revoke",
              "If-Match": f'"{token["revision"]}"'}
    stack.callback(platform.app, f'tokens/{token["token_id"]}', "DELETE", {}, revoke)
    cli_args = argparse.Namespace(url=platform.origin, sandboxctl=args.sandboxctl, ca_file=None,
                                  token_env="SANDBOX_TOKEN", owner_password_env=None, denied_token_env=None)
    home = platform.root / "home"
    home.mkdir(mode=0o700)
    client = Fixture(cli_args, home, token=token["token"])
    root_name = "snapshot-menu-source"
    source, _, _ = machine(platform, root_name, light=True)
    old_bytes = b"historical\x00" + secrets.token_bytes(20)
    current_bytes = b"current\x00" + secrets.token_bytes(20)
    fixture_id = secrets.token_hex(16)

    captures = {}
    with ExitStack() as snapshots:
        snapshots.callback(reclaim_menu_snapshots, platform, captures)
        with ExitStack() as machines:
            client.machines[root_name] = source
            machines.callback(client.cleanup)
            chosen = captures["historical"] = save_capture(platform, source, "historical", old_bytes)
            current = captures["current"] = save_capture(platform, source, "current", current_bytes)
            versions = platform.app(f"snapshot-names/{SNAPSHOT_NAME}/versions")
            assert versions["current_snapshot_id"] == current and current != chosen, versions
            inventory = platform.app("snapshots")["items"]
            items = [menu_snapshot(item) for item in inventory if item["snapshot_id"] in (chosen, current)]
            assert len(items) == 2 and {item["snapshot_id"]: item["snapshot_version"]["current"] for item in items} == {
                chosen: False, current: True,
            }, items

            exported = {"fixture_id": fixture_id, "chosen_snapshot_id": chosen, "items": items}
            output = args.bridge / "versions.json"
            with (args.bridge / ".versions.json.tmp").open("x") as out:
                json.dump(exported, out)
            (args.bridge / ".versions.json.tmp").replace(output)
            print(json.dumps({"export": str(output), "historical_snapshot": chosen, "current_snapshot": current,
                              "receipt": str(args.bridge / "menu-command.json")}), flush=True)
            client.cleanup_machine(root_name, source)
            del client.machines[root_name]

            receipt_path = args.bridge / "menu-command.json"
            wait_for(receipt_path.is_file, timeout=args.wait_seconds)
            replay = replay_arguments(json.loads(receipt_path.read_text()), fixture_id, chosen)
            name = replay[-1]
            assert client.find(name) is None, "menu picked an existing fixture machine name"
            client.machines[name] = None
            created = client.cli(*replay)
            target = client.record_machine(name, created.stdout)
            view = platform.app(f"machines/{target}/wait?until=exec", timeout=120)
            assert view["binding"]["execution_epoch"] == 1 and view["power_state"] == "running", view
            witness = client.exec(target, "cat", MARKER).stdout
            resources = next(item for item in items if item["snapshot_id"] == chosen)
            for key, value in resources["capture_summary"]["configuration"]["spec"]["resources"].items():
                assert view["resources"][key] == value, (key, value, view["resources"])
            assert witness == old_bytes and witness != current_bytes, hashlib.sha256(witness).hexdigest()
            print(json.dumps({"replayed": replay, "machine": target, "first_exec": "cat",
                              "marker_sha256": hashlib.sha256(witness).hexdigest()}), flush=True)



def own_mount_id(target):
    result = subprocess.run(["findmnt", "--first-only", "--noheadings", "--output", "ID", "--mountpoint", target],
                            capture_output=True, text=True)
    if result.returncode == 1 and not result.stderr:
        return None
    result.check_returncode()
    return result.stdout.strip()


def unmount_fixture(target, original):
    if own_mount_id(target) != original:
        subprocess.run(["umount", target], check=True)
    assert own_mount_id(target) == original, target


def stop_slice(name):
    subprocess.run(["systemctl", "stop", name], check=True)
    result = subprocess.run(["systemctl", "is-active", "--quiet", name], check=False)
    assert result.returncode in (3, 4), (name, result.returncode)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("bundle", "system-image", "platformd", "sandboxctl", "bridge"):
        parser.add_argument("--" + flag, type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--wait-seconds", type=int, default=900)
    args = parser.parse_args()
    if not args.bridge.is_dir() or any(args.bridge.iterdir()) or args.bridge.stat().st_mode & 0o077:
        parser.error("--bridge must be an empty private (0700) directory for the two fixtures")
    if args.wait_seconds < 1:
        parser.error("--wait-seconds must be positive")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("Linux KVM and root are required")
    for namespace in ("mnt", "net"):
        if os.readlink(f"/proc/self/ns/{namespace}") == os.readlink(f"/proc/1/ns/{namespace}"):
            parser.error("requires private mount and network namespaces")

    with tempfile.TemporaryDirectory(prefix="sdk-menu-", dir=args.work_dir) as directory, ExitStack() as stack:
        root = Path(directory)
        root.chmod(0o755)
        slice_name = f"smolvmsdkmenu{os.getpid()}_{secrets.token_hex(4)}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        slice_name, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        stack.callback(stop_slice, slice_name)
        for target in ("/var/lib", "/run/smolvm-custom"):
            stack.callback(unmount_fixture, target, own_mount_id(target))
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = slice_name
        platform = Platform(args, root, stack)
        try:
            platform.start()
            exercise(platform, args, stack)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                if (root / name).is_file():
                    print(name, (root / name).read_text(errors="replace")[-1600:], file=sys.stderr)
            raise
    assert not root.exists(), "isolated Worker state still exists"
    print("Fixture machines, historical snapshot, and private state (including current snapshot) reclaimed.", flush=True)


if __name__ == "__main__":
    main()
