#!/usr/bin/env python3
"""Self-hosted deployment helper for Deepfork-smolvm (stdlib-only).

Handles RuntimeBundle/1 manifest generation, Worker IPC health & immutable
system image import, OpenSSL mTLS PKI + SPIFFE SAN certificates, platformd &
sandbox-node YAML generation, and Control Plane <-> Worker Node pairing.
"""

from __future__ import annotations

import argparse
import array
import hashlib
import http.client
import ipaddress
import json
import os
import secrets
import shutil
import socket
import sqlite3
import ssl
import subprocess
import sys
import tarfile
import tempfile
import time
from pathlib import Path
from typing import Any
from urllib.parse import urlparse


EXT = "/api/v1/runtime-ext/v1"


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def canonical_json(value: Any) -> str:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def dump_yaml(value: Any, indent: int = 0) -> str:
    """Render Python dicts/lists/scalars as clean human-readable YAML (valid YAML 1.2)."""
    pad = " " * indent
    if isinstance(value, dict):
        if not value:
            return "{}"
        lines: list[str] = []
        for k, v in value.items():
            key_str = str(k)
            if any(c in key_str for c in (":", " ", "#", "{", "}", "[", "]", '"', "'")):
                key_str = json.dumps(key_str)
            if isinstance(v, (dict, list)) and v:
                lines.append(f"{pad}{key_str}:")
                lines.append(dump_yaml(v, indent + 2))
            else:
                lines.append(f"{pad}{key_str}: {dump_yaml(v, 0)}")
        return "\n".join(lines)
    if isinstance(value, list):
        if not value:
            return "[]"
        lines = []
        for item in value:
            if isinstance(item, dict) and item:
                sub = dump_yaml(item, indent + 2).splitlines()
                first = sub[0].lstrip()
                lines.append(f"{pad}- {first}")
                lines.extend(sub[1:])
            elif isinstance(item, list) and item:
                lines.append(f"{pad}-")
                lines.append(dump_yaml(item, indent + 2))
            else:
                lines.append(f"{pad}- {dump_yaml(item, 0)}")
        return "\n".join(lines)
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return str(value)
    return json.dumps(str(value), ensure_ascii=False)


def load_yaml_or_json(path: Path) -> Any:
    raw = path.read_text(encoding="utf-8")
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        pass
    try:
        import yaml  # type: ignore
        return yaml.safe_load(raw)
    except ImportError:
        raise RuntimeError(
            f"Cannot parse non-JSON YAML file {path} without PyYAML; "
            "configs written by setup.sh use JSON-compatible YAML or install python3-yaml."
        )


def _install_file(src: Path, dst: Path, mode: int, owner_root: bool = False) -> None:
    dst.parent.mkdir(parents=True, exist_ok=True)
    tmp = dst.with_name(dst.name + ".new")
    shutil.copyfile(src, tmp)
    tmp.chmod(mode)
    if owner_root and os.geteuid() == 0:
        os.chown(tmp, 0, 0)
    tmp.replace(dst)


def resolve_artifacts(artifacts_dir: Path) -> dict[str, Path]:
    runtime_dir = artifacts_dir / "runtime" if (artifacts_dir / "runtime").is_dir() else artifacts_dir
    firmware_dir = artifacts_dir / "firmware" if (artifacts_dir / "firmware").is_dir() else artifacts_dir
    guest_dir = artifacts_dir / "guest" if (artifacts_dir / "guest").is_dir() else artifacts_dir
    lib_dir = artifacts_dir / "lib" if (artifacts_dir / "lib").is_dir() else artifacts_dir

    def find_first(*candidates: Path) -> Path | None:
        for p in candidates:
            if p.is_file():
                return p
        return None

    res: dict[str, Path] = {}
    mapping = {
        "platformd": [artifacts_dir / "platformd", artifacts_dir / "bin/platformd"],
        "sandbox_node": [artifacts_dir / "sandbox-node", artifacts_dir / "bin/sandbox-node"],
        "sandboxctl": [artifacts_dir / "sandboxctl", artifacts_dir / "bin/sandboxctl"],
        "smolvm": [runtime_dir / "smolvm", runtime_dir / "smolvm-bin", artifacts_dir / "smolvm"],
        "smolvm_resourced": [runtime_dir / "smolvm-resourced", artifacts_dir / "smolvm-resourced"],
        "libkrun": [artifacts_dir / "libkrun.so", lib_dir / "libkrun.so", lib_dir / "libkrun.so.2.0.0", lib_dir / "libkrun.so.2"],
        "libkrunfw": [firmware_dir / "libkrunfw.so", lib_dir / "libkrunfw.so", lib_dir / "libkrunfw.so.5.5.0", lib_dir / "libkrunfw.so.5"],
        "vmlinux": [firmware_dir / "vmlinux", guest_dir / "vmlinux"],
        "kernel_config": [firmware_dir / "kernel.config", guest_dir / "kernel.config"],
        "identity_helper": [guest_dir / "identity-helper", artifacts_dir / "identity-helper"],
        "system_debian_tar": [guest_dir / "system-debian.tar.gz", artifacts_dir / "system-debian.tar.gz"],
        "system_debian_ext4": [guest_dir / "system-debian.ext4", artifacts_dir / "system-debian.ext4"],
    }
    for key, candidates in mapping.items():
        found = find_first(*candidates)
        if found is not None:
            res[key] = found
    return res


def cmd_build_bundle(args: argparse.Namespace) -> None:
    artifacts_dir = Path(args.artifacts_dir).resolve()
    bundle_dir = Path(args.bundle_dir).resolve()
    paths = resolve_artifacts(artifacts_dir)

    required = ("smolvm", "smolvm_resourced", "libkrun", "libkrunfw", "identity_helper", "vmlinux", "kernel_config")
    missing = [k for k in required if k not in paths]
    if missing:
        raise SystemExit(f"Missing required worker runtime artifacts in {artifacts_dir}: {', '.join(missing)}")

    # The release bootstrap uses umask 077. Dedicated VMM UIDs must be
    # able to traverse the published bundle, including on a repair install.
    for directory in (bundle_dir, bundle_dir / "lib", bundle_dir / "guest"):
        directory.mkdir(parents=True, exist_ok=True)
        directory.chmod(0o755)

    # CRITICAL: smolvm-bin must be root-owned 0555 for 0ms executable digest cache & Kernel CoW
    _install_file(paths["smolvm"], bundle_dir / "smolvm-bin", 0o555, owner_root=True)
    _install_file(paths["smolvm_resourced"], bundle_dir / "smolvm-resourced", 0o555, owner_root=True)

    for name in ("libkrun.so", "libkrun.so.2", "libkrun.so.2.0.0"):
        _install_file(paths["libkrun"], bundle_dir / "lib" / name, 0o555, owner_root=True)
    for name in ("libkrunfw.so", "libkrunfw.so.5", "libkrunfw.so.5.5.0"):
        _install_file(paths["libkrunfw"], bundle_dir / "lib" / name, 0o555, owner_root=True)

    _install_file(paths["identity_helper"], bundle_dir / "guest/identity-helper", 0o555, owner_root=True)
    _install_file(paths["vmlinux"], bundle_dir / "guest/vmlinux", 0o444, owner_root=True)
    _install_file(paths["kernel_config"], bundle_dir / "guest/kernel.config", 0o444, owner_root=True)

    smolvm_sha = sha256_file(bundle_dir / "smolvm-bin")
    libkrun_sha = sha256_file(bundle_dir / "lib/libkrun.so")
    libkrunfw_sha = sha256_file(bundle_dir / "lib/libkrunfw.so")

    prov = bundle_dir / "lib/libkrun.provenance"
    prov_tmp = prov.with_suffix(".new")
    prov_tmp.write_text(f"libkrun={libkrun_sha[:40]}\nlibkrunfw={libkrunfw_sha[:40]}\n", encoding="utf-8")
    prov_tmp.chmod(0o444)
    if os.geteuid() == 0:
        os.chown(prov_tmp, 0, 0)
    prov_tmp.replace(prov)

    rel_files = [
        "smolvm-bin",
        "smolvm-resourced",
        "lib/libkrun.so",
        "lib/libkrun.so.2",
        "lib/libkrun.so.2.0.0",
        "lib/libkrunfw.so",
        "lib/libkrunfw.so.5",
        "lib/libkrunfw.so.5.5.0",
        "lib/libkrun.provenance",
        "guest/identity-helper",
        "guest/vmlinux",
        "guest/kernel.config",
    ]
    artifact_rows = []
    digests: dict[str, str] = {}
    for rel in rel_files:
        fpath = bundle_dir / rel
        h = sha256_file(fpath)
        digests[rel] = h
        artifact_rows.append({"path": rel, "sha256": h, "size": fpath.stat().st_size})

    state_reader_id = f"libkrun-portable-snapshot-v1:{smolvm_sha[:40]}:{libkrun_sha[:40]}"
    manifest: dict[str, Any] = {
        "schema": "RuntimeBundle/1",
        "platform": "linux-x86_64",
        "artifacts": artifact_rows,
        "contracts": {
            "state_reader_id": state_reader_id,
            "worker_resource": 1,
            "capture_control": 1,
            "statepoint": 1,
            "guest_identity": 1,
            "block_attachment": 1,
            "network_attachment": 1,
            "managed_block_launch": 1,
            "managed_parked_fork": 1,
            "managed_statepoint": 1,
            "lifecycle_policy": 1,
        },
        "guest": {
            "boot_profiles": ["oci-v1", "system-debian-v1"],
            "identity_helper_digest": "sha256:" + digests["guest/identity-helper"],
            "kernel_digest": "sha256:" + digests["guest/vmlinux"],
            "config_digest": "sha256:" + digests["guest/kernel.config"],
        },
        "sources": {
            "smolvm": {"commit": smolvm_sha[:40]},
            "libkrun": {"commit": libkrun_sha[:40]},
            "libkrunfw": {"commit": libkrunfw_sha[:40]},
        },
    }
    bundle_digest = "sha256:" + hashlib.sha256(canonical_json(manifest).encode("utf-8")).hexdigest()
    manifest["bundle_digest"] = bundle_digest

    manifest_path = bundle_dir / "runtime-bundle.json"
    tmp_manifest = manifest_path.with_suffix(".new")
    tmp_manifest.write_text(canonical_json(manifest), encoding="utf-8")
    tmp_manifest.chmod(0o444)
    if os.geteuid() == 0:
        os.chown(tmp_manifest, 0, 0)
    tmp_manifest.replace(manifest_path)

    print(json.dumps({
        "bundle_dir": str(bundle_dir),
        "manifest": str(manifest_path),
        "bundle_digest": bundle_digest,
        "state_reader_id": state_reader_id,
    }))


class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, socket_path: Path, timeout: int = 30) -> None:
        super().__init__("localhost", timeout=timeout)
        self.socket_path = str(socket_path)

    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.socket_path)


class WorkerFault(RuntimeError):
    def __init__(self, fault: dict[str, Any]) -> None:
        super().__init__(json.dumps(fault))
        self.code = fault["code"]


def worker_rpc(endpoint: Path, method: str, payload: dict[str, Any] | None = None, fd: int | None = None, **scope: Any) -> dict[str, Any]:
    packet: dict[str, Any] = {
        "protocol": "WorkerResource/1",
        "request_id": method,
        "method": method,
        "payload": payload or {},
        **scope,
    }
    rights = []
    if fd is not None:
        packet["fd_table"] = [{"index": 0, "role": "block_import", "resource_id": payload["resource_id"]}]  # type: ignore[index]
        rights = [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array.array("i", [fd]))]
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as conn:
        conn.settimeout(300)
        conn.connect(str(endpoint))
        conn.sendmsg([json.dumps(packet).encode("utf-8")], rights)
        raw = conn.recv(65536)
    resp = json.loads(raw)
    if "error" in resp:
        raise WorkerFault(resp["error"])
    return resp["result"]


def serve_get_json(serve_sock: Path, path: str) -> dict[str, Any]:
    conn = UnixHTTPConnection(serve_sock, timeout=15)
    try:
        conn.request("GET", EXT + path)
        resp = conn.getresponse()
        body = resp.read()
        if resp.status != 200:
            raise RuntimeError(f"GET {path} -> HTTP {resp.status}: {body.decode('utf-8', 'replace')}")
        return json.loads(body)
    finally:
        conn.close()


def cmd_complete_recovery(args: argparse.Namespace) -> None:
    worker_sock = Path(args.worker_sock)
    deadline = time.monotonic() + args.timeout
    last_err = "no response yet"
    while time.monotonic() < deadline:
        try:
            health = worker_rpc(worker_sock, "Health")
            state = health.get("state")
            if state == "ready":
                print(json.dumps({"state": "ready"}))
                return
            if state == "recovering" and health.get("broker_session_id"):
                try:
                    health = worker_rpc(
                        worker_sock,
                        "CompleteRecovery",
                        {"broker_session_id": health["broker_session_id"]},
                    )
                    if health.get("state") == "ready":
                        print(json.dumps({"state": "ready"}))
                        return
                except RuntimeError as exc:
                    # Unresolved executions still exist; let serve start to reconcile them.
                    if "E_RECOVERING" in str(exc):
                        print(json.dumps({"state": "recovering", "pending": str(exc)}))
                        return
                    last_err = str(exc)
            else:
                last_err = f"state={state}"
        except Exception as exc:  # noqa: BLE001
            last_err = str(exc)
        time.sleep(0.25)
    raise SystemExit(f"Timed out waiting for worker recovery: {last_err}")


def cmd_wait_worker(args: argparse.Namespace) -> None:
    worker_sock = Path(args.worker_sock)
    serve_sock = Path(args.serve_sock)
    deadline = time.monotonic() + args.timeout
    last_err: str = "no response yet"
    while time.monotonic() < deadline:
        try:
            health = worker_rpc(worker_sock, "Health")
            state = health.get("state")
            if state == "recovering" and health.get("broker_session_id"):
                try:
                    health = worker_rpc(
                        worker_sock,
                        "CompleteRecovery",
                        {"broker_session_id": health["broker_session_id"]},
                    )
                    state = health.get("state")
                except Exception as rec_exc:  # noqa: BLE001
                    last_err = f"CompleteRecovery: {rec_exc}"
            if state == "ready":
                caps = serve_get_json(serve_sock, "/capabilities")
                if caps.get("runtime_instance_id") and caps.get("bundle_digest"):
                    # Serve registers its digest lazily on the first scoped lookup.
                    serve_get_json(serve_sock, "/machines/deploy-readiness/binding")
                    print(json.dumps({
                        "serve_id": caps["runtime_instance_id"],
                        "bundle_digest": caps["bundle_digest"],
                        "state_reader_id": caps["state_reader_id"],
                    }))
                    return
                last_err = f"incomplete capabilities: {caps}"
            else:
                last_err = f"worker health state={state}"
        except Exception as exc:  # noqa: BLE001
            last_err = str(exc)
        time.sleep(0.3)
    raise SystemExit(f"Timed out waiting for worker/serve readiness: {last_err}")


def _copy_sparse_and_hash(src_fh: Any, dst_path: Path, mode: int) -> str:
    """Copy a raw disk stream sparsely while computing its SHA-256 digest."""
    chunk_size = 1024 * 1024
    zero_block = bytes(chunk_size)
    hasher = hashlib.sha256()
    total = 0
    tmp = dst_path.with_name(dst_path.name + ".new")
    dst_path.parent.mkdir(parents=True, exist_ok=True)
    with tmp.open("wb") as dst_fh:
        while True:
            chunk = src_fh.read(chunk_size)
            if not chunk:
                break
            hasher.update(chunk)
            n = len(chunk)
            if (n == chunk_size and chunk == zero_block) or (n < chunk_size and chunk == zero_block[:n]):
                dst_fh.seek(n, os.SEEK_CUR)
            else:
                dst_fh.write(chunk)
            total += n
        dst_fh.truncate(total)
    tmp.chmod(mode)
    tmp.replace(dst_path)
    return "sha256:" + hasher.hexdigest()


def cmd_import_template(args: argparse.Namespace) -> None:
    worker_sock = Path(args.worker_sock)
    serve_sock = Path(args.serve_sock)
    images_dir = Path(args.images_dir)
    images_dir.mkdir(parents=True, exist_ok=True)

    ext4_path = images_dir / "system-debian.ext4"
    image_hash: str | None = None

    if args.system_image:
        src = Path(args.system_image).resolve()
        if src.name.endswith(".tar.gz") or src.name.endswith(".tgz"):
            with tarfile.open(src, "r:gz") as tf:
                member = next((m for m in tf.getmembers() if m.name.endswith("system-debian.ext4")), None)
                if member is None:
                    raise SystemExit(f"No system-debian.ext4 found inside {src}")
                with tf.extractfile(member) as src_fh:  # type: ignore[union-attr]
                    image_hash = _copy_sparse_and_hash(src_fh, ext4_path, 0o644)
        else:
            if src != ext4_path:
                with src.open("rb") as src_fh:
                    image_hash = _copy_sparse_and_hash(src_fh, ext4_path, 0o644)

    if not ext4_path.is_file():
        raise SystemExit(f"System image not found at {ext4_path}")

    if image_hash is None:
        image_hash = "sha256:" + sha256_file(ext4_path)

    existing = json.loads(Path(args.templates_from).read_text()) if args.templates_from else []
    previous = next((t for t in existing if "_selfhost_rootfs" in t), None)
    if previous is None and args.templates_from:
        previous = next((t for t in existing if t.get("template_id") == args.template_id
                         and t.get("spec", {}).get("root_generation_id") == args.root_generation_id), None)
    changed = previous is not None and previous["image_digest"] != image_hash
    resource_id = args.root_generation_id
    if changed:
        resource_id = f"selfhost-system-root-{image_hash.removeprefix('sha256:')}"
    elif previous is not None:
        resource_id = previous["spec"]["root_generation_id"]

    caps = serve_get_json(serve_sock, "/capabilities")
    bundle_digest = caps["bundle_digest"]
    # Ensure the Serve has registered its bundle before catalog import.
    serve_get_json(serve_sock, "/machines/import-template/binding")
    op_id = f"import-{resource_id}"
    scope = {
        "route_id": "deep",
        "bundle_digest": bundle_digest,
        "operation_id": op_id,
        "request_digest": image_hash,
        "expected": {"instance_id": "template", "incarnation_id": None, "execution_epoch": 0},
    }
    try:
        resource = worker_rpc(worker_sock, "QueryResource", {"resource_id": resource_id})
    except WorkerFault as exc:
        if exc.code != "E_NOT_FOUND":
            raise
        begin = worker_rpc(worker_sock, "BeginOperation", {"kind": "catalog"}, **scope)
        if begin.get("phase") != "COMPLETED":
            with ext4_path.open("rb") as fh:
                worker_rpc(
                    worker_sock,
                    "ImportImmutableBlock",
                    {
                        "resource_id": resource_id,
                        "capacity_bytes": ext4_path.stat().st_size,
                        "content_sha256": image_hash,
                    },
                    fd=fh.fileno(),
                    **scope,
                )
            worker_rpc(worker_sock, "FinishOperation", {"abort": False, "expected_revision": 1}, **scope)
        resource = worker_rpc(worker_sock, "QueryResource", {"resource_id": resource_id})
    block = resource.get("descriptor", {}).get("object", {})
    if (resource.get("state") != "available" or block.get("content_sha256") != image_hash
            or block.get("capacity_bytes") != ext4_path.stat().st_size):
        raise SystemExit(f"Worker generation {resource_id} does not contain the selected image")

    def read_image(command: str) -> str:
        return subprocess.run(["debugfs", "-R", command, str(ext4_path)], check=True,
                              capture_output=True, text=True, env={**os.environ, "LC_ALL": "C"}).stdout

    def image_contains(path: str) -> bool:
        return read_image("stat " + path).startswith("Inode:")

    lean = image_contains("/etc/systemd/system/selfhost-dns.service")
    version = args.template_version
    if version is None:
        declared = read_image("cat /usr/local/share/sandbox-platform/system-template-version").strip()
        if declared:
            version = int(declared)
        elif image_hash == "sha256:19d3104ad1dfd7d3a01979cb5bd4009ca922a5fbf50d8f72c955b7c10b9e91dd":
            version = 7
        elif lean and image_contains("/usr/local/libexec/sandbox-desktop-gateway.py"):
            version = 6
        elif lean and image_contains("/usr/share/themes/BoxdDark/openbox-3/themerc"):
            version = 5
        elif lean:
            version = 4 if image_contains("/usr/local/share/sandbox-desktop/wallpaper.png") else 3
        else:
            version = 1
    profile = args.desktop_profile
    if not profile and lean and image_contains("/usr/local/libexec/sandbox-desktop"):
        profile = "computer-use-v1"
    template_id = args.template_id
    if changed:
        version = max(version, 1 + max(t["version"] for t in existing if t["name"] == args.template_name))
        template_id = f"t_system_v{version}_{image_hash[7:19]}"
    template = {
        "template_id": template_id,
        "name": args.template_name,
        "version": version,
        "image_digest": image_hash,
        "guest_release": "system-debian-v1",
        "spec": {
            "boot_mode": "system",
            "root_generation_id": resource_id,
            "managed_ssh": True,
        },
    }
    if profile:
        template["spec"]["desktop_profile"] = profile
    if previous is not None and not changed:
        template = previous
    elif previous is not None:
        previous.pop("_selfhost_rootfs", None)
    if template is not previous:
        existing.append(template)
    if args.templates_from or args.rootfs_stamp is not None:
        template["_selfhost_rootfs"] = args.rootfs_stamp or ""
    if args.templates_out:
        out_path = Path(args.templates_out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(json.dumps(existing, indent=2) + "\n", encoding="utf-8")
        out_path.chmod(0o644)

    print(json.dumps({
        "template_id": template["template_id"],
        "previous_template_id": previous["template_id"] if previous else "",
        "image_digest": image_hash,
        "root_generation_id": resource_id,
        "bundle_digest": bundle_digest,
        "serve_id": caps["runtime_instance_id"],
    }))


def _openssl(*argv: str) -> None:
    subprocess.run(["openssl", *argv], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)


def spki_pin_from_key(key_path: Path) -> str:
    der = subprocess.check_output(["openssl", "pkey", "-in", str(key_path), "-pubout", "-outform", "DER"], stderr=subprocess.DEVNULL)
    return "sha256:" + hashlib.sha256(der).hexdigest()


def ensure_ca(tls_dir: Path, cn: str = "Deepfork-smolvm Self-Host CA") -> tuple[Path, Path]:
    tls_dir.mkdir(parents=True, exist_ok=True)
    ca_pem = tls_dir / "ca.pem"
    ca_key = tls_dir / "ca.key"
    if not (ca_pem.is_file() and ca_key.is_file()):
        # Use ECDSA P-256 (prime256v1) + SHA-256 for universal browser (Chrome/Safari/Firefox)
        # and Go crypto/tls compatibility (Chrome/BoringSSL rejects Ed25519 TLS server certs).
        _openssl(
            "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
            "-sha256", "-nodes", "-days", "3650",
            "-subj", f"/CN={cn}",
            "-keyout", str(ca_key), "-out", str(ca_pem),
        )
        ca_key.chmod(0o600)
        ca_pem.chmod(0o644)
    return ca_pem, ca_key


def issue_cert(
    tls_dir: Path,
    name: str,
    ca_pem: Path,
    ca_key: Path,
    usage: str,
    sans: list[str],
    days: int = 365,
) -> tuple[Path, Path, str]:
    key = tls_dir / f"{name}.key"
    pem = tls_dir / f"{name}.pem"
    csr = tls_dir / f"{name}.csr"
    ext = tls_dir / f"{name}.ext"
    ext.write_text(
        "basicConstraints=critical,CA:FALSE\n"
        "keyUsage=critical,digitalSignature\n"
        f"extendedKeyUsage={usage}\n"
        f"subjectAltName={','.join(sans)}\n",
        encoding="utf-8",
    )
    _openssl(
        "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
        "-sha256", "-nodes", "-subj", f"/CN={name}", "-keyout", str(key), "-out", str(csr),
    )
    _openssl(
        "x509", "-req", "-sha256", "-in", str(csr), "-CA", str(ca_pem), "-CAkey", str(ca_key),
        "-CAcreateserial", "-days", str(days), "-extfile", str(ext), "-out", str(pem),
    )
    csr.unlink(missing_ok=True)
    ext.unlink(missing_ok=True)
    key.chmod(0o640)
    pem.chmod(0o644)
    return pem, key, spki_pin_from_key(key)


def san_for_host(host: str) -> str:
    try:
        ipaddress.ip_address(host)
        return f"IP:{host}"
    except ValueError:
        return f"DNS:{host}"


def named_service_issuer_paths(tls_dir: Path, domain: str) -> tuple[Path, Path]:
    labels = domain.split(".")
    if len(domain) > 253 or len(labels) < 2 or any(
        not label.isascii() or not 1 <= len(label) <= 63 or not label[0].isalnum()
        or not label[-1].isalnum() or not label.replace("-", "").isalnum() for label in labels
    ):
        raise ValueError("invalid applications domain")
    digest = hashlib.sha256(domain.encode()).hexdigest()[:16]
    return tls_dir / f"named-services-{digest}.pem", tls_dir / f"named-services-{digest}.key"


def ensure_named_service_issuer(tls_dir: Path, domain: str) -> None:
    cert, key = named_service_issuer_paths(tls_dir, domain)
    if cert.is_file() and key.is_file():
        return
    with tempfile.TemporaryDirectory(dir=tls_dir) as directory:
        staged = Path(directory)
        csr, temporary_key, temporary_cert = (staged / name for name in ("issuer.csr", "issuer.key", "issuer.pem"))
        extensions = staged / "extensions"
        extensions.write_text("basicConstraints=critical,CA:TRUE,pathlen:0\nkeyUsage=critical,keyCertSign\n"
                              f"nameConstraints=critical,permitted;DNS:.{domain}\n", encoding="ascii")
        _openssl("req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes",
                 "-subj", "/CN=Deepfork Named Services CA", "-keyout", str(temporary_key), "-out", str(csr))
        _openssl("x509", "-req", "-sha256", "-in", str(csr), "-CA", str(tls_dir / "ca.pem"),
                 "-CAkey", str(tls_dir / "ca.key"), "-set_serial", hex(secrets.randbits(128)), "-days", "3650",
                 "-extfile", str(extensions), "-out", str(temporary_cert))
        _install_file(temporary_key, key, 0o640)
        _install_file(temporary_cert, cert, 0o644)


def named_service_issuer_config(tls_dir: Path, domain: str) -> dict[str, str]:
    cert, key = named_service_issuer_paths(tls_dir, domain)
    return {
        "mode": "local_ca",
        "intermediate_cert_file": str(cert),
        "intermediate_key_file": str(key),
        "root_cert_file": str(tls_dir / "ca.pem"),
    }


def cmd_ensure_named_service_tls(args: argparse.Namespace) -> None:
    path = Path(args.config)
    try:
        config = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError:
        return
    gateway = config.get("gateway", {})
    domain = gateway.get("apps_domain")
    cert = Path(config.get("api", {}).get("tls_cert_file", ""))
    tls_dir = Path(args.tls_dir)
    if not domain or "named_service_tls" in gateway or gateway.get("custom_domains") or cert != tls_dir / "server.pem":
        return
    ensure_named_service_issuer(tls_dir, domain)
    gateway["named_service_tls"] = named_service_issuer_config(tls_dir, domain)
    previous = path.stat()
    with tempfile.TemporaryDirectory(dir=path.parent) as directory:
        staged = Path(directory) / path.name
        staged.write_text(json.dumps(config, indent=2) + "\n", encoding="utf-8")
        staged.chmod(previous.st_mode & 0o777)
        os.chown(staged, previous.st_uid, previous.st_gid)
        staged.replace(path)


def cmd_gen_server_tls(args: argparse.Namespace) -> None:
    tls_dir = Path(args.tls_dir)
    ca_pem, ca_key = ensure_ca(tls_dir)
    sans: list[str] = ["DNS:localhost", "IP:127.0.0.1"]
    for h in args.host:
        entry = san_for_host(h)
        if entry not in sans:
            sans.append(entry)
    if args.apps_domain:
        ensure_named_service_issuer(tls_dir, args.apps_domain)
        for d in (f"DNS:{args.apps_domain}", f"DNS:*.{args.apps_domain}"):
            if d not in sans:
                sans.append(d)
    pem, key, pin = issue_cert(tls_dir, "server", ca_pem, ca_key, "serverAuth", sans, days=825)
    print(json.dumps({
        "ca_file": str(ca_pem),
        "cert_file": str(pem),
        "key_file": str(key),
        "spki_pin": pin,
    }))


def local_guest_network(worker_sock: Path, state_dir: Path, lib_dir: Path) -> dict[str, str]:
    """Generate the local route and install its egress service on a live all-in-one worker."""
    net = {"network_id": "selfhost-default", "route_domain_id": "selfhost-egress", "cidr": "10.203.0.0/24"}
    if worker_sock.is_socket():
        worker_rpc(worker_sock, "RegisterPrivateNetwork", net)
        script = Path(__file__).with_name("selfhost-egress.sh")
        subprocess.run(["bash", str(script), "--install", str(lib_dir), str(state_dir / "network-namespaces"),
                        net["cidr"], str(ipaddress.ip_network(net["cidr"])[1])], check=True)
    return net


def cmd_write_platform_config(args: argparse.Namespace) -> None:
    cfg: dict[str, Any] = {
        "version": 1,
        "state_dir": args.state_dir,
        "templates_file": args.templates_file,
        "api": {
            "listen": args.listen,
            "public_origin": args.public_origin,
        },
        "storage": {
            "minimum_free_bytes": 2 << 30,
            "minimum_free_percent": 5,
        },
        "runtime": {
            "version": "1.37.1",
            "socket": args.official_sock,
            "status_socket": "",
            "data_dir": args.official_data_dir,
        },
    }
    if args.tls_cert and args.tls_key:
        cfg["api"]["tls_cert_file"] = args.tls_cert
        cfg["api"]["tls_key_file"] = args.tls_key
    if args.apps_domain:
        cfg["gateway"] = {"apps_domain": args.apps_domain}
        cert = Path(args.tls_cert)
        if cert.name == "server.pem":
            issuer = named_service_issuer_config(cert.parent, args.apps_domain)
            if Path(issuer["intermediate_cert_file"]).is_file():
                cfg["gateway"]["named_service_tls"] = issuer
    if args.serve_id and args.bundle_digest and args.state_reader_id and args.serve_sock and args.manifest:
        route: dict[str, Any] = {
            "instance_id": args.serve_id,
            "bundle_digest": args.bundle_digest,
            "state_reader_id": args.state_reader_id,
            "socket": args.serve_sock,
            "manifest": args.manifest,
        }
        if args.worker_sock:
            route["worker_socket"] = args.worker_sock
            net = local_guest_network(Path(args.worker_sock), Path(args.state_dir).parent / "worker",
                                      Path(args.manifest).resolve().parents[1] / "lib")
            route["private_networks"] = [net]
            route["default_network_id"] = net["network_id"]
        if args.guest_relay_dir:
            route["guest_relay_dir"] = args.guest_relay_dir
        cfg["runtime"]["custom"] = [route]
        if args.enable_warm_pool:
            cfg["warm_pool"] = [{
                "template_id": args.template_id,
                "runtime_instance_id": args.serve_id,
                "cpu_count": args.warm_pool_cpu,
                "memory_mib": args.warm_pool_mem,
            }]

    out = Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    # Write canonical JSON (strictly valid YAML 1.2) so platformd and stdlib JSON both read/update it cleanly.
    out.write_text(json.dumps(cfg, indent=2) + "\n", encoding="utf-8")
    out.chmod(0o640)
    print(json.dumps({"config": str(out)}))


def _connect_target(origin: str, listen: str = "") -> tuple[str, int, str]:
    parsed = urlparse(origin)
    orig_host = parsed.hostname or "127.0.0.1"
    orig_port = parsed.port or (443 if parsed.scheme == "https" else 80)
    dial_host, dial_port = orig_host, orig_port
    if listen:
        lhost, _, lport = listen.rpartition(":")
        lhost = lhost.strip("[]")
        if lport.isdigit():
            dial_port = int(lport)
        if lhost in ("", "0.0.0.0", "::"):
            dial_host = "127.0.0.1"
        else:
            dial_host = lhost
    host_header = parsed.netloc or f"{orig_host}:{orig_port}"
    return dial_host, dial_port, host_header


def _platform_http_request(
    origin: str,
    method: str,
    path: str,
    body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    ca_file: Path | None = None,
    listen: str = "",
) -> tuple[int, dict[str, Any], http.client.HTTPMessage]:
    parsed = urlparse(origin)
    dial_host, dial_port, host_header = _connect_target(origin, listen)
    if parsed.scheme == "https":
        ctx = ssl.create_default_context()
        if ca_file and ca_file.is_file():
            ctx.load_verify_locations(cafile=str(ca_file))
            ctx.verify_flags |= getattr(ssl, "VERIFY_X509_PARTIAL_CHAIN", 0)
        # Verify the public name using SNI even when the API is reached on its local listener.
        conn: http.client.HTTPConnection = http.client.HTTPSConnection(parsed.hostname, parsed.port, context=ctx, timeout=15)
        conn._create_connection = lambda address, timeout, source: socket.create_connection(
            (dial_host, dial_port), timeout, source)
    else:
        conn = http.client.HTTPConnection(dial_host, dial_port, timeout=15)
    try:
        hdrs = {"Content-Type": "application/json", "Host": host_header, **(headers or {})}
        payload = None if body is None else json.dumps(body)
        conn.request(method, path, payload, hdrs)
        resp = conn.getresponse()
        raw = resp.read()
        data = json.loads(raw) if raw else {}
        return resp.status, data, resp.headers
    finally:
        conn.close()


def login_and_get_control(
    origin: str,
    password: str,
    ca_file: Path | None = None,
    timeout: int = 30,
    listen: str = "",
    username: str = "owner",
) -> tuple[dict[str, Any], str]:
    deadline = time.monotonic() + timeout
    last_err: Exception | None = None
    while time.monotonic() < deadline:
        try:
            status, data, hdrs = _platform_http_request(
                origin, "POST", "/v1/auth/login",
                {"username": username, "password": password},
                {"Origin": origin},
                ca_file=ca_file,
                listen=listen,
            )
            if status == 200:
                set_cookie = hdrs.get("Set-Cookie", "")
                cookie = set_cookie.split(";", 1)[0]
                st2, ctrl, _ = _platform_http_request(
                    origin, "GET", "/v1/control",
                    headers={"Cookie": cookie},
                    ca_file=ca_file,
                    listen=listen,
                )
                if st2 == 200 and ctrl.get("installation_id"):
                    return ctrl, cookie
            last_err = RuntimeError(f"HTTP {status}: {data}")
        except Exception as exc:  # noqa: BLE001
            last_err = exc
        time.sleep(0.5)
    raise SystemExit(f"Failed to query control plane at {origin}: {last_err}")


def owner_credentials(password_file: Path) -> tuple[str, str]:
    username_file = password_file.with_name("owner-username")
    username = username_file.read_text().removesuffix("\n") if username_file.is_file() else "owner"
    return username, password_file.read_text().removesuffix("\n")


def console_trust(cfg: dict, ca_file: Path | None) -> Path | None:
    cert = cfg["api"].get("tls_cert_file")
    if cert and Path(cert).name == "console.pem":
        return Path(cert)
    return ca_file


def cmd_query_control(args: argparse.Namespace) -> None:
    cfg = load_yaml_or_json(Path(args.config))
    origin = cfg["api"]["public_origin"]
    listen = cfg["api"].get("listen", "")
    username, password = owner_credentials(Path(args.password_file))
    ca_file = Path(args.ca_file) if args.ca_file else None
    ca_file = console_trust(cfg, ca_file)
    ctrl, cookie = login_and_get_control(origin, password, ca_file=ca_file, timeout=args.timeout, listen=listen, username=username)
    if args.init_local_ratios:
        # The broker exposes a ceiling. Seed the separate admission policy once
        # through platformd so workers, placement and settings share a revision.
        db_path = Path(cfg["state_dir"]) / "platform.db"
        deadline = time.monotonic() + args.timeout
        while True:
            st, policy, _ = _platform_http_request(origin, "GET", "/v1/system/oversubscription",
                                                   headers={"Cookie": cookie}, ca_file=ca_file, listen=listen)
            if st == 200 and policy.get("editable"):
                with sqlite3.connect(db_path.resolve().as_uri() + "?mode=ro", uri=True) as db:
                    saved = db.execute("SELECT json_extract(settings_json,'$.oversubscription') FROM meta WHERE id=1").fetchone()[0]
                if saved is not None:
                    break
                ratios = {k: min(4.0, policy[k]) for k in ("cpu_ratio", "memory_ratio", "storage_ratio")}
                headers = {"Cookie": cookie, "Origin": origin, "X-CSRF-Token": ctrl["csrf_token"],
                           "If-Control-Epoch": ctrl["control_epoch"], "If-Match": f'"{policy["revision"]}"',
                           "Idempotency-Key": "install-capacity-" + str(policy["revision"])}
                st, _, _ = _platform_http_request(origin, "PATCH", "/v1/system/oversubscription",
                                                  ratios, headers, ca_file, listen)
                if st == 200:
                    break
                if st not in (409, 412, 503):
                    raise SystemExit(f"Initializing local admission ratios returned HTTP {st}")
            if time.monotonic() >= deadline:
                raise SystemExit("Timed out waiting for the local broker capacity")
            time.sleep(0.5)
    if args.wait_worker:
        deadline = time.monotonic() + args.timeout
        while time.monotonic() < deadline:
            st, wdata, _ = _platform_http_request(
                origin, "GET", f"/v1/workers/{args.wait_worker}",
                headers={"Cookie": cookie},
                ca_file=ca_file,
                listen=listen,
            )
            if st == 200 and wdata.get("observed_status") == "ready":
                print(json.dumps({"control": ctrl, "worker": wdata}))
                return
            time.sleep(0.5)
        raise SystemExit(f"Worker {args.wait_worker} did not become ready within {args.timeout}s")
    print(json.dumps(ctrl))


def cmd_pair_export(args: argparse.Namespace) -> None:
    cfg_path = Path(args.config)
    cfg = load_yaml_or_json(cfg_path)
    tls_dir = Path(args.tls_dir)
    ca_pem, ca_key = ensure_ca(tls_dir)

    origin = cfg["api"]["public_origin"]
    listen = cfg["api"].get("listen", "")
    username, password = owner_credentials(Path(args.password_file))
    ctrl, _ = login_and_get_control(origin, password, ca_file=console_trust(cfg, ca_pem), timeout=30, listen=listen, username=username)
    installation_id = ctrl["installation_id"]
    control_epoch = ctrl["control_epoch"]

    ctrl_pem = tls_dir / "controller.pem"
    ctrl_key = tls_dir / "controller.key"
    if not (ctrl_pem.is_file() and ctrl_key.is_file()):
        ctrl_pem, ctrl_key, ctrl_pin = issue_cert(
            tls_dir, "controller", ca_pem, ca_key, "clientAuth",
            [f"URI:spiffe://sandbox-platform/controller/{installation_id}"],
            days=825,
        )
    else:
        ctrl_pin = spki_pin_from_key(ctrl_key)

    worker_id = args.worker_id
    endpoint = args.worker_endpoint.removeprefix("https://").removeprefix("http://")
    host, _, port_str = endpoint.rpartition(":")
    if not host or not port_str.isdigit():
        raise SystemExit(f"Invalid --worker-endpoint '{args.worker_endpoint}', expected host:port (e.g. 10.10.0.113:9443)")

    gen = args.generation
    with tempfile.TemporaryDirectory() as td:
        tmp_dir = Path(td)
        node_pem, node_key, node_pin = issue_cert(
            tmp_dir, f"node-{worker_id}", ca_pem, ca_key, "serverAuth",
            [f"URI:spiffe://sandbox-platform/node/{worker_id}/{gen}", san_for_host(host)],
            days=365,
        )
        meta = {
            "schema": "DeepforkSelfHostPair/1",
            "worker_id": worker_id,
            "worker_name": args.worker_name or worker_id,
            "runtime_instance_id": args.runtime_id or f"runtime-{worker_id}",
            "enrollment_generation": gen,
            "listen": f"{host}:{port_str}",
            "endpoint": f"https://{host}:{port_str}",
            "controller_id": installation_id,
            "control_epoch": control_epoch,
            "controller_spki_pin": ctrl_pin,
            "node_spki_pin": node_pin,
            "controller_origin": origin,
        }
        (tmp_dir / "pair.json").write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
        shutil.copyfile(ca_pem, tmp_dir / "ca.pem")
        shutil.copyfile(node_pem, tmp_dir / "node.pem")
        shutil.copyfile(node_key, tmp_dir / "node.key")

        out_bundle = Path(args.out).resolve()
        out_bundle.parent.mkdir(parents=True, exist_ok=True)
        with tarfile.open(out_bundle, "w:gz") as tf:
            for fname in ("pair.json", "ca.pem", "node.pem", "node.key"):
                tf.add(tmp_dir / fname, arcname=fname)
        out_bundle.chmod(0o600)

    print(json.dumps({"pair_bundle": str(out_bundle), **meta}))


def cmd_pair_import(args: argparse.Namespace) -> None:
    pair_bundle = Path(args.pair_bundle).resolve()
    tls_dir = Path(args.tls_dir).resolve()
    tls_dir.mkdir(parents=True, exist_ok=True)
    tls_dir.chmod(0o750)

    with tarfile.open(pair_bundle, "r:gz") as tf:
        members = {m.name: m for m in tf.getmembers()}
        for required in ("pair.json", "ca.pem", "node.pem", "node.key"):
            if required not in members:
                raise SystemExit(f"Invalid pairing bundle {pair_bundle}: missing {required}")
        meta = json.loads(tf.extractfile(members["pair.json"]).read().decode("utf-8"))  # type: ignore[union-attr]
        for fname, mode in (("ca.pem", 0o644), ("node.pem", 0o644), ("node.key", 0o640)):
            dst = tls_dir / fname
            with tf.extractfile(members[fname]) as src_fh, dst.open("wb") as dst_fh:  # type: ignore[union-attr]
                shutil.copyfileobj(src_fh, dst_fh)
            dst.chmod(mode)

    caps = serve_get_json(Path(args.serve_sock), "/capabilities")
    serve_id = caps["runtime_instance_id"]
    bundle_digest = caps["bundle_digest"]
    state_reader_id = caps["state_reader_id"]

    node_cfg_path = Path(args.node_config)
    catalog = node_cfg_path.with_name("templates.json")
    templates = json.loads(catalog.read_text()) if catalog.is_file() else []
    artifacts_map = {
        tpl["image_digest"]: tpl["spec"]["root_generation_id"]
        for tpl in templates if tpl.get("spec", {}).get("root_generation_id")
    }
    if args.image_digest and args.root_generation_id:
        artifacts_map[args.image_digest] = args.root_generation_id
    root_gens = sorted(set(artifacts_map.values()))
    node_cfg = {
        "authority": {
            "worker_id": meta["worker_id"],
            "enrollment_generation": meta["enrollment_generation"],
            "controller_id": meta["controller_id"],
            "control_epoch": meta["control_epoch"],
        },
        "listen": args.listen or meta["listen"],
        "state_dir": args.node_state_dir,
        "tls": {
            "certificate": str(tls_dir / "node.pem"),
            "key": str(tls_dir / "node.key"),
            "client_ca": str(tls_dir / "ca.pem"),
            "controller_spki_pin": meta["controller_spki_pin"],
        },
        "routes": [{
            "runtime_instance_id": meta["runtime_instance_id"],
            "instance_id": serve_id,
            "bundle_digest": bundle_digest,
            "state_reader_id": state_reader_id,
            "socket": args.serve_sock,
            "worker_socket": args.worker_sock,
            "guest_relay_dir": args.guest_relay_dir,
            "manifest": args.manifest,
            "root_generations": root_gens,
        }],
    }
    node_cfg_path.parent.mkdir(parents=True, exist_ok=True)
    node_cfg_path.write_text(json.dumps(node_cfg, indent=2) + "\n", encoding="utf-8")
    node_cfg_path.chmod(0o640)

    receipt = {
        "schema": "DeepforkSelfHostNodeReceipt/1",
        "worker_id": meta["worker_id"],
        "name": meta.get("worker_name", meta["worker_id"]),
        "endpoint": meta["endpoint"],
        "enrollment_generation": meta["enrollment_generation"],
        "node_spki_pin": meta["node_spki_pin"],
        "routes": [{
            "runtime_instance_id": meta["runtime_instance_id"],
            "local_instance_id": serve_id,
            "bundle_digest": bundle_digest,
            "state_reader_id": state_reader_id,
            "artifacts": artifacts_map,
        }],
        "manifest_json": Path(args.manifest).read_text(encoding="utf-8"),
    }
    receipt["templates"] = [t for t in templates if t["image_digest"] in artifacts_map]
    prefs = Path(args.node_config).with_name("worker-local.env")
    default = next((tpl for tpl in templates if tpl["image_digest"] == args.image_digest
                    and "_selfhost_rootfs" in tpl), None)
    if default is None:
        default = next((tpl for tpl in templates if tpl["image_digest"] == args.image_digest), None)
    if prefs.is_file() and default is not None:
        settings = dict(line.split("=", 1) for line in prefs.read_text().splitlines() if "=" in line)
        if settings.get("WARM_POOL") == "1":
            receipt["warm_pool"] = {"template_id": default["template_id"],
                                    "runtime_instance_id": meta["runtime_instance_id"],
                                    "cpu_count": int(settings["WARM_POOL_CPU"]),
                                    "memory_mib": int(settings["WARM_POOL_MEM"])}
    receipt_path = Path(args.receipt_out).resolve()
    receipt_path.parent.mkdir(parents=True, exist_ok=True)
    receipt_path.write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")
    receipt_path.chmod(0o600)
    print(json.dumps({"node_config": str(node_cfg_path), "receipt": str(receipt_path), "worker_id": meta["worker_id"]}))


def merge_paired_images(cfg: dict, receipt: dict, routes: list[dict], templates: list[dict]) -> None:
    artifacts = {image: root for route in routes for image, root in route.get("artifacts", {}).items()}
    published_ids: dict[str, str] = {}
    for offered in receipt.get("templates", []):
        image = offered["image_digest"]
        if offered.get("spec", {}).get("root_generation_id") != artifacts.get(image) or image not in artifacts:
            continue
        installed = next((t for t in templates if t["image_digest"] == image), None)
        if installed is None:
            installed = {key: value for key, value in offered.items() if key != "_selfhost_rootfs"}
            if any(t["template_id"] == installed["template_id"] or
                   (t["name"], t["version"]) == (installed["name"], installed["version"]) for t in templates):
                version = max(installed["version"], 1 + max(
                    (t["version"] for t in templates if t["name"] == installed["name"]), default=0))
                installed.update(template_id=f"t_system_v{version}_{image[7:19]}", version=version)
            templates.append(installed)
        published_ids[offered["template_id"]] = installed["template_id"]
    warm = receipt.get("warm_pool")
    if warm and warm["template_id"] in published_ids:
        profile = {**warm, "template_id": published_ids[warm["template_id"]]}
        profiles = cfg.setdefault("warm_pool", [])
        owned = {t["template_id"] for t in templates if t["image_digest"] in artifacts}
        matched = False
        for current in profiles:
            if current["runtime_instance_id"] == profile["runtime_instance_id"]:
                matched = True
                if (current["template_id"] in owned
                        and current["cpu_count"] == profile["cpu_count"]
                        and current["memory_mib"] == profile["memory_mib"]
                        and not current.get("memory_fork_profile")
                        and profile not in profiles):
                    current["template_id"] = profile["template_id"]
        if not matched:
            profiles.append(profile)


def cmd_pair_images(args: argparse.Namespace) -> None:
    """Publish the new image alongside the renewed runtime identity."""
    config_path = Path(args.config)
    cfg = load_yaml_or_json(config_path)
    receipt = json.loads(Path(args.receipt).read_text())
    node = next(n for n in cfg["nodes"] if n["worker_id"] == receipt["worker_id"])
    for incoming in receipt["routes"]:
        route = next(r for r in node["routes"] if r["runtime_instance_id"] == incoming["runtime_instance_id"])
        route.setdefault("artifacts", {}).update(incoming.get("artifacts", {}))
    templates = json.loads(Path(args.catalog).read_text())
    merge_paired_images(cfg, receipt, node["routes"], templates)
    Path(args.catalog_out).write_text(json.dumps(templates, indent=2) + "\n")
    config_path.write_text(json.dumps(cfg, indent=2) + "\n")


def cmd_pair_bind(args: argparse.Namespace) -> None:
    cfg_path = Path(args.config)
    cfg = load_yaml_or_json(cfg_path)
    receipt = json.loads(Path(args.receipt).read_text(encoding="utf-8"))
    tls_dir = Path(args.tls_dir)
    manifests_dir = Path(args.manifests_dir)
    manifests_dir.mkdir(parents=True, exist_ok=True)

    worker_id = receipt["worker_id"]
    manifest_file = manifests_dir / f"{worker_id}-runtime-bundle.json"
    manifest_file.write_text(receipt["manifest_json"], encoding="utf-8")
    manifest_file.chmod(0o644)

    routes = []
    for r in receipt["routes"]:
        routes.append({
            "runtime_instance_id": r["runtime_instance_id"],
            "local_instance_id": r["local_instance_id"],
            "bundle_digest": r["bundle_digest"],
            "state_reader_id": r["state_reader_id"],
            "manifest": str(manifest_file),
            "artifacts": r.get("artifacts", {}),
        })

    node_entry = {
        "worker_id": worker_id,
        "name": receipt.get("name", worker_id),
        "endpoint": receipt["endpoint"],
        "enrollment_generation": receipt["enrollment_generation"],
        "node_spki_pin": receipt["node_spki_pin"],
        "ca_file": str(tls_dir / "ca.pem"),
        "certificate_file": str(tls_dir / "controller.pem"),
        "key_file": str(tls_dir / "controller.key"),
        "routes": routes,
    }

    nodes = [n for n in cfg.get("nodes", []) if n.get("worker_id") != worker_id]
    nodes.append(node_entry)
    cfg["nodes"] = nodes

    # Ensure default Debian template is registered on control plane if receipt carried an image digest.
    templates_path = Path(cfg["templates_file"])
    existing_tpls = json.loads(templates_path.read_text(encoding="utf-8")) if templates_path.is_file() else []
    merge_paired_images(cfg, receipt, routes, existing_tpls)
    for r in routes:
        for img_digest, root_gen in r.get("artifacts", {}).items():
            if not any(t.get("image_digest") == img_digest or t.get("template_id") == "t_system" for t in existing_tpls):
                existing_tpls.append({
                    "template_id": "t_system",
                    "name": "Debian",
                    "version": 1,
                    "image_digest": img_digest,
                    "guest_release": "system-debian-v1",
                    "spec": {
                        "boot_mode": "system",
                        "root_generation_id": root_gen,
                        "managed_ssh": True,
                    },
                })
    templates_path.parent.mkdir(parents=True, exist_ok=True)
    templates_path.write_text(json.dumps(existing_tpls, indent=2) + "\n", encoding="utf-8")
    templates_path.chmod(0o644)

    tmp_cfg = cfg_path.with_suffix(".new")
    tmp_cfg.write_text(json.dumps(cfg, indent=2) + "\n", encoding="utf-8")
    tmp_cfg.chmod(0o640)
    tmp_cfg.replace(cfg_path)
    print(json.dumps({"bound_worker": worker_id, "endpoint": receipt["endpoint"], "config": str(cfg_path)}))


def main() -> None:
    p = argparse.ArgumentParser(description="Deepfork-smolvm self-host installer helper")
    sub = p.add_subparsers(dest="cmd", required=True)

    b = sub.add_parser("build-bundle")
    b.add_argument("--artifacts-dir", required=True)
    b.add_argument("--bundle-dir", required=True)
    b.set_defaults(func=cmd_build_bundle)

    cr = sub.add_parser("complete-recovery")
    cr.add_argument("--worker-sock", required=True)
    cr.add_argument("--timeout", type=int, default=20)
    cr.set_defaults(func=cmd_complete_recovery)

    w = sub.add_parser("wait-worker")
    w.add_argument("--worker-sock", required=True)
    w.add_argument("--serve-sock", required=True)
    w.add_argument("--timeout", type=int, default=45)
    w.set_defaults(func=cmd_wait_worker)

    imp = sub.add_parser("import-template")
    imp.add_argument("--worker-sock", required=True)
    imp.add_argument("--serve-sock", required=True)
    imp.add_argument("--images-dir", required=True)
    imp.add_argument("--system-image", default="")
    imp.add_argument("--template-id", default="t_system")
    imp.add_argument("--template-name", default="Debian")
    imp.add_argument("--template-version", type=int)
    imp.add_argument("--desktop-profile", choices=["computer-use-v1", "software-vnc-v1"])
    imp.add_argument("--root-generation-id", default="selfhost-system-root")
    imp.add_argument("--rootfs-stamp")
    imp.add_argument("--templates-from")
    imp.add_argument("--templates-out", default="")
    imp.set_defaults(func=cmd_import_template)

    ca = sub.add_parser("gen-ca")
    ca.add_argument("--tls-dir", required=True)
    ca.set_defaults(func=lambda args: ensure_ca(Path(args.tls_dir)))

    tls = sub.add_parser("gen-server-tls")
    tls.add_argument("--tls-dir", required=True)
    tls.add_argument("--host", action="append", default=[])
    tls.add_argument("--apps-domain", default="")
    tls.set_defaults(func=cmd_gen_server_tls)

    named_tls = sub.add_parser("ensure-named-service-tls")
    named_tls.add_argument("--config", required=True)
    named_tls.add_argument("--tls-dir", required=True)
    named_tls.set_defaults(func=cmd_ensure_named_service_tls)

    pc = sub.add_parser("write-platform-config")
    pc.add_argument("--out", required=True)
    pc.add_argument("--state-dir", required=True)
    pc.add_argument("--templates-file", required=True)
    pc.add_argument("--listen", required=True)
    pc.add_argument("--public-origin", required=True)
    pc.add_argument("--tls-cert", default="")
    pc.add_argument("--tls-key", default="")
    pc.add_argument("--apps-domain", default="")
    pc.add_argument("--official-sock", required=True)
    pc.add_argument("--official-data-dir", required=True)
    pc.add_argument("--serve-id", default="")
    pc.add_argument("--bundle-digest", default="")
    pc.add_argument("--state-reader-id", default="")
    pc.add_argument("--serve-sock", default="")
    pc.add_argument("--worker-sock", default="")
    pc.add_argument("--guest-relay-dir", default="")
    pc.add_argument("--manifest", default="")
    pc.add_argument("--enable-warm-pool", action="store_true")
    pc.add_argument("--template-id", default="t_system")
    pc.add_argument("--warm-pool-cpu", type=int, default=2)
    pc.add_argument("--warm-pool-mem", type=int, default=2048)
    pc.set_defaults(func=cmd_write_platform_config)

    qc = sub.add_parser("query-control")
    qc.add_argument("--config", required=True)
    qc.add_argument("--password-file", required=True)
    qc.add_argument("--ca-file", default="")
    qc.add_argument("--init-local-ratios", action="store_true")
    qc.add_argument("--wait-worker", default="")
    qc.add_argument("--timeout", type=int, default=45)
    qc.set_defaults(func=cmd_query_control)

    pe = sub.add_parser("pair-export")
    pe.add_argument("--config", required=True)
    pe.add_argument("--password-file", required=True)
    pe.add_argument("--tls-dir", required=True)
    pe.add_argument("--worker-id", required=True)
    pe.add_argument("--worker-name", default="")
    pe.add_argument("--worker-endpoint", required=True)
    pe.add_argument("--runtime-id", default="")
    pe.add_argument("--generation", type=int, default=1)
    pe.add_argument("--out", required=True)
    pe.set_defaults(func=cmd_pair_export)

    pi = sub.add_parser("pair-import")
    pi.add_argument("--pair-bundle", required=True)
    pi.add_argument("--tls-dir", required=True)
    pi.add_argument("--serve-sock", required=True)
    pi.add_argument("--worker-sock", required=True)
    pi.add_argument("--guest-relay-dir", required=True)
    pi.add_argument("--manifest", required=True)
    pi.add_argument("--node-state-dir", required=True)
    pi.add_argument("--node-config", required=True)
    pi.add_argument("--listen", default="")
    pi.add_argument("--root-generation-id", default="selfhost-system-root")
    pi.add_argument("--image-digest", default="")
    pi.add_argument("--receipt-out", required=True)
    pi.set_defaults(func=cmd_pair_import)

    pb = sub.add_parser("pair-bind")
    pb.add_argument("--config", required=True)
    pb.add_argument("--receipt", required=True)
    pb.add_argument("--tls-dir", required=True)
    pb.add_argument("--manifests-dir", required=True)
    pb.set_defaults(func=cmd_pair_bind)

    pi_images = sub.add_parser("pair-images")
    pi_images.add_argument("--config", required=True)
    pi_images.add_argument("--receipt", required=True)
    pi_images.add_argument("--catalog", required=True)
    pi_images.add_argument("--catalog-out", required=True)
    pi_images.set_defaults(func=cmd_pair_images)

    args = p.parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
