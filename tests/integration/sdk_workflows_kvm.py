#!/usr/bin/env python3
"""Run the SDK workflow, Workers and desktop checks in an isolated KVM installation."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, suppress
from datetime import datetime, timedelta, timezone
from hashlib import sha256
from importlib.metadata import PackageNotFoundError, version
import os
from pathlib import Path
from urllib.parse import urlsplit
import secrets
import signal
import subprocess
import sys
import tempfile
import unittest

from authorized_services_kvm import tls_setup
from managed_system_vsock import Platform
from organization_members_live import check_organization_members
from sandbox_platform import Client, PlatformError
from sdk_workflows_live import command, complete, delete, stop


ROOT = Path(__file__).resolve().parents[2]
TESTS = Path(__file__).resolve().parent
NETWORK = {"network_id": "sdk-fixture", "route_domain_id": "sdk-fixture", "cidr": "10.47.23.0/24"}
CASES = ("workflows", "labels", "workers", "desktop", "file-errors", "machine-token")


def create(client, cleanup, name, *, memory=768, start=True):
    accepted = client.machines.create({
        **client.machines.system_placement(),
        "name": name, "template_id": "t_system", "start": start,
        "resources": {"cpu_count": 2, "memory_mib": memory},
    })
    machine = accepted["machine_id"]
    cleanup.callback(delete, client, machine)
    complete(client, accepted)
    if start:
        client.machines.wait_exec_ready(machine, timeout=120)
    return machine


def fixed_snapshot(client, cleanup):
    name = "sdk-preview-" + secrets.token_hex(4)
    source = create(client, cleanup, name + "-source")
    accepted = client.snapshot_versions.create(source, name, capture_mode="vm", purpose="clone", staged=True)
    result = complete(client, accepted)["result"]
    snapshot = result["snapshot_id"]
    def retire_snapshot():
        complete(client, client.snapshots.delete(snapshot))
        assert not client.snapshot_versions.versions(name)["items"], "fixture snapshot still listed"
        print(f"SDK fixed VM snapshot {name}@{snapshot} deleted", flush=True)

    cleanup.callback(retire_snapshot)
    assert result["statepoint"]["phase"] == "durable", result
    versions = client.snapshot_versions.versions(name)
    assert not versions.get("current_snapshot_id")
    saved, = versions["items"]
    assert saved["snapshot_id"] == snapshot and saved["snapshot_version"]["publication"] == "staged", saved
    stop(client, source)
    return f"{name}@{snapshot}"


def run_check(command, env, timeout):
    with subprocess.Popen(command, env=env, start_new_session=True) as process:
        try:
            status = process.wait(timeout=timeout)
            if status:
                raise subprocess.CalledProcessError(status, command)
        except BaseException:
            # A failed driver can leave its workerd child running.
            with suppress(ProcessLookupError):
                os.killpg(process.pid, signal.SIGKILL)
            raise


def check_python_labels(client, machines):
    selectors = ["env=preview", "gpu"]
    matches = [row["machine_id"] for row in client.machines.list(labels=selectors, limit=1)]
    assert matches == machines, matches
    first = client.machines.list_page(labels=selectors, limit=1)
    assert [row["machine_id"] for row in first["items"]] == machines[:1] and first["next_cursor"], first
    last = client.machines.list_page(labels=selectors, limit=1, cursor=first["next_cursor"])
    assert [row["machine_id"] for row in last["items"]] == machines[1:] and not last["next_cursor"], last
    print("51 Python: combined label selectors match two machines on two pages", flush=True)

    machine = machines[0]
    before = client.machines.get_labels(machine)
    with ThreadPoolExecutor(max_workers=2) as executor:
        writes = [executor.submit(client.machines.add_labels, machine, {key: "yes"},
                                  expected_revision=before["revision"]) for key in ("winner-a", "winner-b")]
        success, conflicts = [], []
        for write in writes:
            try:
                success.append(write.result())
            except PlatformError as error:
                conflicts.append((error.status, error.code))
    assert len(success) == 1 and conflicts == [(409, "REVISION_CONFLICT")], (success, conflicts)
    updated = client.machines.remove_labels(machine, ["obsolete"], expected_hash=success[0]["hash"])
    after = client.machines.get(machine)["labels"]
    assert after == updated["labels"] and "obsolete" not in after
    assert after["env"] == "preview" and after["gpu"] == "" and after["keep"] == "yes"
    assert sum(key in after for key in ("winner-a", "winner-b")) == 1
    print("72 Python: one concurrent write succeeded; one conflicted; unrelated labels survived removal", flush=True)

    without_gpu = client.machines.remove_labels(machine, ["gpu"], expected_hash=updated["hash"])
    assert [row["machine_id"] for row in client.machines.list(labels=selectors)] == machines[1:]
    wrong_env = client.machines.add_labels(machine, {"gpu": "", "env": "prod"}, expected_hash=without_gpu["hash"])
    assert [row["machine_id"] for row in client.machines.list(labels=selectors)] == machines[1:]
    client.machines.add_labels(machine, {"env": "preview"}, expected_hash=wrong_env["hash"])
    print("51 Python: removing gpu or changing env independently excludes that machine", flush=True)


def check_labels(args, client, env):
    with ExitStack() as cleanup:
        matches = []
        suffix = secrets.token_hex(4)
        for index in range(2):
            machine = create(client, cleanup, f"sdk-label-{index}-{suffix}", start=False)
            revision = client.machines.get_labels(machine)["revision"]
            client.machines.add_labels(machine, {"env": "preview", "gpu": "", "keep": "yes", "obsolete": "yes"},
                                       expected_revision=revision)
            matches.append(machine)
        check_python_labels(client, matches)
        run_check([args.node, TESTS / "sdk-labels-live.mjs", *matches], env, timeout=90)


def check_file_errors(args, client, platform, env):
    with ExitStack() as cleanup:
        machine = create(client, cleanup, "sdk-files-" + secrets.token_hex(4))
        _, execution = platform.context(machine)
        root = "/var/lib/sdk-files-fixture"
        marker = root + "/marker"
        platform.guest(execution, ["/bin/sh", "-ec",
            'mkdir "$1"; printf source > "$1/marker"; chattr +i "$1/marker"', "setup", root])
        limited = platform.change("tokens", "sdk-files-read", {
            "label": "Read-only SDK file check", "scope": {"access": "read", "machine_id": machine},
            "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat(),
        }, status=200)
        cleanup.callback(client.tokens.revoke, limited["token_id"], limited["revision"])
        check = unittest.TestCase()
        with check.assertRaises(FileNotFoundError):
            client.fs.stat(machine, root + "/missing")
        check.assertFalse(client.fs.exists(machine, root + "/missing"))
        with check.assertRaises(NotADirectoryError):
            client.fs.list(machine, marker)
        with check.assertRaises(PermissionError):
            client.fs.remove(machine, marker, revision=client.machines.get(machine)["revision"])
        with Client(platform.origin, limited["token"], verify=platform.tls[2]) as reader:
            with check.assertRaises(PlatformError) as denied:
                reader.fs.remove(machine, marker, revision=client.machines.get(machine)["revision"])
            check.assertEqual((denied.exception.status, denied.exception.code), (403, "PERMISSION_DENIED"))
            check.assertNotIsInstance(denied.exception, PermissionError)
        run_check([args.node, TESTS / "sdk-file-errors-live.mjs", machine, root],
                  {**env, "SDK_TEST_READ_TOKEN": limited["token"]}, timeout=60)
        check.assertEqual(b"".join(client.fs.read(machine, marker)), b"source")
        print("Python and TypeScript distinguished missing paths, filesystem denial, "
              "non-directories and machine authorization; marker contents intact", flush=True)


def check_machine_token(owner, platform):
    check = unittest.TestCase()
    with ExitStack() as cleanup:
        machines = [create(owner, cleanup, "token-" + label) for label in ("first", "second")]
        grant = owner.tokens.issue({"label": "CI job", "scope": {
            "access": "machine", "machine_ids": machines, "actions": ["exec", "files"],
        }})
        with Client(platform.origin, grant["token"], verify=platform.tls[2]) as script:
            with ExitStack() as authorization:
                authorization.callback(owner.tokens.revoke, grant["token_id"], grant["revision"])
                complete(owner, owner.machines.rename(machines[0], "token-renamed"))
                for machine in machines:
                    marker = machine.encode()
                    path = "/tmp/machine-token-marker"
                    script.fs.write(machine, path, marker, size=len(marker), sha256=sha256(marker).hexdigest())
                    _, actual = command(script, machine, ["/bin/cat", path])
                    check.assertEqual(actual, marker)
                    check.assertEqual(b"".join(script.fs.read(machine, path)), marker)
                with check.assertRaises(PlatformError) as denied:
                    script.machines.delete(machines[0])
                check.assertEqual((denied.exception.status, denied.exception.code), (403, "PERMISSION_DENIED"))
            with check.assertRaises(PlatformError) as revoked:
                script.machines.get(machines[1])
            check.assertEqual(revoked.exception.status, 401)
        print("External script used both permitted machines after rename; deletion denied and token revoked", flush=True)


def run_sdk_checks(args, selected, platform, keys):
    expiry = (datetime.now(timezone.utc) + timedelta(minutes=30)).isoformat()
    grant = platform.change("tokens", "sdk-fixture-token", {
        "label": "Isolated SDK KVM fixture", "scope": {"access": "manage"}, "expires_at": expiry,
    }, status=200)
    ca = str(keys / "ca.pem")
    env = {
        **os.environ,
        "SDK_TEST_ORIGIN": platform.origin,
        "SDK_TEST_TOKEN": grant["token"],
        "SDK_TEST_APPS_DOMAIN": platform.gateway["apps_domain"],
        "SDK_TEST_INGRESS_ORIGIN": platform.origin,
        "SDK_TEST_TEMPLATE_ID": "t_system",
        "SSL_CERT_FILE": ca,
        "NODE_EXTRA_CA_CERTS": ca,
        "NO_PROXY": "127.0.0.1,localhost",
        "no_proxy": "127.0.0.1,localhost",
    }
    if "desktop" in selected and args.websockets_wheel:
        dependencies = platform.root / "python-tunnel"
        subprocess.run([sys.executable, "-m", "pip", "install", "--no-index", "--no-deps",
                        "--no-cache-dir", "--disable-pip-version-check", "--target", dependencies,
                        args.websockets_wheel], check=True)
        env["PYTHONPATH"] = os.pathsep.join(filter(None, (str(dependencies), env.get("PYTHONPATH"))))

    with Client(platform.origin, grant["token"], verify=platform.tls[2]) as client, ExitStack() as cleanup:
        cleanup.callback(client.tokens.revoke, grant["token_id"], grant["revision"])
        if "workflows" in selected:
            with ExitStack() as snapshot:
                identifier = fixed_snapshot(client, snapshot)
                workflow_env = {**env, "SDK_TEST_SNAPSHOT": identifier}
                print(f"SDK fixed VM snapshot {identifier}", flush=True)
                run_check([sys.executable, TESTS / "sdk_workflows_live.py"], workflow_env, timeout=900)
                run_check([args.node, TESTS / "sdk-workflows-live.mjs"], workflow_env, timeout=900)
        if "file-errors" in selected:
            check_file_errors(args, client, platform, env)
        if "machine-token" in selected:
            check_machine_token(client, platform)
        if "grpc" in selected:
            with ExitStack() as guest:
                machine = create(client, guest, "grpc-client")
                run_check([args.grpc_test, "-test.run=^TestPublicGRPCLiveGuest$", "-test.v"], {
                    **os.environ, "GRPC_TEST_ADDRESS": urlsplit(platform.origin).netloc,
                    "GRPC_TEST_MACHINE": machine, "GRPC_TEST_CA": ca, "GRPC_TEST_TOKEN": grant["token"],
                }, timeout=120)
        if "labels" in selected:
            check_labels(args, client, env)
        if "workers" in selected:
            worker_env = {
                **env, "SDK_TEST_WORKERD_LIVE": "1", "SDK_TEST_WORKERD": str(args.workerd),
                "WORKERD_ESBUILD": str(args.esbuild), "SDK_TEST_WORKERD_PLATFORM_CIDR": "127.0.0.1/32",
                "SDK_TEST_WORKERD_PLATFORM_CA": ca, "SANDBOX_URL": platform.origin,
                "SANDBOX_TOKEN": grant["token"], "SANDBOX_TEMPLATE_ID": "t_system",
                "SDK_SMOKE_KEY": secrets.token_urlsafe(24),
            }
            run_check([args.node, "--test", "--test-name-pattern=isolated platform",
                       ROOT / "sdk/typescript/test/cloudflare-worker.test.mjs"], worker_env, timeout=500)
        if "desktop" in selected:
            with ExitStack() as desktop:
                machine = create(client, desktop, "sdk-desktop-" + secrets.token_hex(4), memory=1536)
                vnc, = [svc for svc in client.services.list(machine) if svc["protocol"] == "vnc" and svc["guest_port"] == 5900]
                assert vnc["enabled"] and not vnc.get("public_host") and not vnc.get("public_port"), vnc
                desktop_env = {**env, "SDK_TEST_DESKTOP_MACHINE": machine}
                run_check([sys.executable, TESTS / "sdk_computer_live.py"], desktop_env, timeout=180)
                run_check([args.node, TESTS / "sdk-computer-live.mjs"], desktop_env, timeout=180)
        assert list(client.machines.list()) == [], "the isolated fixture still has machines"
        print("SDK isolated fixture has no remaining machines", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "platformd", "system-image", "node"):
        parser.add_argument("--" + name, type=Path, required=True)
    for name in ("workerd", "esbuild", "websockets-wheel", "grpc-test"):
        parser.add_argument("--" + name, type=Path)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--case", choices=(*CASES, "grpc", "organization-members"), action="append")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    for name, value in vars(args).items():
        if isinstance(value, Path):
            setattr(args, name, value.resolve(strict=True))
    selected = args.case or CASES
    if "grpc" in selected and not args.grpc_test:
        parser.error("grpc requires the candidate platformapi Go test binary via --grpc-test")
    if "workers" in selected and not (args.workerd and args.esbuild):
        parser.error("workers requires --workerd and --esbuild")
    if "desktop" in selected and args.websockets_wheel:
        if not (args.websockets_wheel.name.startswith("websockets-15.0.1-") and args.websockets_wheel.suffix == ".whl"):
            parser.error("--websockets-wheel requires the pinned websockets 15.0.1 wheel")
    elif "desktop" in selected:
        try:
            installed = version("websockets")
        except PackageNotFoundError:
            installed = None
        if installed != "15.0.1":
            parser.error("desktop requires websockets 15.0.1 or --websockets-wheel")
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires root and KVM")
    if not args.isolated:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--net", "--",
                              sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"])

    def interrupted(signum, _frame):
        raise SystemExit(128 + signum)

    signal.signal(signal.SIGTERM, interrupted)
    with tempfile.TemporaryDirectory(dir=args.work_dir, prefix="sdk-kvm-") as directory, ExitStack() as cleanup:
        root = Path(directory)
        root.chmod(0o755)
        slice_name = f"smolvmsdk{os.getpid()}_{secrets.token_hex(3)}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        slice_name, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        cleanup.callback(subprocess.run, ["systemctl", "stop", slice_name], check=True)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = slice_name
        keys, tls, gateway = tls_setup(root)
        platform = Platform(args, root, cleanup, (NETWORK,), use_installation=True, tls=tls, gateway=gateway,
                            default_network=NETWORK["network_id"],
                            desktop_profile="computer-use-v1" if "desktop" in selected else None)
        try:
            platform.start()
            if "organization-members" in selected:
                check_organization_members(platform)
            sdk_cases = [case for case in selected if case != "organization-members"]
            if sdk_cases:
                run_sdk_checks(args, sdk_cases, platform, keys)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                log = root / name
                if log.exists():
                    print(name, log.read_text(errors="replace")[-3000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
