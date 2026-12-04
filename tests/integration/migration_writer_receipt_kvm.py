#!/usr/bin/env python3
"""Verify acknowledged writes from one Guest file descriptor across live migration."""

import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
from uuid import uuid4

from managed_system_vsock import start_fixture_worker_slice, wait_for
from volume_product_kvm import MIB, Product


GUEST_DIR = "/run/migration-writer-receipt"
GUEST_LOG = "/mnt/m13/device-io.log"

WRITER = r'''
import json, os, sys
from pathlib import Path

directory, path, nonce = Path(sys.argv[1]), Path(sys.argv[2]), sys.argv[3]
request, receipt = directory / "request", directory / "receipt"
tick, acknowledged = 0, ""
hot = bytearray(64 << 20)
with path.open("xb", buffering=0) as log:
    fd = log.fileno()
    start = Path("/proc/self/stat").read_text().rsplit(")", 1)[1].split()[19]
    while True:
        tick += 1
        phase = request.read_text().strip()
        for offset in range(0, len(hot), 4096):
            hot[offset] = tick & 255
        record = f"{nonce}:{tick}:{phase if phase != acknowledged else 'tick'}"
        payload = (record + "\n").encode()
        if log.write(payload) != len(payload):
            raise OSError("short Guest log write")
        if phase != acknowledged:
            os.fsync(fd)
            if not acknowledged:
                parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
                try:
                    os.fsync(parent)
                finally:
                    os.close(parent)
            temporary = receipt.with_suffix(".tmp")
            info = os.fstat(fd)
            temporary.write_text(json.dumps(dict(pid=os.getpid(), fd=fd, start=start, tick=tick, phase=phase,
                                                record=record, device=info.st_dev, inode=info.st_ino, size=info.st_size)))
            temporary.replace(receipt)
            acknowledged = phase
'''

INSPECT = r'''
import json, os, subprocess, sys
from pathlib import Path

receipt, path = Path(sys.argv[1]), Path(sys.argv[2])
ack = json.loads(receipt.read_text()) if receipt.is_file() else {}

def stat(name):
    try:
        value = os.stat(name)
        return dict(device=value.st_dev, inode=value.st_ino, size=value.st_size)
    except OSError as error:
        return dict(error=str(error))

mount = subprocess.run(["findmnt", "-n", "--mountpoint", str(path.parent), "-o", "SOURCE,UUID,FSTYPE"],
                       capture_output=True, text=True)
try:
    data = path.read_bytes()
    records = set(data.split(b"\n")[:-1])
    last = data.split(b"\n")[-2].decode() if b"\n" in data else ""
except OSError as error:
    data, records, last = b"", set(), str(error)
fd = f"/proc/{ack['pid']}/fd/{ack['fd']}" if ack else None
proc = Path(f"/proc/{ack['pid']}/stat") if ack else None
try:
    start = proc.read_text().rsplit(")", 1)[1].split()[19] if proc else None
except OSError:
    start = None
writer = subprocess.run(["systemctl", "show", "migration-writer-receipt.service",
                         "-p", "ActiveState", "-p", "Result", "-p", "ExecMainStatus"], capture_output=True, text=True)
print(json.dumps(dict(receipt=ack, process_start=start, path=stat(path), fd=stat(fd) if fd else None,
                      mount=mount.stdout.strip(), mount_status=mount.returncode, mount_error=mount.stderr.strip(),
                      bytes_read=len(data), last_record=last,
                      writer=writer.stdout.strip(), writer_status=writer.returncode, writer_error=writer.stderr.strip(),
                      contains=[expected.encode() in records for expected in sys.argv[3:]])))
'''


def execution(control, endpoint, path):
    from workloads import migration_execution

    # The Node path provides synchronous Guest Exec, but does not project
    # the streaming capability required by the public until=exec wait.
    view, ref = migration_execution(control, endpoint, path)
    binding = view["binding"]
    assert binding["status"] == "current" and binding["binding_generation"] == view["binding_generation"], binding
    assert binding["worker_id"] == endpoint.worker_id, binding
    assert (binding["runtime_instance_object_id"], binding["incarnation_id"], binding["execution_epoch"]) == (
        ref["instance_id"], ref["incarnation_id"], ref["execution_epoch"]), (binding, ref)
    return binding, ref


def request_receipt(endpoint, ref, phase):
    endpoint.guest(ref, ["/bin/sh", "-ec", 'printf "%s\n" "$2" >"$1/request.tmp"; mv "$1/request.tmp" "$1/request"',
                         "writer-request", GUEST_DIR, phase])

    def acknowledged():
        output = endpoint.guest(ref, ["/bin/sh", "-ec", 'if test -f "$1"; then cat "$1"; fi',
                                      "writer-receipt", GUEST_DIR + "/receipt"])
        if not output:
            return None
        receipt = json.loads(output)
        return receipt if receipt["phase"] == phase else None

    receipt = wait_for(acknowledged, timeout=6, interval=0.05)
    assert receipt["tick"] > 0 and receipt["record"].endswith(":" + phase), receipt
    return receipt


def inspect(endpoint, ref, volume_id, *receipts):
    output = endpoint.guest(ref, ["/usr/bin/python3", "-c", INSPECT, GUEST_DIR + "/receipt", GUEST_LOG,
                                  *(receipt["record"] for receipt in receipts)])
    view = json.loads(output)
    view["execution"] = ref
    view["volume"] = Product(endpoint).disks(ref).get(volume_id)
    return view


def exercise(control, source, target, *, require_fallback):
    product = Product(control)
    created = product.applied("machines", dict(
        name="migration-writer-receipt", template_id="t_system", boot_mode="system", start=False,
        placement=dict(mode="pinned", worker_id=source.worker_id), resources=dict(cpu_count=1, memory_mib=512),
    ))
    path = "machines/" + created["machine_id"]
    volume = product.applied("volumes", dict(name="migration-receipt", capacity_bytes=32 * MIB,
                                            runtime_instance_id=source.runtime_id))["result"]["volume"]
    volume_id = volume["volume_id"]
    attachment = product.attach(path, volume, "persistent")
    product.applied(path + "/start", machine=path)
    old_binding, source_ref = execution(control, source, path)
    block = Product(source).disks(source_ref)[volume_id][0]
    nonce = uuid4().hex
    source.guest(source_ref, ["/bin/sh", "-ec",
        'mkdir -p /mnt/m13 "$1"; /usr/sbin/mkfs.ext4 -qF "$2"; mount "$2" /mnt/m13; '
        'printf "before\n" >"$1/request"; cat >"$1/writer.py"; '
        'systemd-run --quiet --unit=migration-writer-receipt /usr/bin/python3 "$1/writer.py" "$1" "$3" "$4"',
        "setup", GUEST_DIR, block, GUEST_LOG, nonce], WRITER)

    evidence = {}
    operation_id = None
    try:
        before = request_receipt(source, source_ref, "before")
        evidence["source"] = inspect(source, source_ref, volume_id, before)
        assert evidence["source"]["contains"] == [True], evidence["source"]
        original = (before["pid"], before["fd"], before["start"])
        current = control.app(path)
        assert current["binding"]["binding_id"] == old_binding["binding_id"], current["binding"]

        # Keep the isolated destination Node paused from the public submission
        # until the exact source execution has confirmed the next durable write.
        target.node.send_signal(signal.SIGSTOP)
        try:
            accepted = control.app(path + "/migrations", "POST", {"target_worker_id": target.worker_id, "mode": "live"}, {
                "If-Control-Epoch": control.epoch, "Idempotency-Key": "writer-live-migration",
                "If-Match": f'"{current["revision"]}"',
            }, status=202)
            operation_id = accepted["operation_id"]
            evidence["accepted"] = {key: accepted.get(key) for key in ("operation_id", "state", "stage", "error")}
            during = request_receipt(source, source_ref, "during")
            evidence["source_during"] = during
            assert (during["pid"], during["fd"], during["start"]) == original and during["tick"] > before["tick"], during
        finally:
            target.node.send_signal(signal.SIGCONT)

        operation = f"operations/{operation_id}"
        migration = f"{path}/migrations/{operation_id}"
        result = control.app(operation + "/wait?until=terminal", timeout=175)
        evidence["operation"] = {key: result.get(key) for key in ("state", "stage", "effect", "error")}
        journal = control.app(migration)
        evidence["migration"] = {key: journal.get(key) for key in ("phase", "state", "decision", "error", "cleanup_error")}
        precopy = journal.get("precopy") or {}
        evidence["precopy"] = {"attempted": precopy.get("attempted", False), "completed": precopy.get("completed", False),
                                 "stop_reason": precopy.get("stop_reason"), "fallback_reason": precopy.get("fallback_reason")}
        assert (result["state"], result["effect"], journal["decision"]) == ("succeeded", "applied", "target"), evidence
        assert (journal["source_worker_id"], journal["target_worker_id"]) == (source.worker_id, target.worker_id), journal
        if require_fallback:
            assert precopy.get("attempted") and not precopy.get("completed") and precopy.get("stop_reason") == "fallback", precopy
        new_binding, target_ref = execution(control, target, path)
        evidence["target"] = inspect(target, target_ref, volume_id, before, during)
        assert new_binding["binding_id"] != old_binding["binding_id"] and (
            new_binding["binding_generation"] == old_binding["binding_generation"] + 1), (old_binding, new_binding)

        after = request_receipt(target, target_ref, "after")
        evidence["target_after"] = inspect(target, target_ref, volume_id, before, during, after)
        assert before["tick"] < during["tick"] < after["tick"], (before, during, after)
        for receipt in (before, during, after):
            assert receipt["record"] == f"{nonce}:{receipt['tick']}:{receipt['phase']}", receipt
        for key in ("source", "target", "target_after"):
            view = evidence[key]
            ack = view["receipt"]
            assert (ack["pid"], ack["fd"], view["process_start"]) == original, (key, view)
            assert view["contains"] and all(view["contains"]), (key, view)
            assert view["path"]["inode"] == evidence["source"]["path"]["inode"], (key, view)
            assert (view["path"]["device"], view["path"]["inode"]) == (view["fd"]["device"], view["fd"]["inode"]), (key, view)
            mount = view["mount"].split()
            assert view["mount_status"] == 0 and len(mount) == 3 and mount[2] == "ext4", (key, view)
            assert mount[1] == evidence["source"]["mount"].split()[1], (key, view)
            assert view["volume"] is not None, (key, view)
        moved_volume = control.app("volumes/" + volume_id)
        assert moved_volume["worker_id"] == target.worker_id and any(
            item["attachment_id"] == attachment["attachment_id"] for item in moved_volume["attachments"]), moved_volume
        print(json.dumps({"operation_id": operation_id, "bindings": [old_binding["binding_id"], new_binding["binding_id"]],
                          "receipts": evidence}), flush=True)
    except BaseException:
        if operation_id is not None:
            for name, route, fields in (
                ("operation", f"operations/{operation_id}", ("state", "stage", "effect", "error")),
                ("migration", f"{path}/migrations/{operation_id}", ("phase", "state", "decision", "error", "cleanup_error")),
            ):
                if name not in evidence:
                    try:
                        receipt = control.app(route, timeout=2)
                        evidence[name] = {key: receipt.get(key) for key in fields}
                    except (OSError, RuntimeError, ValueError) as error:
                        evidence[name] = {"read_error": str(error)}
        print(json.dumps(evidence), file=sys.stderr, flush=True)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "node", "system-image", "bench-lib"):
        parser.add_argument("--" + name, type=lambda path: Path(path).resolve(strict=True), required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--require-full-copy-fallback", action="store_true")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("Linux KVM and root are required")
    if not args.isolated:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--net", "--",
                             sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"])
    if any((Path("/proc/self/ns") / ns).samefile(Path("/proc/1/ns") / ns) for ns in ("mnt", "net")):
        parser.error("requires private mount and network namespaces")
    if subprocess.check_output(["findmnt", "-n", "-o", "FSTYPE", "-T", args.work_dir], text=True).strip() != "ext4":
        parser.error("--work-dir must be on ext4")

    sys.path[:0] = [str(args.bench_lib), str(args.bench_lib / "harnesses")]
    from measure_precopy import start_cluster

    with tempfile.TemporaryDirectory(prefix="migration-receipt-", dir=args.work_dir) as directory, ExitStack() as stack:
        root = Path(directory)
        root.chmod(0o755)
        Path("/run/smolvm-custom").mkdir(exist_ok=True)
        os.environ.setdefault("BENCH_SLICE_MEMORY_MAX_BYTES", str(6 << 30))
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = start_fixture_worker_slice(stack, "smolvmmigrationreceipt")
        try:
            exercise(*start_cluster(args, root, stack), require_fallback=args.require_full_copy_fallback)
        except BaseException:
            for name in ("platform.log", "a/node.log", "a/serve.log", "a/worker.log",
                         "b/node.log", "b/serve.log", "b/worker.log"):
                path = root / name
                if path.is_file():
                    print(name, path.read_text(errors="replace")[-3000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
