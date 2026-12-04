#!/usr/bin/env python3
"""Restore a fixed archived OCI snapshot through the public Platform API."""

import argparse
from contextlib import ExitStack, closing
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
import secrets
import socket
from socketserver import StreamRequestHandler, UnixStreamServer
import struct
import subprocess
import sys
import tempfile
from threading import Thread
from urllib.parse import urlencode, urlsplit

from boxd_plan_cli_live import Fixture
from managed_system_vsock import Platform, UnixHTTPConnection, digest, request, wait_for
from official_files_j01 import VERSION, check_existing_file, stop_remaining_stock_guests, upload



def start_runtime_status(runtime, state, address, stack):
    # Same bounded read-only CLI query as packaging/systemd/read-runtime-status.
    # Here the Platform runs as this fixture's uid in a private namespace.
    class Status(StreamRequestHandler):
        def handle(self):
            credentials = self.connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, struct.calcsize("3i"))
            _, uid, _ = struct.unpack("3i", credentials)
            if uid != os.geteuid():
                return
            self.connection.settimeout(2)
            name = self.rfile.readline(39)
            if not re.fullmatch(rb"sbox_[0-9a-f]{32}\n", name):
                return
            machine = name.rstrip(b"\n").decode("ascii")
            result = subprocess.run([runtime / "smolvm", "machine", "status", "--json", "--name", machine],
                                    cwd=state, timeout=5, stdin=subprocess.DEVNULL, capture_output=True,
                                    env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "SMOLVM_DATA_DIR": str(state)})
            if result.returncode:
                print(f"Official status query for {machine} exited {result.returncode}", file=sys.stderr, flush=True)
                return
            report = json.loads(result.stdout)
            print(json.dumps({"official_status": {"name": report["name"], "state": report["state"],
                             "restart_policy": report["restart_policy"],
                             "binding": report.get("labels", {}).get("platform.binding")}}), flush=True)
            self.wfile.write(result.stdout)

    server = stack.enter_context(UnixStreamServer(str(address), Status))
    server_thread = Thread(target=server.serve_forever, daemon=True)
    server_thread.start()
    stack.callback(server.shutdown)
    address.chmod(0o600)


def start_platform(args, root, stack):
    root.chmod(0o755)
    for name in ("var-lib", "ipc", "platform", "official", "stock", "home", "silo-stage"):
        (root / name).mkdir()
    subprocess.run(["mount", "--bind", root / "var-lib", "/var/lib"], check=True)
    stack.callback(subprocess.run, ["umount", "--lazy", "/var/lib"], check=True)
    subprocess.run(["tar", "-xf", args.runtime_archive, "-C", root / "stock"], check=True)
    runtime = root / "stock" / f"smolvm-{VERSION}-linux-x86_64"
    stack.callback(stop_remaining_stock_guests, runtime / "smolvm-bin")
    password = secrets.token_urlsafe()
    secret = root / "owner-password"
    secret.touch(mode=0o600)
    secret.write_text(password + "\n")

    platform = Platform(args, root, stack)
    platform.env = {k: v for k, v in os.environ.items() if not k.startswith("SMOLVM_")}
    platform.env["SANDBOX_OWNER_PASSWORD_FILE"] = str(secret)
    serve = root / "ipc/official.sock"
    platform.spawn([runtime / "smolvm", "--state-dir", root / "official", "serve", "start",
                    "--listen", f"unix://{serve}", "--local-image-dir", args.image.parent,
                    "--guest-rollout-port", "37567", "--shutdown-grace", "0"], "official.log")
    health = wait_for(lambda: request(UnixHTTPConnection(serve), "GET", "/health")[0])
    assert health["version"] == VERSION, health
    status = root / "ipc/status.sock"
    start_runtime_status(runtime, root / "official", status, stack)
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        platform.port = reservation.getsockname()[1]
    platform.origin = f"http://127.0.0.1:{platform.port}"
    template = "t_managed_oci_archive"
    templates = root / "templates.json"
    templates.write_text(json.dumps([{
        "template_id": template, "name": "Managed archive fixture", "version": 1,
        "image_digest": digest(args.image), "guest_release": "v1",
        "spec": {"boot_mode": "oci", "local_image": args.image.name},
    }]))
    config = root / "platform.json"
    config.write_text(json.dumps({
        "version": 1, "state_dir": str(root / "platform"), "templates_file": str(templates),
        "api": {"listen": f"127.0.0.1:{platform.port}", "public_origin": platform.origin},
        "runtime": {"socket": str(serve), "status_socket": str(status), "data_dir": str(root / "official"),
                    "local_image_dir": str(args.image.parent)},
        "storage": {"silo": {"endpoint": args.silo, "region": "test-region", "bucket": "capture-bucket",
                             "prefix": "limited/archive", "address_style": "path", "version": "controlled",
                             "stage_dir": str(root / "silo-stage"), "access_key_id_env": "TEST_SILO_ACCESS",
                             "secret_access_key_env": "TEST_SILO_SECRET", "session_token_env": "TEST_SILO_TOKEN"}},
    }))
    platform.spawn([args.platformd, "--config", config], "platform.log")
    platform.login_owner(password)
    control = platform.app("control")
    assert control["runtime_ready"] and control["runtime_version"] == VERSION, control
    return platform, template


def gate(silo, method, phase, status, query=None):
    address = urlsplit(silo)
    path = "/_fixture/" + phase
    if query:
        path += "?" + urlencode(query)
    with closing(HTTPConnection(address.hostname, address.port, timeout=8)) as connection:
        connection.request(method, path)
        with connection.getresponse() as response:
            body = response.read()
            assert response.status == status, (path, response.status, body)
            return json.loads(body) if body else None


def exercise(platform, template, stack):
    args = platform.args
    token = platform.change("tokens", "archive-user-token", {
        "label": "Isolated archive fixture", "scope": {"access": "manage"},
    }, status=200)
    revoke = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": "archive-revoke-token",
              "If-Match": f'"{token["revision"]}"'}
    stack.callback(platform.app, "tokens/" + token["token_id"], "DELETE", {}, revoke)
    cliargs = argparse.Namespace(url=platform.origin, sandboxctl=args.sandboxctl, ca_file=None,
                                 token_env="SANDBOX_TOKEN", owner_password_env=None, denied_token_env=None)
    fixture = Fixture(cliargs, platform.root / "home", token=token["token"])
    snapshot_path = None

    def headers(key, revision=None):
        result = {"If-Control-Epoch": platform.epoch, "Idempotency-Key": key}
        if revision is not None:
            result["If-Match"] = f'"{revision}"'
        return result

    try:
        source_name = fixture.machine_name("archive-source")
        created = fixture.cli("--json", "new", source_name, "--template", template, "--boot-mode", "oci",
                              "--size", "1c0.5g", "--storage-gib", "2", "--overlay-gib", "2", "--no-connect")
        source_id = fixture.record_machine(source_name, created.stdout)
        source = f"machines/{source_id}"
        source_view = fixture.api.get(source)
        assert source_view["power_state"] == "running" and source_view["boot_mode"] == "oci", source_view
        guest_path = "/workspace/archive-witness.bin"
        endpoint = source + "/files?" + urlencode({"path": guest_path})
        payload = b"\x00\xffstored-before-archive\n" + secrets.token_bytes(24)
        upload(platform, endpoint, payload,
               {**headers("write-snapshot-source", source_view["revision"]), "Content-Type": "application/octet-stream"})

        alias = "sdk-fixed-archive"
        capture = platform.complete(platform.change(source + "/snapshots", "save-archive-source", {
            "name": alias, "staged": True, "capture_mode": "managed_tasks", "purpose": "clone",
        }, platform.app(source)))
        snap = capture["result"]["snapshot_id"]
        snapshot_path = f"snapshots/{snap}"
        local = fixture.api.get(snapshot_path)
        assert local["residency"] == "local" and local["task_content"] == "clean", local
        local_checkpoint = platform.root / "platform" / "artifacts" / snap / "runtime.checkpoint"
        assert local_checkpoint.is_file()
        archive, _, _ = fixture.api.request("POST", snapshot_path + "/archive", {},
                                           headers=headers("archive-fixed-source", local["revision"]), statuses=(202,))
        platform.complete(archive)
        remote = fixture.api.get(snapshot_path)
        assert remote["residency"] == "remote" and not local_checkpoint.exists(), remote
        assert remote["reader_id"] == "standalone:1.37.1:amd64:v1", remote

        # The restored content must come from this version, not the current source.
        revision = fixture.api.get(source)["revision"]
        upload(platform, endpoint, b"different after capture",
               {**headers("change-archive-source", revision), "Content-Type": "application/octet-stream"})
        target_name = fixture.machine_name("archive-target")
        restore = {"name": target_name, "from_snapshot": f"{alias}@{snap}"}
        original_key = "restore-fixed-archive"
        gate(args.silo, "POST", "arm", 204, {"digest": remote["closure_digest"]})
        try:
            first, _, _ = fixture.api.request("POST", "restores", restore,
                                              headers=headers(original_key), statuses=(409,))
            waiting = first["error"]
            assert waiting["code"] == "SNAPSHOT_RETRIEVING" and waiting["snapshot_id"] == snap, waiting
            assert waiting["retry"] == "poll_operation" and waiting["operation_id"], waiting
            transfer = waiting["operation_id"]
            wait_for(lambda: gate(args.silo, "GET", "state", 200)["manifest_reads"] > 0)
            for key in (original_key, "another-restore-request"):
                again, _, _ = fixture.api.request("POST", "restores", restore, headers=headers(key), statuses=(409,))
                assert again["error"]["code"] == "SNAPSHOT_RETRIEVING" and again["error"]["operation_id"] == transfer, again
            progress = fixture.api.get(f"operations/{transfer}/snapshot-transfer")
            assert progress["snapshot_id"] == snap and progress["direction"] == "unarchive", progress
            assert progress["state"] == "running" and fixture.find(target_name) is None, progress
        finally:
            gate(args.silo, "POST", "resume", 204)

        platform.complete({"operation_id": transfer})
        cached = fixture.api.get(snapshot_path)
        assert cached["residency"] == "both" and local_checkpoint.is_file(), cached
        assert gate(args.silo, "GET", "state", 200)["manifest_reads"] == 1
        progress = fixture.api.get(f"operations/{transfer}/snapshot-transfer")
        assert progress["state"] == "succeeded" and progress["bytes_transferred"] > 0, progress
        accepted, _, _ = fixture.api.request("POST", "restores", restore,
                                             headers=headers(original_key), statuses=(202,))
        restored = platform.complete(accepted)
        target = fixture.record_machine(target_name, json.dumps(restored))
        restored_view = fixture.api.get(f"machines/{target}")
        assert restored_view["power_state"] == "running" and restored_view["boot_mode"] == "oci", restored_view
        restored_path = f"machines/{target}/files?" + urlencode({"path": guest_path})
        check_existing_file(platform, f"machines/{target}", restored_path, Path(guest_path).name, payload)
        print(json.dumps({"case": "archive-retrieval", "runtime": VERSION, "snapshot": snap,
                          "unarchive": transfer, "bytes_transferred": progress["bytes_transferred"],
                          "restored_from": cached["closure_digest"], "file_sha256": hashlib.sha256(payload).hexdigest(),
                          "shared_retrieval": True, "original_restore_key_reused": True}), flush=True)
    finally:
        primary = sys.exception()
        try:
            fixture.cleanup()
            if snapshot_path:
                revision = fixture.api.get(snapshot_path)["revision"]
                removed, _, _ = fixture.api.request("DELETE", snapshot_path, {},
                                                    headers=headers("delete-fixed-archive", revision), statuses=(202,))
                platform.complete(removed)
                view, _, status = fixture.api.request("GET", snapshot_path, statuses=(200, 404))
                assert status == 404 or view["state"] == "deleted", view
        except Exception as error:
            if primary is None:
                raise
            primary.add_note(f"Archive fixture cleanup failed: {error}")
    print("Archive fixture machines and fixed snapshot reclaimed.", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("platformd", "sandboxctl", "runtime-archive", "image"):
        parser.add_argument("--" + name, type=lambda value: Path(value).resolve(strict=True), required=True)
    parser.add_argument("--silo", required=True)
    parser.add_argument("--work-dir", type=Path, default=Path("/var/tmp"))
    args = parser.parse_args()
    silo = urlsplit(args.silo)
    if silo.scheme != "http" or silo.hostname != "127.0.0.1" or not silo.port:
        parser.error("--silo must be the isolated loopback test endpoint")
    if not Path("/dev/kvm").exists() or os.geteuid() != 0:
        parser.error("requires root and KVM")
    for namespace in ("mnt", "net"):
        if os.readlink(f"/proc/self/ns/{namespace}") == os.readlink(f"/proc/1/ns/{namespace}"):
            parser.error("requires private mount and network namespaces")
    runtime_pin = Path(__file__).resolve().parents[2] / "packaging/runtime-manifest.json"
    pin = json.loads(runtime_pin.read_text())
    assert pin["version"] == VERSION and digest(args.runtime_archive) == "sha256:" + pin["sha256"]
    with tempfile.TemporaryDirectory(prefix="sdk-archive-", dir=args.work_dir) as directory:
        root = Path(directory)
        try:
            with ExitStack() as stack:
                platform, template = start_platform(args, root, stack)
                exercise(platform, template, stack)
        except BaseException:
            for name in ("official.log", "platform.log"):
                log = root / name
                if log.is_file():
                    print(name, log.read_text(errors="replace")[-3500:], file=sys.stderr)
            raise


if __name__ == "__main__":
    main()
