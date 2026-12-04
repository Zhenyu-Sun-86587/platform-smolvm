#!/usr/bin/env python3
"""Restore a fixed historical VM snapshot with the public CLI and read its marker."""

import argparse
import base64
from contextlib import ExitStack, closing
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import subprocess
import sys
import tempfile

from authorized_services_kvm import machine
from boxd_plan_cli_live import Fixture
from managed_system_vsock import Platform, worker


MARKER = "/var/lib/fixed-snapshot-acceptance"
SNAPSHOT_NAME = "fixed-snapshot-fixture"


def launch_diagnostics(platform, operation_id):
    report = {"operation_id": operation_id, "launch": None}
    try:
        report["image_file_bytes"] = platform.args.system_image.stat().st_size
    except OSError as error:
        report["image_stat_error"] = str(error)
    try:
        report["worker_receipt"] = worker(platform.worker, "QueryOperation", route_id="deep",
                                          bundle_digest=platform.bundle_id, operation_id=operation_id)
    except (OSError, ValueError, RuntimeError) as error:
        report["worker_receipt_error"] = str(error)

    catalog = platform.root / "catalog/catalog.sqlite"
    try:
        with closing(sqlite3.connect(catalog.as_uri() + "?mode=ro", uri=True, timeout=2)) as db:
            db.row_factory = sqlite3.Row
            report["imported_root"] = [dict(row) for row in db.execute(
                """SELECT resource_id, json_extract(spec_json, '$.capacity_bytes') AS capacity_bytes
                     FROM managed_blocks WHERE resource_id='fixture-system-root'""")]
            launch = db.execute(
                """SELECT l.incarnation_id, l.claim_pid, l.disks_attached, l.vcpus, l.memory_mib,
                          json_extract(l.spec_json, '$.boot_profile') AS boot_profile,
                          json_extract(l.spec_json, '$.memory_fork_profile') AS memory_fork_profile,
                          l.devices_json, b.storage_bytes, b.state AS budget_state
                     FROM managed_launches l LEFT JOIN managed_budget_holds b USING(operation_id)
                    WHERE l.operation_id=?""", (operation_id,)).fetchone()
            if launch is not None:
                report["launch"] = dict(launch)
                report["launch"]["devices"] = json.loads(report["launch"].pop("devices_json"))
                incarnation = launch["incarnation_id"]
                if re.fullmatch(r"vmm-[0-9a-f]{32}", incarnation):
                    log = platform.root / "state/managed" / (incarnation + ".log")
                    if log.is_file():
                        with log.open("rb") as stream:
                            stream.seek(max(0, log.stat().st_size - 8192))
                            report["vmm_log_tail"] = stream.read(8192).decode(errors="replace")
                    else:
                        report["vmm_log_missing"] = log.name
    except (OSError, ValueError, sqlite3.Error) as error:
        report["catalog_error"] = str(error)
    print("Fixed snapshot source launch diagnostic " + json.dumps(report), file=sys.stderr, flush=True)


class FixedSnapshotPlatform(Platform):
    def complete(self, accepted, *, timeout=175):
        try:
            return super().complete(accepted, timeout=timeout)
        except (OSError, RuntimeError):
            if accepted.get("kind") == "create":
                launch_diagnostics(self, accepted["operation_id"])
            raise


def save_capture(platform, source, version, secret):
    source_path = f"machines/{source}"
    _, ref = platform.context(source)
    platform.guest(ref, ["/bin/sh", "-ec", 'umask 022; base64 -d > "$1"; sync "$1"', "snapshot", MARKER],
                   stdin=base64.b64encode(secret).decode("ascii"))
    receipt = platform.complete(platform.change(source_path + "/snapshots", f"save-{version}",
                                {"name": SNAPSHOT_NAME, "purpose": "clone", "capture_mode": "vm"},
                                platform.app(source_path)))
    return receipt["result"]["snapshot_id"]


def reclaim_snapshots(platform, recorded):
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
    print(json.dumps({"snapshots_deleted": sorted(set(recorded.values()) - {current}),
                      "temporary_current": current}), flush=True)


def exercise(platform, args, stack):
    token = platform.change("tokens", "fixed-snapshot-user", {
        "label": "Isolated fixed snapshot acceptance", "scope": {"access": "manage"},
    }, status=200)
    revoke = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "fixed-snapshot-revoke",
              "If-Match": f'"{token["revision"]}"'}
    stack.callback(platform.app, f'tokens/{token["token_id"]}', "DELETE", {}, revoke)
    cli_args = argparse.Namespace(url=platform.origin, sandboxctl=args.sandboxctl, ca_file=None,
                                  token_env="SANDBOX_TOKEN", owner_password_env=None, denied_token_env=None)
    home = platform.root / "home"
    home.mkdir(mode=0o700)
    client = Fixture(cli_args, home, token=token["token"])
    root_name = "fixed-snapshot-source"
    source, _, _ = machine(platform, root_name, light=True)
    old_bytes = b"historical\x00" + secrets.token_bytes(20)
    current_bytes = b"current\x00" + secrets.token_bytes(20)

    captures = {}
    with ExitStack() as snapshots:
        snapshots.callback(reclaim_snapshots, platform, captures)
        with ExitStack() as machines:
            client.machines[root_name] = source
            machines.callback(client.cleanup)
            chosen = captures["historical"] = save_capture(platform, source, "historical", old_bytes)
            current = captures["current"] = save_capture(platform, source, "current", current_bytes)
            versions = platform.app(f"snapshot-names/{SNAPSHOT_NAME}/versions")
            assert versions["current_snapshot_id"] == current and current != chosen, versions
            assert {item["snapshot_id"]: item["snapshot_version"]["current"] for item in versions["items"]} == {
                chosen: False, current: True,
            }, versions
            client.cleanup_machine(root_name, source)
            del client.machines[root_name]

            name = client.machine_name("fixed-restore")
            created = client.cli("--json", "--strict-result", "machines", "create", "--from-snapshot", chosen, "--", name)
            target = client.record_machine(name, created.stdout)
            view = platform.app(f"machines/{target}/wait?until=exec", timeout=120)
            assert view["binding"]["execution_epoch"] == 1 and view["power_state"] == "running", view
            witness = client.exec(target, "cat", MARKER).stdout
            assert witness == old_bytes and witness != current_bytes, hashlib.sha256(witness).hexdigest()
            print(json.dumps({"restored_snapshot": chosen, "current_snapshot": current, "machine": target,
                              "first_exec": "cat", "marker_sha256": hashlib.sha256(witness).hexdigest()}), flush=True)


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
    for flag in ("bundle", "system-image", "platformd", "sandboxctl"):
        parser.add_argument("--" + flag, type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("Linux KVM and root are required")
    for namespace in ("mnt", "net"):
        if os.readlink(f"/proc/self/ns/{namespace}") == os.readlink(f"/proc/1/ns/{namespace}"):
            parser.error("requires private mount and network namespaces")

    with tempfile.TemporaryDirectory(prefix="sdk-fixed-snapshot-", dir=args.work_dir) as directory, ExitStack() as stack:
        root = Path(directory)
        root.chmod(0o755)
        slice_name = f"smolvmsdkfixedsnapshot{os.getpid()}_{secrets.token_hex(4)}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        slice_name, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        stack.callback(stop_slice, slice_name)
        for target in ("/var/lib", "/run/smolvm-custom"):
            stack.callback(unmount_fixture, target, own_mount_id(target))
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = slice_name
        platform = FixedSnapshotPlatform(args, root, stack)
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
