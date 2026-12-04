#!/usr/bin/env python3
"""Capture and cold-restore the disks of a running System Guest through Silo."""

import argparse
from contextlib import ExitStack
from hashlib import sha256
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import threading

from managed_system_vsock import Platform, wait_for
from m05_agents_guest_kvm import stop_candidate_slice
from volume_product_kvm import Product


PREFIX = "/backup-fixture/a07/closure/v1/"
OBJECT = re.compile(r"(?:objects/sha256/[0-9a-f]{64}|manifests/[0-9a-f]{64}\.json)")
CHUNK = 1 << 20
ZERO = bytes(CHUNK)
DISK_BYTES = 8 << 20
DISK_IO = """
from hashlib import sha256, shake_256
import os
import sys

action, device, size, label = sys.argv[1:]
size = int(size)
digest = sha256()
with open(device, "r+b" if action == "write" else "rb", buffering=0) as disk:
    chunk = 1 << 20
    for offset in range(0, size, chunk):
        count = min(chunk, size - offset)
        if action == "write":
            data = shake_256(f"{label}:{offset}".encode()).digest(count)
            assert disk.write(data) == count
        else:
            data = disk.read(count)
            assert len(data) == count
        digest.update(data)
    if action == "write":
        os.fsync(disk.fileno())
    else:
        assert disk.read(1) == b"", "fixture read did not cover the whole disk"
print(digest.hexdigest())
"""


class SiloFixture:
    def __init__(self, root, stack):
        self.root = root
        self.fail_writes = threading.Event()
        self.failed_write = threading.Event()
        self.missing = ""
        self.downloads = set()
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def key(self):
                key = self.path.removeprefix(PREFIX)
                if not self.path.startswith(PREFIX) or not OBJECT.fullmatch(key):
                    return None
                if not self.headers.get("Authorization", "").startswith("AWS4-HMAC-SHA256 Credential=a07-fixture/"):
                    return None
                return key

            def reply(self, status, length=0):
                self.send_response(status)
                self.send_header("Content-Length", str(length))
                self.end_headers()

            def do_GET(self):
                key = self.key()
                if key is None:
                    return self.reply(403)
                path = fixture.root / key
                if key == fixture.missing or not path.is_file():
                    return self.reply(404)
                with path.open("rb") as source:
                    self.reply(200, path.stat().st_size)
                    try:
                        shutil.copyfileobj(source, self.wfile, CHUNK)
                    except (BrokenPipeError, ConnectionResetError):
                        return
                fixture.downloads.add(key)

            def do_PUT(self):
                key = self.key()
                if key is None or self.headers.get("If-None-Match") != "*":
                    return self.reply(403)
                if fixture.fail_writes.is_set():
                    fixture.failed_write.set()
                    return self.reply(503)
                path = fixture.root / key
                path.parent.mkdir(parents=True, exist_ok=True)
                expected = int(self.headers["Content-Length"])
                hashed = sha256()
                with tempfile.NamedTemporaryFile(dir=path.parent) as stage:
                    left = expected
                    while left:
                        chunk = self.rfile.read(min(left, CHUNK))
                        if not chunk:
                            return self.reply(400)
                        hashed.update(chunk)
                        if chunk != ZERO[:len(chunk)]:
                            stage.write(chunk)
                        else:
                            stage.seek(len(chunk), os.SEEK_CUR)
                        left -= len(chunk)
                    stage.truncate(expected)
                    stage.flush()
                    body_digest = hashed.hexdigest()
                    if body_digest != self.headers["X-Amz-Content-Sha256"] or body_digest != path.name.removesuffix(".json"):
                        return self.reply(400)
                    try:
                        os.link(stage.name, path)
                    except FileExistsError:
                        return self.reply(412)
                self.reply(200)

            def log_message(self, *_):
                pass

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        server.daemon_threads = True
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        stack.callback(server.server_close)
        stack.callback(thread.join, 5)
        stack.callback(server.shutdown)
        self.endpoint = f"http://127.0.0.1:{server.server_port}"

    def config(self, staging):
        staging.mkdir()
        return dict(endpoint=self.endpoint, region="fixture", bucket="backup-fixture",
                    prefix="a07", address_style="path", version="fixture",
                    stage_dir=str(staging), access_key_id_env="A07_STORAGE_ACCESS",
                    secret_access_key_env="A07_STORAGE_SECRET")

    def check_disk_manifest(self, backup):
        ref = backup["remote"]
        manifest = "manifests/" + ref["closure_digest"].removeprefix("sha256:") + ".json"
        document = json.loads((self.root / manifest).read_text())
        assert document["disk_generations"] == sorted(disk["generation_id"] for disk in backup["disks"]), backup
        assert all(name == "closure.json" or re.fullmatch(r"blocks/[^/]+/data", name)
                   for name in document["members"]), document
        closure_key = "objects/sha256/" + document["members"]["closure.json"]["digest"].removeprefix("sha256:")
        closure = json.loads((self.root / closure_key).read_text())
        assert not closure["captures"], closure.keys()
        return manifest, {closure_key, *("objects/sha256/" + member["digest"].removeprefix("sha256:")
                                        for member in document["members"].values())}

    def disk_object(self, manifest, generation_id):
        member = json.loads((self.root / manifest).read_text())["members"][f"blocks/{generation_id}/data"]
        return "objects/sha256/" + member["digest"].removeprefix("sha256:")


class DiskBackupPlatform(Platform):
    def spawn(self, command, log):
        if log == "platform.log" and not hasattr(self, "silo"):
            object_dir = self.args.silo_object_dir
            if object_dir is None:
                object_dir = self.root / "offsite-objects"
                object_dir.mkdir()
            self.silo = SiloFixture(object_dir, self.stack)
            cfg_file = Path(command[-1])
            cfg = json.loads(cfg_file.read_text())
            cfg["storage"]["silo"] = self.silo.config(self.root / "storage-transfer")
            cfg_file.write_text(json.dumps(cfg))
            self.env.update(A07_STORAGE_ACCESS="a07-fixture", A07_STORAGE_SECRET="a07-isolated-fixture")
        return super().spawn(command, log)


def exercise(platform):
    platform.start()
    product = Product(platform)
    machine = product.machine("A07 running disk backup")
    volume = product.volume("A07 offsite data disk", DISK_BYTES)
    assert volume["capacity_bytes"] == DISK_BYTES, volume
    attachment = product.attach(machine, volume, "backup-data")
    ref = product.start(machine)
    device = product.disks(ref)[volume["volume_id"]][0]
    boot = platform.guest(ref, ["cat", "/proc/sys/kernel/random/boot_id"])
    token = platform.change("tokens", "a07-cli-scope", {
        "label": "A07 temporary CLI", "scope": {"access": "manage", "machine_id": machine.split("/")[-1]},
    }, status=200)["token"]

    def ctl(key, *args, exit_code=0):
        env = {**platform.env, "SANDBOX_URL": platform.origin, "SANDBOX_TOKEN": token}
        observe = ["--no-wait"] if exit_code == 0 else ["--wait-timeout", "180s"]
        result = subprocess.run([platform.args.sandboxctl, "--json", *observe, "--config-dir", platform.root / "cli",
            "--control-epoch", platform.epoch, "--idempotency-key", key, "machine", "backups", *args],
            env=env, check=False, capture_output=True, text=True, timeout=190 if exit_code else 35)
        assert result.returncode == exit_code, (result.returncode, result.stderr.replace(token, "<redacted>"))
        return json.loads(result.stdout)

    def capture(key):
        return ctl(key, "trigger", machine.split("/")[-1], "--kind", "disk")

    def backup(accepted):
        records = platform.app(machine + "/backups")["items"]
        return next(row for row in records if row["operation_id"] == accepted["operation_id"])

    def disk_digest(execution, action, label=""):
        path = product.disks(execution)[volume["volume_id"]][0]
        assert path == device, (path, device)
        return platform.guest(execution, ["/usr/bin/python3", "-c", DISK_IO, action, path, str(DISK_BYTES), label]).decode().strip()

    def write(execution, text):
        platform.guest(execution, ["sh", "-ec", 'printf "%s\n" "$1" >/root/a07-data; sync -f /root/a07-data',
                                   "a07", text])
        return disk_digest(execution, "write", text)

    def read(execution, text, expected):
        assert platform.guest(execution, ["cat", "/root/a07-data"]) == (text + "\n").encode()
        actual = disk_digest(execution, "read")
        assert actual == expected, (text, actual, expected)
        return actual

    def require_original_source(*, uploading=False):
        if not uploading:
            platform.app(machine + "/wait?until=running", timeout=35)
        source, current = platform.context(machine.split("/")[-1])
        assert current == ref, (current, ref)
        # Normal power observation is fenced while the backup owns the machine.
        # Only the active upload check accepts stale power, and then probes the Guest.
        blocked = source["blocked_reasons"]
        stale_upload = (uploading and source["power_state"] == "unknown"
                        and {"observation_stale", "operation_in_progress"} <= set(blocked))
        assert source["power_state"] == "running" or stale_upload, (source["power_state"], blocked)
        assert platform.guest(ref, ["cat", "/proc/sys/kernel/random/boot_id"]) == boot
        return source["power_state"]

    original_digest = write(ref, "before-running-backup")
    platform.guest(ref, ["touch", "/run/a07-ram-only"])
    first = capture("a07-first-running")
    first_op = platform.complete(first, timeout=240)
    assert first_op["effect"] == "applied", first_op
    old = backup(first)
    assert old["state"] == "ready" and old["kind"] == "disk" and not old["includes_ram"] and not old.get("snapshot_id"), old
    assert {disk["role"] for disk in old["disks"]} == {"root", "data"}, old
    old_manifest, old_objects = platform.silo.check_disk_manifest(old)
    data_generation = next(disk["generation_id"] for disk in old["disks"] if disk["role"] == "data")
    data_object = platform.silo.disk_object(old_manifest, data_generation)
    require_original_source()
    read(ref, "before-running-backup", original_digest)
    print("Running source returned with the same execution and a committed disk-only closure", flush=True)

    # Keep uploads failing after the engine has already sealed the disk set.
    # The Guest must have resumed, and the previous manifest must stay readable.
    before_upload_digest = write(ref, "when-silo-was-down")
    platform.silo.fail_writes.set()
    second = capture("a07-upload-retry")
    assert platform.silo.failed_write.wait(180), platform.app("operations/" + second["operation_id"])
    assert backup(second)["state"] in {"dispatching", "observing", "recovery_required"}, backup(second)
    assert platform.silo.check_disk_manifest(old)[0] == old_manifest
    outage_power = require_original_source(uploading=True)
    read(ref, "when-silo-was-down", before_upload_digest)
    later_digest = write(ref, "after-second-cut")
    read(ref, "after-second-cut", later_digest)
    assert len({original_digest, before_upload_digest, later_digest}) == 3
    platform.silo.fail_writes.clear()
    platform.complete(second, timeout=240)
    retried = backup(second)
    assert retried["state"] == "ready", retried
    retried_manifest, _ = platform.silo.check_disk_manifest(retried)
    assert retried_manifest != old_manifest, (retried_manifest, old_manifest)
    require_original_source()
    print(f"Silo upload retry kept the same source boot and all data despite control-plane power={outage_power}", flush=True)

    # The manifest remains present. A missing data disk member must still fail before the swap.
    product.stop(machine, ref)
    platform.silo.missing = data_object
    failure = ctl("a07-missing-restore", "restore", machine.split("/")[-1], old["backup_id"], "--confirm", exit_code=1)
    assert failure["state"] == "failed" and failure["effect"] == "none", failure
    assert failure["error"]["code"] == "DISK_BACKUP_REMOTE_CONTENT_INVALID", failure
    recorded = platform.app("operations/" + failure["operation_id"])
    assert (recorded["state"], recorded["effect"], recorded["error"]) == (failure["state"], failure["effect"], failure["error"])
    assert platform.app(machine)["power_state"] == "stopped"
    newer = product.start(machine)
    read(newer, "after-second-cut", later_digest)
    print(f"Missing remote data disk returned {failure['error']['code']} with effect=none and kept all current disk bytes", flush=True)
    product.stop(machine, newer)

    platform.silo.missing = ""
    platform.silo.downloads.clear()
    restored = ctl("a07-good-restore", "restore", machine.split("/")[-1], old["backup_id"], "--confirm")
    platform.complete(restored, timeout=240)
    after = product.execution(machine)
    assert after["execution_epoch"] > newer["execution_epoch"] and after["incarnation_id"] != ref["incarnation_id"]
    assert platform.guest(after, ["cat", "/proc/sys/kernel/random/boot_id"]) != boot
    platform.guest(after, ["test", "!", "-e", "/run/a07-ram-only"])
    restored_digest = read(after, "before-running-backup", original_digest)
    assert old_objects | {old_manifest} <= platform.silo.downloads, platform.silo.downloads
    print(json.dumps({"bundle": platform.bundle_id, "first_backup": old["backup_id"], "closure": old["remote"]["closure_digest"],
                      "retry_closure": retried["remote"]["closure_digest"],
                      "upload_retried": True, "source_execution": ref["execution_epoch"], "cold_restore": after["execution_epoch"],
                      "remote_members_read": len(old_objects), "restored_data_bytes": DISK_BYTES,
                      "restored_data_sha256": restored_digest, "source_power_during_upload_failure": outage_power,
                      "failed_restore_effect": failure["effect"]}), flush=True)
    product.stop(machine, after)
    current = product.read_volume(volume["volume_id"])
    product.applied("volume-attachments/" + attachment["attachment_id"], {
        "expected_volume_revision": current["revision"],
    }, machine=machine, method="DELETE")
    product.applied(machine, machine=machine, method="DELETE")


def external_silo_dir(path, work_dir):
    if any((Path("/proc/self/ns") / ns).samefile(Path("/proc/1/ns") / ns) for ns in ("mnt", "net")):
        raise ValueError("--silo-object-dir requires isolated mount and network namespaces")
    if path.is_symlink() or not path.is_dir() or any(path.iterdir()):
        raise ValueError("--silo-object-dir must be a pre-created, empty directory")
    root = path.resolve(strict=True)
    if work_dir.resolve(strict=True).is_relative_to(root):
        raise ValueError("--work-dir must be outside --silo-object-dir")
    # Reserve the directory so a second fixture cannot use it concurrently.
    (root / "objects").mkdir()
    return root


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "system-image", "platformd", "sandboxctl"):
        parser.add_argument("--" + name, type=lambda path: Path(path).resolve(strict=True), required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--silo-object-dir", type=Path,
                        help="Preserve Silo objects in a pre-created empty directory (isolated runs only)")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.silo_object_dir is not None and not args.isolated:
        parser.error("--silo-object-dir requires an already isolated run with --isolated")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires local KVM and access to private mount and network namespaces")
    if args.silo_object_dir is not None:
        try:
            args.silo_object_dir = external_silo_dir(args.silo_object_dir, args.work_dir)
        except (OSError, ValueError) as error:
            parser.error(str(error))
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable,
                        "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="a07-", dir=args.work_dir) as tmp, ExitStack() as resources:
        root = Path(tmp)
        root.chmod(0o755)
        unit = "smolvmcidiskbackup" + root.name.removeprefix("a07-") + ".slice"
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        resources.callback(stop_candidate_slice, unit)
        platform = DiskBackupPlatform(args, root, resources, use_installation=True)
        try:
            exercise(platform)
        except BaseException:
            for log in ("platform.log", "serve.log", "worker.log"):
                if (path := root / log).exists():
                    print(log, path.read_text(errors="replace")[-9000:], file=sys.stderr)
            raise
    if args.silo_object_dir is not None:
        print("Fixture cleaned up; Silo objects retained in", args.silo_object_dir, flush=True)


if __name__ == "__main__":
    main()
