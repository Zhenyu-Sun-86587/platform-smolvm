#!/usr/bin/env python3
"""Exercise the public System file v2 API against an isolated KVM guest."""

import argparse
import base64
from contextlib import ExitStack, closing
from datetime import datetime, timedelta, timezone
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from urllib.parse import urlencode

from authorized_services_kvm import NETWORK, machine as network_machine
from guest_automatic_identity_kvm import guest_request
from managed_system_vsock import Platform, wait_for
from polish_file_fence import check_file_fence, isolated_namespaces


SIZE = 128 << 20
ROOT = "/root/m08 files"
BLOCK = bytes(range(256)) * 4096


class Files:
    def __init__(self, platform, machine):
        self.platform = platform
        self.machine_route = "machines/" + machine
        self.route = self.machine_route + "/files/v2"

    def location(self, action, **query):
        return "/v1/" + self.route + "/" + action + ("?" + urlencode(query) if query else "")

    def headers(self, key=None, **extra):
        result = {"Origin": self.platform.origin, "Cookie": self.platform.cookie,
                  "X-CSRF-Token": self.platform.csrf, **extra}
        if key is not None:
            current = self.platform.app(self.machine_route)
            result.update({"Idempotency-Key": key, "If-Control-Epoch": self.platform.epoch,
                           "If-Match": f'"{current["revision"]}"'})
        return result

    def json(self, action, method="GET", payload=None, key=None, **query):
        with closing(self.platform.api_connection(timeout=35)) as connection:
            body = json.dumps(payload) if payload is not None else None
            connection.request(method, self.location(action, **query), body,
                               self.headers(key, **{"Content-Type": "application/json"}))
            with connection.getresponse() as response:
                data = response.read()
                return response.status, json.loads(data)

    def operation(self, name, path=None, **detail):
        body = {"operation": name, **detail}
        if path is not None:
            body["path"] = path
        return self.json("operations", "POST", body, "m08-" + os.urandom(8).hex())

    def download(self, action="read", **query):
        with closing(self.platform.api_connection(timeout=45)) as connection:
            connection.request("GET", self.location(action, **query), headers=self.headers())
            with connection.getresponse() as response:
                assert response.status == 200, (response.status, response.read())
                digest = hashlib.sha256()
                size = 0
                while data := response.read(1 << 20):
                    digest.update(data)
                    size += len(data)
        return size, digest.hexdigest()

    def begin_write(self, connection, key, path, expected, size):
        connection.putrequest("PUT", self.location("write", path=path, overwrite="replace"))
        headers = self.headers(key, **{"Content-Type": "application/octet-stream", "Content-Length": str(size),
                                    "X-File-Size": str(size), "X-Content-SHA256": expected})
        for name, value in headers.items():
            connection.putheader(name, value)
        connection.endheaders()


def success(status, body):
    assert 200 <= status < 300, (status, body)
    return body


def test_live(platform, files, execution):
    caps = success(*files.json("capabilities"))
    assert caps.get("version") == 2, caps
    platform.guest(execution, ["/bin/sh", "-ec", r'''
        mkdir -p "$1/source/sub" "$1/target/source" "$1/delete/sub"
        printf 'hello\000\377' > "$1/source/space name"
        : > "$1/source/empty"
        printf raw > "$1/source/$(printf 'name\377')"
        ln -s 'space name' "$1/source/link"
        ln "$1/source/space name" "$1/source/hard"
        ln -s ../source "$1/delete/keep-source"
        mkfifo "$1/fifo"
        printf existing > "$1/target/original"
        printf obsolete > "$1/target/source/old"
        ''', "fixture", ROOT])
    raw = base64.b64encode(os.fsencode(ROOT) + b"/source/name\xff").decode()
    listing = success(*files.json("list", path=ROOT + "/source", cursor=""))
    assert any(item["path_bytes"] == raw for item in listing["items"]), listing
    assert files.download(path_bytes=raw) == (3, hashlib.sha256(b"raw").hexdigest())
    assert files.download(path=ROOT + "/source/link") == (7, hashlib.sha256(b"hello\0\xff").hexdigest())
    assert files.download(path=ROOT + "/source/empty")[0] == 0
    for name, code in (("fifo", "FILE_SPECIAL_TYPE"), ("source", "FILE_IS_DIRECTORY")):
        try:
            with closing(platform.api_connection(timeout=8)) as connection:
                connection.request("GET", files.location("read", path=ROOT + "/" + name), headers=files.headers())
                with connection.getresponse() as response:
                    assert response.status >= 400 and json.loads(response.read())["error"]["code"] == code, name
        except TimeoutError as error:
            print(f"M08 timed out reading {name}", flush=True)
            details = platform.guest(execution, ["/bin/sh", "-c", '''
                pid=$(systemctl show -p MainPID --value smolvm-agent)
                for task in /proc/"$pid"/task/*; do
                    test -d "$task" || continue
                    cat "$task/status" 2>/dev/null | sed -n '1,4p'
                    cat "$task/wchan" "$task/syscall" 2>/dev/null
                    echo
                done
                journalctl -u smolvm-agent -n 10 --no-pager
                '''])
            raise RuntimeError(f"Timed out reading {name}\n{details.decode(errors='replace')}") from error
    status, collision = files.operation("copy", ROOT + "/source", destination=ROOT + "/target/source", recursive=True)
    assert status == 409, (status, collision)
    success(*files.operation("copy", ROOT + "/source", destination=ROOT + "/target/source",
                             recursive=True, overwrite="replace"))
    success(*files.operation("rename", destination=ROOT + "/source/renamed", path_bytes=raw))
    success(*files.operation("remove", ROOT + "/delete", recursive=True))
    assert platform.guest(execution, ["/bin/sh", "-ec", '''
        test ! -e "$1/delete" && test -f "$1/source/renamed"
        test -f "$1/target/source/space name" && test ! -e "$1/target/source/old"
        ''', "effect", ROOT]) == b""
    print("M08 KVM: byte paths, named links, typed special-file failures, collision and CRUD effects", flush=True)

    expected = hashlib.sha256()
    for _ in range(SIZE // len(BLOCK)):
        expected.update(BLOCK)
    digest = expected.hexdigest()
    key = "m08-roundtrip"
    target = ROOT + "/target/128MiB"
    with closing(platform.api_connection(timeout=90)) as connection:
        files.begin_write(connection, key, target, digest, SIZE)
        for _ in range(SIZE // len(BLOCK)):
            connection.send(BLOCK)
        with connection.getresponse() as response:
            receipt = success(response.status, json.loads(response.read()))
    assert (receipt["state"], receipt["bytes"], receipt["sha256"]) == ("completed", SIZE, digest), receipt
    assert files.download(path=target) == (SIZE, digest)
    assert files.download(path=target, offset=253, length=7) == (7, hashlib.sha256(b"\xfd\xfe\xff\0\1\2\3").hexdigest())
    assert success(*files.json("transfers/" + receipt["id"]))["state"] == "completed"
    print(f"M08 KVM: 128 MiB streamed roundtrip sha256:{digest} and unaligned range", flush=True)

    key = "m08-cancel-while-streaming"
    original = ROOT + "/target/original"
    with closing(platform.api_connection(timeout=45)) as connection:
        files.begin_write(connection, key, original, digest, SIZE)
        connection.send(BLOCK)

        def running_transfer():
            status, result = files.json("transfers/" + key)
            return result if status == 200 and result["state"] == "running" else None

        wait_for(running_transfer, timeout=15)
        success(*files.json("transfers/" + key, "DELETE", key="m08-cancel-request"))
        cancelled = wait_for(lambda: (receipt if (receipt := success(*files.json("transfers/" + key)))["state"] == "cancelled" else None), timeout=20)
    assert cancelled["state"] == "cancelled"
    assert files.download(path=original) == (8, hashlib.sha256(b"existing").hexdigest())
    print("M08 KVM: server cancellation preserves the existing destination and leaves a queryable receipt", flush=True)


def test_guest_authority(platform, target, execution, probe_binary):
    target_file = ROOT + "/guest-authority"
    platform.guest(execution, ["/bin/sh", "-ec", 'mkdir -p "$1"; printf raw > "$2"', "guest-authority", ROOT, target_file])

    def keep_running(machine):
        path = f"machines/{machine}"
        policy = platform.app(path + "/lifecycle")
        assert policy["supported"], policy
        platform.complete(platform.change(path, "m08-keep-running-" + machine, {
            "expected_policy_revision": policy["desired_revision"],
            "lifecycle_policy": {"keep_running": True, "auto_standby": False, "auto_hibernate": False},
        }, platform.app(path), method="PATCH"))

    keep_running(target)
    source, _, source_execution = network_machine(platform, "m08-file-caller", "native", light=True)
    keep_running(source)
    probe = platform.place_probe(source_execution, probe_binary)
    target_probe = platform.place_probe(execution, probe_binary)
    for ref in (source_execution, execution):
        wait_for((platform.relay_dir / (ref["incarnation_id"] + ".sock")).is_socket, timeout=20)
    platform.change("guest-grants", "m08-guest-files", {
        "source_machine_id": source, "target_machine_id": target, "action": "machine.files", "automatic": True,
        "expires_at": (datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat(),
        "maximum_uses": 12, "maximum_concurrent": 2,
    }, status=200)
    status, body = guest_request(platform, source_execution, probe, "POST", "guest/credential", body={
        "action": "machine.files", "target_machine_id": target,
    })
    assert status == 200, status
    token = json.loads(body)["token"]
    control_status, _ = guest_request(platform, source_execution, probe, "GET", "control", token=token)
    assert control_status == 200, ("M01 verifies the delegated credential", control_status)
    params = urlencode({"path": target_file})
    route = f"machines/{target}/files/v2/read?" + params
    capability_route = f"machines/{target}/files/v2/capabilities"
    actual = guest_request(platform, source_execution, probe, "GET", capability_route, token=token)
    assert actual[0] == 200 and json.loads(actual[1])["version"] == 2, actual
    status, _ = guest_request(platform, execution, target_probe, "GET", capability_route, token=token)
    assert status in (401, 403), status

    def replace_networks(machine, labels):
        endpoint = f"machines/{machine}/networks"
        rev = platform.app(endpoint)["policy_revision"]
        result = platform.app(endpoint, "PUT", {"networks": labels}, {
            "If-Control-Epoch": platform.epoch, "If-Match": f'"{rev}"',
            "Idempotency-Key": "m08-net-" + os.urandom(8).hex(),
        })
        assert result["status"] == "applied" and result["applied_revision"] == rev + 1, result

    replace_networks(source, ["m08"])
    for denied_route in (capability_route, route):
        status, _ = guest_request(platform, source_execution, probe, "GET", denied_route, token=token)
        assert status == 403, status
    replace_networks(target, ["m08"])
    actual = guest_request(platform, source_execution, probe, "GET", capability_route, token=token)
    assert actual[0] == 200 and json.loads(actual[1])["version"] == 2, actual
    print("M08 KVM: v2 relay rechecks M01 source proof and M11 labels for the issued credential", flush=True)
    actual = guest_request(platform, source_execution, probe, "GET", route, token=token)
    if actual != (200, b"raw"):
        baseline = guest_request(platform, source_execution, probe, "GET", f"machines/{target}/files?" + params, token=token)
        raise AssertionError(("authorized v2 read", actual, "same proof v1 read", baseline))
    print("M08 KVM: authorized Guest v2 file data read completed", flush=True)


def test_browser(platform, files, machine, execution, browser):
    source, target = ROOT + "/web source", ROOT + "/web target"
    platform.guest(execution, ["/bin/sh", "-ec", '''
        mkdir -p "$1" "$2"
        printf new-alpha > "$1/alpha"
        printf beta > "$1/beta"
        printf move > "$1/move-me"
        printf old-alpha > "$2/alpha"
        printf old-web-content > "$2/cancel.bin"
        ''', "browser", source, target])
    scratch = platform.root / "browser"
    drop = scratch / "drop-tree"
    (drop / "sub").mkdir(parents=True)
    (drop / "sub/content.txt").write_text("from Chromium\n")
    completed_file = scratch / "accepted.txt"
    completed_file.write_text("accepted before cancellation\n")
    local_file = scratch / "cancel.bin"
    with local_file.open("wb") as handle:
        handle.truncate(32 << 20)
    node, chromium, chromium_libs = browser
    script = Path(__file__).with_name("m08_files_browser.mjs")
    subprocess.run([node, script, chromium, chromium_libs, scratch], input=json.dumps({
        "origin": platform.origin, "cookie": platform.cookie, "machine": machine, "source": source, "target": target,
        "dropDirectory": str(drop), "completedFile": str(completed_file), "cancelFile": str(local_file),
    }), text=True, check=True, timeout=130)
    for path, content in ((target + "/alpha", b"new-alpha"), (target + "/beta", b"beta"),
                          (target + "/move-me", b"move"), (target + "/drop-tree/sub/content.txt", b"from Chromium\n"),
                          (target + "/accepted.txt", b"accepted before cancellation\n"),
                          (target + "/cancel.bin", b"old-web-content")):
        assert files.download(path=path) == (len(content), hashlib.sha256(content).hexdigest()), path
    assert success(*files.json("exists", path=source + "/move-me")) == {"exists": False}


def test_saved_reader_pending(platform, files):
    for action in ("list", "read"):
        status, result = files.json(action, path=ROOT, view="saved", view_id="capture-absent")
        assert status >= 400 and ("UNSUPPORTED" in json.dumps(result) or "UNAVAILABLE" in json.dumps(result)), result
    assert platform.app(files.machine_route)["power_state"] == "stopped"
    print("M08 KVM: pending saved reader reports unavailable and leaves the Guest stopped", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for key in ("bundle", "platformd", "system-image", "work-dir"):
        parser.add_argument("--" + key, required=True, type=lambda value: Path(value).resolve())
    parser.add_argument("--probe", type=lambda value: Path(value).resolve(), help="Guest relay probe for M01/M11 checks")
    parser.add_argument("--browser", nargs=3, metavar=("NODE", "CHROMIUM", "CHROMIUM_LIBS"), help="run the live Chromium Web flow")
    parser.add_argument("--old-guest", action="store_true", help="check v1 compatibility with the retained Agent")
    parser.add_argument("--check", action="append", choices=("live", "authority", "fence", "browser"),
                        help="choose one or more independent checks for a focused run")
    args = parser.parse_args()
    if args.check and (("authority" in args.check and not args.probe) or ("browser" in args.check and not args.browser)):
        parser.error("the authority and browser checks require --probe and --browser respectively")
    if os.geteuid() or not Path("/dev/kvm").exists() or not Path("/run/smolvm-custom").is_dir():
        parser.error("fixture requires Linux root, KVM and pre-existing /run/smolvm-custom")
    isolated_namespaces(parser)
    with tempfile.TemporaryDirectory(dir=args.work_dir, prefix="m08-kvm-") as scratch, ExitStack() as stack:
        root = Path(scratch)
        subprocess.run(["mount", "-t", "tmpfs", "-o", "size=6G,mode=0755,nosuid,nodev", "tmpfs", root], check=True)
        stack.callback(subprocess.run, ["umount", "--lazy", root], check=True)
        unit = f"smolvmm08{os.getpid()}_{os.urandom(4).hex()}.slice"
        subprocess.run(["busctl", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
                        "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
                        unit, "fail", "1", "MemoryAccounting", "b", "true", "0"], check=True, stdout=subprocess.DEVNULL)
        stack.callback(subprocess.run, ["systemctl", "stop", unit], check=False)
        os.environ["SMOLVM_WORKER_SLICE_NAME"] = unit
        try:
            platform = Platform(args, root, stack, (NETWORK,) if args.probe else (), use_installation=True)
            platform.start()
            machine_id, _, _ = network_machine(platform, "M08 System files", "native" if args.probe else None)
            files = Files(platform, machine_id)
            platform.wait_capability(files.machine_route, "files.read")
            print(f"M08 KVM fixture Bundle {platform.bundle_id}", flush=True)
            if args.old_guest:
                caps = success(*files.json("capabilities"))
                assert caps.get("version") == 1, caps
                status, result = files.json("stat", path="/etc/hostname")
                assert status >= 400 and "UNSUPPORTED" in json.dumps(result), (status, result)
                with closing(platform.api_connection()) as connection:
                    connection.request("GET", "/v1/" + files.machine_route + "/files?path=/etc/hostname", headers=files.headers())
                    with connection.getresponse() as response:
                        assert response.status == 200 and response.read()
                print("M08 KVM: older Agent reports v2 unsupported and retains the v1 read route", flush=True)
            else:
                checks = args.check or ["live", "authority", "fence", "browser"]
                failures = []
                for check in checks:
                    try:
                        current_machine, current = platform.context(machine_id)
                        if check == "live":
                            test_live(platform, files, current)
                        elif check == "authority" and args.probe:
                            test_guest_authority(platform, machine_id, current, args.probe)
                        elif check == "fence":
                            check_file_fence(platform, files.machine_route, current_machine, current, v2=True,
                                             on_stopped=lambda: test_saved_reader_pending(platform, files))
                        elif check == "browser" and args.browser:
                            test_browser(platform, files, machine_id, current, args.browser)
                    except Exception as failure:
                        failures.append(failure)
                if failures:
                    raise ExceptionGroup("M08 KVM checks", failures)
        except BaseException:
            for name in ("platform.log", "worker.log", "serve.log"):
                log = root / name
                if log.exists():
                    print(f"{name}\n{log.read_text(errors='replace')[-4000:]}", file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
