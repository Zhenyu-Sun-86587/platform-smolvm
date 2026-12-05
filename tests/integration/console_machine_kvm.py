#!/usr/bin/env python3
"""Run the production console against a dedicated System guest and private VNC service."""
import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from managed_system_vsock import Platform, wait_for
from volume_product_kvm import Product


def run(args, root, stack):
    network = dict(network_id="console-net", route_domain_id="console-test", cidr="10.64.42.0/24")
    desktop_link = args.suite == "desktop-link"
    platform = Platform(args, root, stack, (network,), state_tmpfs=args.state_tmpfs, use_installation=True,
                        default_network=network["network_id"] if desktop_link else None,
                        desktop_profile="computer-use-v1" if desktop_link else None)
    password = os.urandom(24).hex()
    platform.start(owner_password=password)

    def browser(scenario, *arguments):
        # Pass the ephemeral owner password through stdin. Logs contain only assertions and receipts.
        child = subprocess.run([args.node, Path(__file__).with_name("console-machine.mjs"), scenario,
                                platform.origin, *arguments], input=password, text=True,
                               stdout=subprocess.PIPE, timeout=240, env={
                                   **os.environ,
                                   **({"CONSOLE_DIST": str(args.web_dist)} if args.web_dist else {}),
                                   "CHROMIUM": str(args.chromium), "PLAYWRIGHT_CORE": str(args.playwright_core),
                                   **({"CONSOLE_EVIDENCE": str(args.evidence_dir)} if args.evidence_dir else {}),
                                   **({"LD_LIBRARY_PATH": str(args.chromium_library_dir)} if args.chromium_library_dir else {}),
                               })
        if child.stdout:
            print(child.stdout.rstrip(), flush=True)
        child.check_returncode()
        return json.loads(child.stdout.splitlines()[-1])

    if args.suite == "suggest-name":
        result = browser("suggest-name", platform.serve_id)
        assert platform.app("machines/" + result["machine_id"])["name"] == result["entered"], result
        return

    if desktop_link:
        from datetime import datetime, timedelta, timezone
        import secrets

        from sandbox_platform import Client
        from sdk_workflows_kvm import create

        expires_at = (datetime.now(timezone.utc) + timedelta(minutes=15)).isoformat()
        receipt = platform.change("tokens", "console-desktop-link-sdk", {
            "label": "Console desktop-link fixture", "scope": {"access": "manage"}, "expires_at": expires_at,
        }, status=200)
        with Client(platform.origin, receipt["token"]) as client, ExitStack() as cleanup:
            cleanup.callback(client.tokens.revoke, receipt["token_id"], receipt["revision"])
            machine = create(client, cleanup, "console-desktop-" + secrets.token_hex(4), memory=1536)
            service, = [svc for svc in client.services.list(machine) if svc["protocol"] == "vnc"]
            assert service["guest_port"] == 5900 and service["enabled"] and not service.get("public_host"), service
            from_sdk = client.machines.get(machine)
            assert from_sdk["machine_id"] == machine
            link = from_sdk["desktop_url"]
            assert link == f"{platform.origin}/#/desktop/{machine}", link
            assert client.machines.get(machine)["desktop_url"] == link
            browser("desktop-link", machine, link)
        assert not platform.app("machines")["items"]
        print("Desktop link fixture deleted its machine and revoked the SDK token", flush=True)
        return

    catalog_path = root / "templates.json"
    templates = json.loads(catalog_path.read_text())
    source = templates[0]
    templates.append({**source, "template_id": "t_console_desktop", "name": "Console desktop",
                      "spec": {**source["spec"], "desktop_profile": "software-vnc-v1"}})
    catalog_path.write_text(json.dumps(templates))
    platform.restart()

    if args.suite in ("data-disk", "all"):
        created = browser("data-disk", platform.serve_id)
        product = Product(platform)
        machine = "machines/" + created["machine_id"]
        execution = product.execution(machine)
        device, _ = product.disks(execution)[created["volume_id"]]
        size = int(platform.guest(execution, ["/usr/sbin/blockdev", "--getsize64", device]))
        assert size == created["capacity_bytes"], (device, size, created)
        print(f"Guest verified {size} bytes on {device}", flush=True)
        if args.suite == "data-disk":
            return
        product.stop(machine, execution)

    created = browser("create", platform.serve_id, network["network_id"])
    machine = created["machine_id"]
    accepted = platform.complete(dict(operation_id=created["operation_id"]))
    assert accepted["machine_id"] == machine and accepted["state"] == "succeeded"
    view, execution = platform.context(machine)
    wait_for(lambda: platform.guest(execution, ["/bin/cat", "/proc/1/comm"]) == b"systemd\n",
             retry=(OSError, RuntimeError))
    failed = []
    for suite in ("guest", "observe", "terminal-backup"):
        if args.suite in (suite, "all"):
            try:
                browser(suite, machine)
            except subprocess.CalledProcessError:
                if args.suite != "all":
                    raise
                failed.append(suite)
    if args.suite in ("guest", "observe", "terminal-backup"):
        assert platform.context(machine)[1] == execution
        print(json.dumps(dict(bundle=platform.bundle_id, execution_epoch=execution["execution_epoch"],
                              suite=args.suite)), flush=True)
        return

    # The Debian desktop image includes Xvfb and x11vnc. Use the private network in this namespace.
    start = ("set -e\nXvfb :5 -screen 0 800x480x24 -nolisten tcp &\n"
             "for i in $(seq 1 60); do test ! -S /tmp/.X11-unix/X5 || break; sleep .1; done\n"
             "exec x11vnc -display :5 -rfbport 5900 -forever -shared -nopw")
    platform.guest(execution, ["/usr/bin/systemd-run", "--unit=console-vnc", "/bin/sh", "-c", start])
    wait_for(lambda: platform.guest(execution, ["/bin/sh", "-c", "ss -ltn | grep -q ':5900 '"]) == b"",
             retry=(OSError, RuntimeError, AssertionError), timeout=25)
    source = "machines/" + machine
    service_op = platform.change(source + "/services", "create-console-vnc",
                                 dict(name="Test desktop", protocol="vnc", guest_port=5900),
                                 machine=platform.app(source))
    service = platform.complete(service_op)["result"]["service_id"]
    target = platform.app("services/" + service)
    assert target["protocol"] == "vnc" and not target.get("public_port")
    browser("desktop", machine)
    assert platform.context(machine)[1] == execution
    print(json.dumps(dict(bundle=platform.bundle_id, binding_generation=view["binding_generation"],
                          execution_epoch=execution["execution_epoch"], console="verified")), flush=True)
    if failed:
        raise RuntimeError("Browser suites failed: " + ", ".join(failed))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for flag in ("--platformd", "--bundle", "--system-image", "--node", "--chromium", "--playwright-core"):
        parser.add_argument(flag, type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--web-dist", type=lambda value: Path(value).resolve(strict=True),
                        help="Override the embedded UI with local production assets at the same origin")
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--state-tmpfs", action="store_true", help="Use private in-memory registry state")
    parser.add_argument("--chromium-library-dir", type=Path)
    parser.add_argument("--evidence-dir", type=lambda value: Path(value).resolve(strict=True),
                        help="Existing directory for screenshots from the disposable guest")
    parser.add_argument("--suite", choices=["guest", "terminal-backup", "desktop", "desktop-link", "observe", "data-disk", "suggest-name", "all"], default="all",
                        help="The desktop check requires an image with Xvfb and x11vnc installed")
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--",
                        sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(dir=args.work_dir, prefix="console-kvm-") as folder, ExitStack() as stack:
        root = Path(folder)
        root.chmod(0o755)
        unit = f"smolvmconsole{os.getpid()}_{os.urandom(4).hex()}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        unit, "fail", "1", "MemoryAccounting", "b", "true", "0"],
                       check=True, stdout=subprocess.DEVNULL)
        stack.callback(subprocess.run, ["systemctl", "stop", unit], check=False)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        run(args, root, stack)


if __name__ == "__main__":
    main()
