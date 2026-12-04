#!/usr/bin/env python3
"""Create an OCI machine through sandboxctl using a pinned candidate Bundle and an offline image."""

import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import runpy
import secrets
import socket
import subprocess
import sys
import tempfile

from boxd_plan_cli_live import CommandFailure, Fixture
from lifecycle_wake_collector_kvm import readonly_bind
from managed_system_vsock import Platform, UnixHTTPConnection, digest, request, wait_for


SYSTEM_PATH = "/usr/sbin:/usr/bin:/sbin:/bin"


def exercise(args, root, stack):
    root.chmod(0o755)
    for directory in ("bundle", "guest", "home", "images", "ipc", "platform", "runtime", "var-lib"):
        (root / directory).mkdir()
    bundle = root / "bundle"
    readonly_bind(stack, args.bundle, bundle)
    subprocess.run(["mount", "--bind", root / "var-lib", "/var/lib"], check=True)
    stack.callback(subprocess.run, ["umount", "--lazy", "/var/lib"], check=True)
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    subprocess.run(["tar", "--no-overwrite-dir", "-xzf", args.oci_rootfs or bundle / "guest/oci-rootfs.tar.gz",
                    "-C", root / "guest"], check=True)

    repo = Path(__file__).resolve().parents[2]
    probe = args.probe
    if probe is None:
        probe = root / "probe"
        subprocess.run([args.cc, "-static", "-Os", "-s", "-o", probe, repo / "tests/fixtures/oci-agent-workload.c"], check=True)
    packaging = repo / "packaging/deep"
    sys.path.insert(0, str(packaging))
    image = root / "images/workload.tar"
    runpy.run_path(packaging / "smoke-candidate.py")["write_image"](probe, image)
    marker = secrets.token_hex(16)
    image_digest = digest(image)
    templates = root / "templates.json"
    template = "t_offline_oci"
    templates.write_text(json.dumps([{
        "template_id": template,
        "name": "Offline OCI fixture",
        "version": 1,
        "image_digest": image_digest,
        "spec": {"boot_mode": "oci", "local_image": image.name, "command": ["/probe", "run", marker]},
    }]))

    password = secrets.token_urlsafe(32)
    secret = root / "owner"
    secret.touch(mode=0o600)
    secret.write_text(password + "\n")
    platform = Platform(args, root, stack)
    unit = f"smolvmoci{os.getpid()}_{secrets.token_hex(4)}.slice"
    subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                    "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                    unit, "fail", "1", "MemoryAccounting", "b", "true", "0"], check=True, stdout=subprocess.DEVNULL)
    stack.callback(subprocess.run, ["systemctl", "stop", unit], check=True)
    platform.env = {"PATH": SYSTEM_PATH, "HOME": str(root / "home"), "LC_ALL": "C", "TMPDIR": str(root),
                    "SANDBOX_OWNER_PASSWORD_FILE": str(secret), "SMOLVM_AGENT_ROOTFS": str(root / "guest"),
                    "SMOLVM_LIB_DIR": str(bundle / "lib"), "LD_LIBRARY_PATH": str(bundle / "lib"),
                    "XDG_RUNTIME_DIR": str(root / "ipc"), "SMOLVM_WORKER_SLICE_NAME": unit}
    serve = root / "ipc/smolvm.sock"
    platform.spawn(["systemd-run", "--scope", "--quiet", f"--slice={unit}", f"--unit={unit.removesuffix('.slice')}-serve",
                    bundle / "smolvm-bin", "--state-dir", root / "runtime", "serve", "start",
                    "--listen", f"unix://{serve}", "--local-image-dir", image.parent,
                    "--guest-rollout-port", "37567", "--shutdown-grace", "0"], "serve.log")
    health = wait_for(lambda: request(UnixHTTPConnection(serve), "GET", "/health")[0])
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        platform.port = reservation.getsockname()[1]
    platform.origin = f"http://127.0.0.1:{platform.port}"
    config = root / "platform.json"
    config.write_text(json.dumps({
        "version": 1, "state_dir": str(root / "platform"), "templates_file": str(templates),
        "api": {"listen": f"127.0.0.1:{platform.port}", "public_origin": platform.origin},
        "runtime": {"socket": str(serve), "status_socket": "", "data_dir": str(root / "runtime"),
                    "local_image_dir": str(image.parent)},
    }))
    platform.spawn([args.platformd, "--config", config], "platform.log")
    platform.login_owner(password)
    control = platform.app("control")
    assert control["runtime_ready"] and control["runtime_version"] == health["version"], control
    token = platform.change("tokens", "oci-cli-owner", {"label": "Isolated OCI CLI fixture", "scope": {"access": "manage"}}, status=200)
    stack.callback(platform.app, "tokens/" + token["token_id"], "DELETE", {}, {
        "If-Control-Epoch": platform.epoch, "Idempotency-Key": "oci-cli-revoke", "If-Match": f'"{token["revision"]}"',
    })
    cliargs = argparse.Namespace(url=platform.origin, sandboxctl=args.sandboxctl, ca_file=None,
                                 token_env="SANDBOX_TOKEN", owner_password_env=None, denied_token_env=None)
    fixture = Fixture(cliargs, root / "home", token=token["token"])
    stack.callback(fixture.cleanup)
    registered = json.loads(fixture.cli("--json", "templates", "list").stdout)["items"]
    assert any(row["template_id"] == template and row["image_digest"] == image_digest for row in registered), registered
    name = fixture.machine_name("oci")
    created = fixture.cli("--json", "new", name, "--template", template, "--boot-mode", "oci",
                          "--size", "1c0.5g", "--storage-gib", "2", "--overlay-gib", "2", "--no-connect")
    machine = fixture.record_machine(name, created.stdout)
    view = fixture.api.get(f"machines/{machine}")
    assert view["template_id"] == template and view["boot_mode"] == "oci" and view["power_state"] == "running", view
    assert not view["binding"].get("runtime_bundle_id"), view["binding"]
    result = wait_for(lambda: fixture.exec(machine, "/probe", "observe").stdout, timeout=30, retry=(CommandFailure,))
    assert result.split()[0].decode() == marker, result
    return health["version"], image_digest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "sandboxctl"):
        parser.add_argument("--" + name, type=lambda p: Path(p).resolve(strict=True), required=True)
    parser.add_argument("--oci-rootfs", type=lambda p: Path(p).resolve(strict=True),
                        help="Pinned OCI Agent rootfs tar.gz if the Bundle omits guest/oci-rootfs.tar.gz")
    parser.add_argument("--probe", type=lambda p: Path(p).resolve(strict=True), help="Prebuilt static oci-agent-workload probe")
    parser.add_argument("--cc", default="cc", help="Offline compiler for the static fixture workload")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if not (args.bundle / "smolvm-bin").is_file() or not (args.bundle / "lib").is_dir():
        parser.error("--bundle must provide the candidate smolvm-bin and lib directory")
    if args.oci_rootfs is None and not (args.bundle / "guest/oci-rootfs.tar.gz").is_file():
        parser.error("the Bundle has no OCI Agent rootfs; pass a pinned archive with --oci-rootfs")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires root and KVM for an isolated installation")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--", sys.executable,
                        "-B", __file__, *sys.argv[1:], "--isolated"], check=True, env={"PATH": SYSTEM_PATH})
        return
    for namespace in ("mnt", "net"):
        if Path(f"/proc/self/ns/{namespace}").stat().st_ino == Path(f"/proc/1/ns/{namespace}").stat().st_ino:
            parser.error("this fixture requires private mount and network namespaces")
    with tempfile.TemporaryDirectory(prefix="oci-cli-", dir=args.work_dir) as directory:
        root = Path(directory)
        try:
            with ExitStack() as stack:
                version, image_digest = exercise(args, root, stack)
        except BaseException:
            for name in ("serve.log", "platform.log"):
                log = root / name
                if log.is_file():
                    print(name, log.read_text(errors="replace")[-3500:], file=sys.stderr)
            raise
        print(f"Candidate smolvm {version}: registered OCI template, sandboxctl creation, Guest command and deletion passed ({image_digest}).",
              flush=True)


if __name__ == "__main__":
    main()
