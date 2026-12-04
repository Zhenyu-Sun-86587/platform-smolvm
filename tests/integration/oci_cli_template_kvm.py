#!/usr/bin/env python3
"""Create an OCI machine through sandboxctl with the pinned official runtime and an offline image."""

import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import runpy
import secrets
import socket
import stat
import subprocess
import sys
import tempfile

from boxd_plan_cli_live import CommandFailure, Fixture
from managed_system_vsock import Platform, UnixHTTPConnection, digest, request, wait_for


SYSTEM_PATH = "/usr/sbin:/usr/bin:/sbin:/bin"


def configure_stock_resolver(root, resolver, stack):
    # The pinned VMM's Landlock profile grants /etc. A bind mount on a
    # systemd-resolved symlink still leaves its target under /run.
    merged, upper, work = (root / name for name in ("resolver-etc", "resolver-upper", "resolver-work"))
    for directory in (merged, upper, work):
        directory.mkdir()
    upper.chmod(stat.S_IMODE(Path("/etc").stat().st_mode))
    subprocess.run(["mount", "-t", "overlay", "overlay", "-o", f"lowerdir=/etc,upperdir={upper},workdir={work}",
                    merged], check=True)
    stack.callback(subprocess.run, ["umount", merged], check=True)
    configured = merged / "resolv.conf"
    configured.unlink(missing_ok=True)
    configured.write_bytes(resolver.read_bytes())
    configured.chmod(0o644)
    subprocess.run(["mount", "--bind", merged, "/etc"], check=True)
    stack.callback(subprocess.run, ["umount", "/etc"], check=True)


def exercise(args, root, stack):
    root.chmod(0o755)
    for directory in ("stock", "home", "images", "ipc", "platform", "runtime", "var-lib"):
        (root / directory).mkdir()
    repo = Path(__file__).resolve().parents[2]
    pin = json.loads((repo / "packaging/runtime-manifest.json").read_text())
    archive_digest = digest(args.runtime_archive)
    assert archive_digest == "sha256:" + pin["sha256"], f"wrong official runtime archive digest {archive_digest}"
    subprocess.run(["tar", "-xzf", args.runtime_archive, "-C", root / "stock"], check=True)
    stock = root / "stock" / pin["asset"].removesuffix(".tar.gz")
    subprocess.run(["mount", "--bind", root / "var-lib", "/var/lib"], check=True)
    stack.callback(subprocess.run, ["umount", "--lazy", "/var/lib"], check=True)
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)

    probe = args.probe
    if probe is None:
        probe = root / "probe"
        compiler = args.cc or ("musl-gcc" if args.egress_contract else "cc")
        subprocess.run([compiler, "-static", "-Os", "-s", "-o", probe, repo / "tests/fixtures/oci-agent-workload.c"], check=True)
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
    if args.egress_contract:
        from public_egress_kvm import prepare_external_network

        resolver = prepare_external_network(platform, stack)
        configure_stock_resolver(root, resolver, stack)
    unit = f"smolvmoci{os.getpid()}_{secrets.token_hex(4)}.slice"
    subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                    "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                    unit, "fail", "1", "MemoryAccounting", "b", "true", "0"], check=True, stdout=subprocess.DEVNULL)
    stack.callback(subprocess.run, ["systemctl", "stop", unit], check=True)
    platform.env = {"PATH": SYSTEM_PATH, "HOME": str(root / "home"), "LC_ALL": "C", "TMPDIR": str(root),
                    "SANDBOX_OWNER_PASSWORD_FILE": str(secret), "XDG_RUNTIME_DIR": str(root / "ipc")}
    serve = root / "ipc/smolvm.sock"
    platform.spawn(["systemd-run", "--scope", "--quiet", f"--slice={unit}", f"--unit={unit.removesuffix('.slice')}-serve",
                    stock / "smolvm", "--state-dir", root / "runtime", "serve", "start",
                    "--listen", f"unix://{serve}", "--local-image-dir", image.parent,
                    "--guest-rollout-port", "37567", "--shutdown-grace", "0"], "serve.log")
    health = wait_for(lambda: request(UnixHTTPConnection(serve), "GET", "/health")[0])
    assert health["version"] == pin["version"], f"unexpected official runtime version {health['version']}"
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
    assert control["runtime_ready"] and control["runtime_version"] == pin["version"], (
        control["runtime_ready"], control["runtime_version"])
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
    if args.egress_contract:
        check_stock_egress(fixture, machine, root, serve)
    return health["version"], image_digest


def check_stock_egress(fixture, machine, root, serve):
    from public_egress_kvm import EXACT, OTHER, RECORDS, SERVICE_PORT

    def connect(target, allowed=True):
        result = fixture.exec(machine, "/probe", "connect", target, str(SERVICE_PORT))
        if result.stdout.strip() != (b"connected" if allowed else b"blocked"):
            resolver = fixture.exec(machine, "/probe", "resolver").stdout.decode().strip()
            view = fixture.api.get(f"machines/{machine}")
            runtime = request(UnixHTTPConnection(serve), "GET", f"/api/v1/machines/{view['runtime_name']}")[0]
            runtime_pid = runtime["runtime"]["pid"]
            vmm_resolver = Path(f"/proc/{runtime_pid}/root/etc/resolv.conf").read_text().strip()
            upstream = (root / "external-dns-queries").read_text().splitlines()
            raise AssertionError((target, result.stdout, result.stderr, resolver, vmm_resolver, upstream))

    def state():
        return json.loads(fixture.cli("--json", "machine", "egress", "show", machine).stdout)

    connect(RECORDS[OTHER])
    connect(EXACT)
    fixture.cli("--json", "machine", "egress", "set", machine, EXACT)
    assert state()["entries"] == [EXACT]
    connect(EXACT)
    connect(RECORDS[OTHER], False)
    for entries in (["none"], [RECORDS[OTHER]]):
        result = fixture.cli("--json", "machine", "egress", "set", machine, *entries, expected=1)
        operation = json.loads(result.stdout)
        assert (operation["state"], operation["effect"], operation["error"]["code"]) == (
            "failed", "none", "CAPABILITY_UNSUPPORTED",
        ), operation
        assert operation["error"]["message"] == "network.egress_allowlist is unsupported for this runtime", operation
        assert state()["entries"] == [EXACT]
        connect(EXACT)
        connect(RECORDS[OTHER], False)
    fixture.cli("--json", "machine", "egress", "set", machine)
    assert state()["entries"] == []
    connect(RECORDS[OTHER])
    print("Stock Serve live hostname filtering passed. Address-only and deny-all requests left the original policy in force.",
          flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("runtime-archive", "platformd", "sandboxctl"):
        parser.add_argument("--" + name, type=lambda p: Path(p).resolve(strict=True), required=True)
    parser.add_argument("--probe", type=lambda p: Path(p).resolve(strict=True),
                        help="Prebuilt static oci-agent-workload probe; use a musl build for --egress-contract")
    parser.add_argument("--cc", help="Offline compiler for the static workload (musl-gcc for egress, cc otherwise)")
    parser.add_argument("--egress-contract", action="store_true")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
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
        print(f"Pinned official smolvm {version}: registered OCI template, sandboxctl creation, Guest command and deletion passed ({image_digest}).",
              flush=True)


if __name__ == "__main__":
    main()
