#!/usr/bin/env python3
"""Verify the pinned Rex release in a disposable root KVM Guest."""

import argparse
from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from managed_system_vsock import Platform, digest


REX_SCENARIO = r"""
set -eu
umask 077
fixture=$(mktemp -d /run/m05-rex.XXXXXX)
binary=/usr/local/bin/m05-rex
socket=unix://$fixture/rex.sock
touch "$fixture/init.lua"
"$binary" server run --listen "$socket" --state-dir "$fixture/state" \
    --config "$fixture/init.lua" --restore=false > "$fixture/server.log" 2>&1 &
server=$!
trap 'kill "$server" 2>/dev/null || true; wait "$server" 2>/dev/null || true' EXIT
rex() { "$binary" --autostart=false --server "$socket" "$@"; }

for attempt in $(seq 1 50); do
    if rex api call server.version > "$fixture/version.json" 2>/dev/null; then break; fi
    sleep 0.1
done
test -s "$fixture/version.json" || { cat "$fixture/server.log" >&2; exit 1; }
cat "$fixture/version.json"

rex new --json --keep-open --shell=none M05-root -- /bin/sh -ec '
    id -u > "$1/started"
    while test ! -f "$1/resume"; do sleep 0.1; done
    printf "m05-rex-root-%s\n" "$(id -u)" | tee "$1/finished"
' m05 "$fixture"
rex api call -s M05-root session.attach
rex api call -s M05-root session.detach
for attempt in $(seq 1 50); do
    if test -s "$fixture/started"; then break; fi
    sleep 0.1
done
test "$(cat "$fixture/started")" = 0
touch "$fixture/resume"
for attempt in $(seq 1 50); do
    if test -s "$fixture/finished"; then break; fi
    sleep 0.1
done
test "$(cat "$fixture/finished")" = m05-rex-root-0

rex api call -s M05-root session.attach
rex capture -s M05-root --trim | sed -n '/m05-rex-root-0/p'
"""


def copy_image(image, target):
    subprocess.run(["cp", "--reflink=auto", "--sparse=always", image, target], check=True)
    subprocess.run(["chmod", "u+w", target], check=True)


def inject_binary(target, binary, destination):
    subprocess.run(["debugfs", "-w", "-R", f'write "{binary}" {destination}', target], check=True)
    subprocess.run(["debugfs", "-w", "-R", f"set_inode_field {destination} mode 0100755", target], check=True)
    stat = subprocess.check_output(["debugfs", "-R", f"stat {destination}", target], text=True)
    assert "Mode:  0755" in stat and f"Size: {binary.stat().st_size}" in stat, stat


def exercise(platform):
    accepted = platform.change("machines", "m05-rex-create", {
        "template_id": "t_system", "name": "M05 Rex root fixture", "boot_mode": "system",
        "runtime_instance_id": platform.serve_id, "start": True,
        "resources": {"cpu_count": 1, "memory_mib": 768},
    })
    machine = platform.complete(accepted)["machine_id"]
    view, execution = platform.context(machine)
    output = platform.guest(execution, ["/bin/sh", "-ec", REX_SCENARIO]).decode()
    decoder = json.JSONDecoder()
    replies = []
    for _ in range(5):
        output = output.lstrip()
        reply, end = decoder.raw_decode(output)
        replies.append(reply)
        output = output[end:]
    version, created, attached, detached, reattached = replies
    assert version["rex_version"] == "0.1.0-preview.23" and version["api_revision"] == 19, version
    assert version["commit"] == "c67cc2d0c88ecc86f5d751079b809dd9e9047636", version
    first, second = attached["view"], reattached["view"]
    assert first["session_id"] == second["session_id"] and detached == {}, output
    pane = first["windows"][0]["focused_block_id"]
    assert pane and pane == second["windows"][0]["focused_block_id"], output
    assert "m05-rex-root-0" in output.splitlines(), output
    stopped = platform.change(f"machines/{machine}/stop", "m05-rex-stop", {}, view)
    platform.complete(stopped)
    view = platform.app(f"machines/{machine}")
    removed = platform.change(f"machines/{machine}", "m05-rex-delete", {}, view, method="DELETE")
    platform.complete(removed)
    assert not platform.app("machines")["items"]
    print(json.dumps({
        "bundle": platform.bundle_id, "fixture_image": digest(platform.args.system_image),
        "rex": version, "rex_session": first["session_id"], "rex_created": created,
        "rex_block": pane, "guest_output": output.strip(), "machine": machine,
        "create_operation": accepted["operation_id"], "delete_operation": removed["operation_id"],
    }), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("bundle", "system-image", "platformd", "rex"):
        parser.add_argument("--" + name, required=True, type=lambda value: Path(value).resolve(strict=True))
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    parser.add_argument("--isolated", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    if os.geteuid() != 0 or not Path("/dev/kvm").exists():
        parser.error("requires KVM and privileges to create private mount and network namespaces")
    if not args.isolated:
        subprocess.run(["unshare", "--mount", "--propagation", "private", "--net", "--",
                        sys.executable, "-B", __file__, *sys.argv[1:], "--isolated"], check=True)
        return
    with tempfile.TemporaryDirectory(prefix="m05-rex-", dir=args.work_dir) as directory, ExitStack() as cleanup:
        root = Path(directory)
        root.chmod(0o755)
        image = root / "rex-system.ext4"
        copy_image(args.system_image, image)
        inject_binary(image, args.rex, "/usr/local/bin/m05-rex")
        args.system_image = image
        platform = Platform(args, root, cleanup, use_installation=True)
        try:
            platform.start()
            exercise(platform)
        except Exception:
            for name in ("platform.log", "serve.log", "worker.log"):
                log = root / name
                if log.exists():
                    print(name, log.read_text(errors="replace")[-3000:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
