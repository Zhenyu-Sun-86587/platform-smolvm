#!/usr/bin/env python3
"""Qualify the final self-host release inputs with isolated System KVM fixtures."""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile

from selfhost_helper import sha256_file

NAME = "selfhost-qualification.json"
SCHEMA = "SelfHostQualification/1"
ARCHIVE = "guest/system-debian.tar.gz"
DISK = "system-debian.ext4"
CASES = {
    "system-lifecycle": ("managed_system_vsock.py", "system-lifecycle"),
    "fork-repeat-standby": ("managed_system_vsock.py", "fork-repeat-standby"),
    "packet-native": ("managed_system_vsock.py", "packet-native"),
    "packet-fixed": ("managed_system_vsock.py", "packet-fixed"),
    "volume-checkpoint": ("volume_product_kvm.py", "checkpoint"),
}
SCRIPTS = Path(__file__).resolve().parent
FIXTURES = SCRIPTS.parents[2] / "tests/integration"


def sha(path):
    return "sha256:" + sha256_file(path)


def inputs(tree, bundle):
    subprocess.run([sys.executable, "-B", SCRIPTS / "selfhost_helper.py", "build-bundle",
                    "--artifacts-dir", tree, "--bundle-dir", bundle], check=True, stdout=subprocess.DEVNULL)
    manifest = json.loads((bundle / "runtime-bundle.json").read_text())
    worker = next(a["sha256"] for a in manifest["artifacts"] if a["path"] == "smolvm-resourced")
    return dict(schema=SCHEMA, bundle_digest=manifest["bundle_digest"], worker_executable_sha256="sha256:" + worker,
                platformd_sha256=sha(tree / "platformd"), system_archive_sha256=sha(tree / ARCHIVE))


def check(tree, record, bundle):
    with record.open("rb") as stream:
        raw = stream.read(4097)
    if len(raw) > 4096:
        raise ValueError("qualification record exceeds 4096 bytes")
    q = json.loads(raw)
    if not isinstance(q, dict) or any(q.get(key) != value for key, value in inputs(tree, bundle).items()):
        raise ValueError("qualification belongs to a different runtime, platformd or System archive")
    checks = q.get("checks")
    if not isinstance(checks, dict) or not checks or not checks.keys() <= CASES.keys() or not all(
            isinstance(d, str) and re.fullmatch(r"sha256:[a-f0-9]{64}", d)
            for d in (q.get("system_disk_sha256"), *checks.values())):
        raise ValueError("qualification must contain known completed checks and their log digests")


def measure(args, bundle):
    q = inputs(args.artifacts_dir, bundle)
    archive = args.artifacts_dir / ARCHIVE
    disk = bundle.parent / DISK
    with tarfile.open(archive, "r:gz") as tar:
        members = tar.getmembers()
        if len(members) != 1 or members[0].name != DISK or not members[0].isfile():
            raise ValueError(f"expected a single regular {DISK} in {archive}")
    subprocess.run(["tar", "-xzf", archive, "-C", bundle.parent, "--", DISK], check=True)
    # Use a private copy of platformd and the already staged Worker and Serve;
    # test the same disk whose bytes go into the release, not a fixture image.
    platformd = bundle.parent / "platformd"
    subprocess.run(["install", "-m755", args.artifacts_dir / "platformd", platformd], check=True)
    q["system_disk_sha256"] = sha(disk)
    args.logs_dir.mkdir()
    q["checks"] = {}
    env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1"}
    for name in ("PYTHONOPTIMIZE", "MANAGED_SYSTEM_VSOCK_TEST_NAMESPACE"):
        env.pop(name, None)
    sys.path.insert(0, str(FIXTURES))
    from managed_system_vsock import start_fixture_worker_slice

    with ExitStack() as stack:
        env["SMOLVM_WORKER_SLICE_NAME"] = start_fixture_worker_slice(stack, "smolvmqual")
        for name in args.case or CASES:
            script, case = CASES[name]
            log = args.logs_dir / f"{name}.log"
            print(f"Measuring {name}: {log}", flush=True)
            command = [sys.executable, "-B", FIXTURES / script, "--case", case, "--bundle", bundle,
                       "--system-image", disk, "--platformd", platformd, "--work-dir", args.work_dir]
            with log.open("xb") as stream:
                result = subprocess.run(command, env=env, stdout=stream, stderr=subprocess.STDOUT)
            if result.returncode != 0:
                raise ValueError(f"{name} failed; see {log}")
            q["checks"][name] = sha(log)
    if sha(archive) != q["system_archive_sha256"] or sha(platformd) != q["platformd_sha256"] or sha(disk) != q["system_disk_sha256"]:
        raise ValueError("qualification inputs changed while measuring")
    with (args.artifacts_dir / NAME).open("x") as stream:
        json.dump(q, stream, indent=2, sort_keys=True)
        stream.write("\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--artifacts-dir", type=lambda p: Path(p).resolve(strict=True), required=True)
    parser.add_argument("--check", type=Path, help="validate an existing receipt against the staged release")
    parser.add_argument("--logs-dir", type=Path, help="new directory for evidence logs (required when measuring)")
    parser.add_argument("--case", choices=CASES, action="append", help="select checks; defaults to all")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    args = parser.parse_args()
    if not args.check and (not args.logs_dir or os.geteuid() != 0):
        parser.error("measurement requires root, KVM, systemd and --logs-dir")
    if args.case and len(set(args.case)) != len(args.case):
        parser.error("each check can only be selected once")
    try:
        with tempfile.TemporaryDirectory(prefix="selfhost-qualification-", dir=args.work_dir) as tmp:
            temp = Path(tmp)
            temp.chmod(0o755)
            if args.check:
                check(args.artifacts_dir, args.check, temp / "runtime")
            else:
                measure(args, temp / "runtime")
    except (ValueError, OSError, subprocess.SubprocessError, tarfile.TarError) as err:
        sys.exit(f"self-host qualification: {err}")


if __name__ == "__main__":
    main()
