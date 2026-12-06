#!/usr/bin/env bash
set -euo pipefail
scripts=$(cd -- "$(dirname -- "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
cd "$tmp"
mkdir bin
# Catch accidental mutations even when the test is run as root.
for cmd in dpkg update-initramfs update-grub grub-reboot grub-set-default reboot shutdown sudo; do
    cat >"bin/$cmd" <<'STUB'
#!/bin/sh
echo "$0" >>"$MUTATION_LOG"
exit 99
STUB
    chmod +x "bin/$cmd"
done
export MUTATION_LOG="$tmp/mutations" PATH="$tmp/bin:$PATH"
wizard=$scripts/kernel-cow-wizard.sh
"$wizard" >default
"$wizard" --dry-run >explicit
cmp default explicit
grep -q 'Native Fork' default
grep -q 'Kernel CoW Fork' default
grep -q 'Booting 6.18.65-smolvm-cow-pmd-ksm' default
if [[ ! -s /boot/vmlinuz-6.18.65-smolvm-cow-pmd-ksm ]]; then grep -q 'dpkg -i' default; fi
grep -q 'grub-reboot' default
"$wizard" --rollback --dry-run >rollback
! grep -q 'dpkg -i' rollback || exit 1
"$wizard" --promote --dry-run >promotion
grep -q 'verify running PMD CoW + KSM' promotion
for args in '--rollback --promote' '--verify --apply' '--dry-run --apply' '--apply --dry-run' '--unknown' '--deb' '--stock-release ../bad'; do
    rc=0
    "$wizard" $args >/dev/null 2>&1 || rc=$?
    [[ $rc == 2 ]]
done
mkdir -p image/DEBIAN
cat >image/DEBIAN/control <<'DEB'
Package: linux-image-6.18.65-smolvm-cow-canary
Architecture: amd64
Version: 1
Maintainer: Fixture <test@example.invalid>
Description: Metadata-only wizard test fixture
DEB
dpkg-deb --build image kernel.deb >/dev/null
"$wizard" --deb kernel.deb --dry-run >with-deb
grep -q 'Verified package metadata' with-deb
grep -q 'Booting 6.18.65-smolvm-cow-canary' with-deb
release=6.18.65-smolvm-cow-pmd-ksm
kernel_asset=linux-image-$release-amd64.deb
cp kernel.deb "$kernel_asset"
if "$wizard" --deb "$kernel_asset" --dry-run >/dev/null 2>&1; then exit 1; fi
rm "$kernel_asset"
mkdir -p image/boot art/kernel
printf 'test kernel' >"image/boot/vmlinuz-$release"
for pkg in "linux-image-$release" "linux-image-unsigned-$release" smolvm-worker-kernel-canary; do
    sed -i "s/^Package:.*/Package: $pkg/" image/DEBIAN/control
    dpkg-deb --build image "art/kernel/$kernel_asset" >/dev/null
    "$wizard" --deb "art/kernel/$kernel_asset" --dry-run >with-deb
    grep -Fq "Verified package metadata: $pkg amd64" with-deb
    grep -Fq "Booting $release" with-deb
done
[[ $(ARTIFACTS_DIR="$tmp/art" "$wizard" --find-deb) == "$tmp/art/kernel/$kernel_asset" ]]
sed -i 's/Architecture: amd64/Architecture: all/' image/DEBIAN/control
dpkg-deb --build image wrong.deb >/dev/null
if "$wizard" --dry-run --deb wrong.deb >/dev/null 2>&1; then exit 1; fi

text_rc=0 json_rc=0
"$scripts/doctor.sh" >human || text_rc=$?
"$scripts/doctor.sh" --json >report.json || json_rc=$?
[[ $text_rc == "$json_rc" ]]
python3 - "$json_rc" <<'PY'
import json
import sys

with open("report.json") as stream:
    report = json.load(stream)
checks = report["checks"]
required = {"kernel", "kvm", "nested_virtualization", "smolvm_cow_abi", "cgroup_v2", "systemd",
            "smolvmdeep.slice", "available_memory_mib", "disk", "sandboxctl", "platformd", "sandbox-node",
            "smolvm", "smolvm-resourced"}
assert required <= checks.keys()
assert all(c["status"] in {"ok", "fail", "warn"} for c in checks.values())
assert report["ready"] == all(c["status"] != "fail" for c in checks.values())
assert int(sys.argv[1]) == (0 if report["ready"] else 1)
assert report["auto_fork"] in {"Kernel CoW Fork", "Native Fork"}
with open("human") as stream:
    assert report["auto_fork"] in stream.read()
PY
[[ ! -e "$MUTATION_LOG" ]]
echo 'PASS self-host doctor and read-only kernel plans'

# ---- Test top-level setup.sh + selfhost_helper.py ----
repo_root=$(cd -- "$scripts/../../.." && pwd)
setup=$repo_root/setup.sh
helper=$scripts/selfhost_helper.py
bash -n "$setup"
bash -n "$scripts/pack-selfhost-release.sh"
[[ $(wc -l <"$setup") -le 80 ]]
if [[ -z ${DEEPFORK_DEPLOY_BIN:-} ]]; then
    if [[ -x "$repo_root/deepfork-deploy" ]]; then
        DEEPFORK_DEPLOY_BIN=$repo_root/deepfork-deploy
    elif [[ -x "$repo_root/.build/deepfork-deploy" ]]; then
        DEEPFORK_DEPLOY_BIN=$repo_root/.build/deepfork-deploy
    elif command -v deepfork-deploy >/dev/null; then
        DEEPFORK_DEPLOY_BIN=$(command -v deepfork-deploy)
    else
        (cd "$repo_root" && GOPROXY=off GOTOOLCHAIN=local go build -o "$tmp/deepfork-deploy" ./cmd/deepfork-deploy)
        DEEPFORK_DEPLOY_BIN=$tmp/deepfork-deploy
    fi
fi
export DEEPFORK_DEPLOY_BIN LANG=C
"$setup" --help >help
grep -q 'all-in-one' help

unset DEEPFORK_HUGEPAGE_2MB DEEPFORK_TRUSTED_KSM

# Dry-run all server deployment and pairing subcommands in English (default) and Chinese
"$setup" all-in-one --yes --dry-run >aio-en
grep -q 'All-in-One' aio-en
grep -q 'GitHub Release' aio-en
grep -q 'MemoryHigh=infinity' aio-en
grep -q 'vCPU=16, mem=16, storage=16' aio-en

check_memory_environment() {
    grep -Fxq "Environment=\"SMOLVM_WORKER_HUGEPAGE_2MB=$2\"" "$1"
    grep -Fxq "Environment=\"SMOLVM_WORKER_KSM_TRUSTED=$3\"" "$1"
}
check_memory_environment aio-en 0 0
"$setup" worker-node --yes --dry-run --enable-hugepage-2mb --enable-trusted-ksm >memory-cli
check_memory_environment memory-cli 1 1
DEEPFORK_HUGEPAGE_2MB=1 DEEPFORK_TRUSTED_KSM=1 "$setup" all-in-one --yes --dry-run >memory-env
check_memory_environment memory-env 1 1
DEEPFORK_HUGEPAGE_2MB=1 DEEPFORK_TRUSTED_KSM=1 "$setup" worker-node --yes --dry-run \
    --disable-trusted-ksm --disable-hugepage-2mb >memory-disabled
check_memory_environment memory-disabled 0 0
if DEEPFORK_TRUSTED_KSM=yes "$setup" worker-node --yes --dry-run >/dev/null 2>&1; then exit 1; fi

"$setup" all-in-one --lang zh --yes --dry-run --artifacts-dir "$tmp/fake-art" >aio-zh
grep -q '一体机部署' aio-zh
grep -q '本地产物目录' aio-zh

"$setup" control-plane --yes --dry-run >cp-en
grep -q 'Control Plane Only' cp-en

"$setup" worker-node --yes --dry-run >wn-en
grep -q 'Worker Node Only' wn-en

"$setup" pair-export --yes --dry-run --worker-id worker-b --worker-endpoint 10.10.0.113:9443 >pe-en
grep -q 'pair-worker-b.tar.gz' pe-en

"$setup" pair-import --yes --dry-run --pair-bundle /tmp/pair-worker-b.tar.gz >pi-en
grep -q 'deepfork-node.service' pi-en

"$setup" pair-bind --yes --dry-run --receipt /tmp/node-ready-worker-b.json >pb-en
grep -q 'platform.yaml' pb-en

"$setup" uninstall --yes --dry-run --keep-data >un-en
grep -q 'deepfork-\*.service' un-en

# Functional tests of selfhost_helper.py (RuntimeBundle/1, TLS SANs, platform config)
mkdir -p "$tmp/art/runtime" "$tmp/art/firmware" "$tmp/art/guest"
for f in \
    "$tmp/art/runtime/smolvm" \
    "$tmp/art/runtime/smolvm-resourced" \
    "$tmp/art/libkrun.so" \
    "$tmp/art/firmware/libkrunfw.so" \
    "$tmp/art/firmware/vmlinux" \
    "$tmp/art/firmware/kernel.config" \
    "$tmp/art/guest/identity-helper"
do
    printf 'fixture-%s\n' "$(basename "$f")" > "$f"
done

# Verify the tarball, standalone checksum and fresh bootstrap download path offline.
for name in platformd sandbox-node sandboxctl sandbox-taskd sandbox-agent-session; do printf "%s fixture\n" "$name" > "$tmp/art/$name"; done
install -m755 "$DEEPFORK_DEPLOY_BIN" "$tmp/art/deepfork-deploy"
mkdir -p art/composio/{bin,node_modules/@composio/core}
printf '#!/bin/sh\nexit 0\n' >art/composio/bin/node
chmod 755 art/composio/bin/node
printf 'fixture\n' | tee art/composio/{catalogue,connections,worker}.mjs art/composio/package.json >/dev/null
printf '%s\n' '{"lockfileVersion":3,"packages":{"node_modules/@composio/core":{"version":"1.0.0"}}}' >art/composio/package-lock.json
printf '%s\n' '{"version":"1.0.0"}' >art/composio/node_modules/@composio/core/package.json
tar -C art/composio -czf art/composio.tar.gz .
printf 'disk fixture' >"$tmp/art/guest/system-debian.ext4"
truncate -s 16M "$tmp/art/guest/system-debian.ext4"
cc -shared -x c -o "$tmp/art/libkrun.so" - <<'C'
void krun_set_hugepage_2mb(void) {}
void krun_set_trusted_memory_merge(void) {}
void krun_import_worker_kernel_cow_anchor_pmd_v1(void) {}
C
packer=$scripts/pack-selfhost-release.sh
if "$packer" --tag vtest --artifacts-dir art --out-dir release >pack-log 2>&1; then exit 1; fi
grep -q 'Missing self-host capability evidence' pack-log
"$packer" --allow-unqualified --tag vtest --artifacts-dir art --out-dir release --monolith >pack-log
cmp "$tmp/art/kernel/$kernel_asset" "$tmp/release/$kernel_asset"
cmp "$setup" "$tmp/release/setup.sh"
test -s "$tmp/release/$kernel_asset.sha256"
(cd "$tmp/release" && sha256sum -c ./*.sha256)
tar -xzf "$tmp/release/deepfork-smolvm-vtest-linux-amd64.tar.gz"
release="$tmp/deepfork-smolvm-vtest-linux-amd64"
cmp "$DEEPFORK_DEPLOY_BIN" "$release/deepfork-deploy"
# Rebuild with different filesystem metadata and compare content-addressed output.
manifest=deepfork-smolvm-vtest-linux-amd64-manifest.json
touch -d @123456789 art/guest/system-debian.ext4 art/runtime/smolvm art/platformd
chmod 700 art/guest/system-debian.ext4 art/platformd
(umask 077; "$packer" --allow-unqualified --tag vtest --artifacts-dir art --out-dir repeat)
cmp "release/$manifest" "repeat/$manifest"
[[ ! -e repeat/deepfork-smolvm-vtest-linux-amd64.tar.gz ]]
(cd repeat && sha256sum -c ./*.sha256)

"$packer" --allow-unqualified --tag vnext --artifacts-dir art --out-dir next --reuse-manifest "release/$manifest"
printf 'updated worker' > art/runtime/smolvm-resourced
"$packer" --allow-unqualified --tag vthird --artifacts-dir art --out-dir third --reuse-manifest next/deepfork-smolvm-vnext-linux-amd64-manifest.json
for out in next third; do (cd "$out" && sha256sum -c ./*.sha256); done
python3 - "$release" <<'PY'
import hashlib
import json
from pathlib import Path
import sys
import tarfile

tree = Path(sys.argv[1])
expected = {
    "platform": {"platformd", "sandbox-node", "sandboxctl", "sandbox-taskd", "sandbox-agent-session", "deepfork-deploy", "setup.sh", "release-tag", "composio.tar.gz"},
    "worker": {"runtime/smolvm-resourced"},
    "vmm-firmware": {"runtime/smolvm", "libkrun.so", "firmware/libkrunfw.so", "firmware/vmlinux",
                     "firmware/kernel.config", "guest/identity-helper"},
    "rootfs": {"guest/system-debian.tar.gz"},
}
previous = {}
for tag, directory, changed in [("vtest", "release", set(expected)), ("vnext", "next", {"platform"}),
                                ("vthird", "third", {"platform", "worker"})]:
    out = Path(directory)
    m = json.loads((out / f"deepfork-smolvm-{tag}-linux-amd64-manifest.json").read_text())
    assert (m["schema"], m["arch"], m["tag"]) == ("SelfHostReleaseManifest/1", "linux-amd64", tag)
    layers = m["layers"]
    assert layers.keys() == expected.keys()
    emitted = {layers[name]["asset"] for name in changed}
    assert {p.name for p in out.glob("deepfork-layer-*.tar.gz")} == emitted
    assert {p.name for p in out.glob("deepfork-layer-*.sha256")} == {a + ".sha256" for a in emitted}
    for name, layer in layers.items():
        if name not in changed:
            assert layer == previous[name]
            continue
        archive = out / layer["asset"]
        sha = hashlib.sha256(archive.read_bytes()).hexdigest()
        assert layer["release_tag"] == tag and layer["size"] == archive.stat().st_size
        assert sha == layer["sha256"] and archive.name == f"deepfork-layer-{name}-{sha[:12]}-linux-amd64.tar.gz"
        with tarfile.open(archive) as tar:
            assert tar.getnames() == sorted(expected[name])
            assert layer["files"].keys() == expected[name]
            for entry in tar:
                assert entry.isfile() and entry.uid == entry.gid == 0 and entry.mtime == 1767225600
                data = tar.extractfile(entry).read()
                assert hashlib.sha256(data).hexdigest() == layer["files"][entry.name]
                if tag == "vtest":
                    assert data == (tree / entry.name).read_bytes()
    previous = layers
PY
echo 'PASS deterministic four-layer releases, archive membership and cross-tag reuse'

env -u DEEPFORK_DEPLOY_BIN "$release/setup.sh" --lang zh control-plane --dry-run --yes >bundled
grep -q '仅控制面' bundled
mkdir "$tmp/bootstrap"
cp "$setup" "$tmp/bootstrap/setup.sh"
cat >"$tmp/bin/curl" <<'CURL'
#!/bin/bash
while [[ $# -gt 0 ]]; do
    case $1 in -o) out=$2; shift 2 ;; https:*) src=$1; shift ;; *) shift ;; esac
done
cp "$TEST_RELEASE_DIR/${src##*/}" "$out"
CURL
chmod +x "$tmp/bin/curl"
# A standalone launcher must fetch the selected release even on an installed host.
printf '%s\n' '#!/bin/sh' 'exit 23' >"$tmp/bin/deepfork-deploy"
chmod +x "$tmp/bin/deepfork-deploy"
bootstrap=(env -u DEEPFORK_DEPLOY_BIN PATH="$tmp/bin:$(getconf PATH)" TEST_RELEASE_DIR="$tmp/release" XDG_CACHE_HOME="$tmp/cache")
"${bootstrap[@]}" "$tmp/bootstrap/setup.sh" --release-tag vtest --artifacts-dir "$tmp/path with spaces" --dry-run control-plane --yes >downloaded
grep -Fq "$tmp/path with spaces" downloaded
if LC_ALL=C grep -q $'\033' downloaded; then exit 1; fi

cat "$tmp/release/setup.sh" | "${bootstrap[@]}" bash -s -- --release-tag vtest control-plane --dry-run >piped
grep -Fq 'Dry run' piped
if LC_ALL=C grep -q $'\033' piped; then exit 1; fi
"${bootstrap[@]}" XDG_CACHE_HOME="$tmp/pty-cache" TERM=xterm python3 - "$tmp/release/setup.sh" <<'PY'
import errno
import os
import pty
import select
import signal
import sys
import time

pid, terminal = pty.fork()
if pid == 0:
    os.execlp("bash", "bash", "-c", 'cat "$1" | bash -s -- --release-tag vtest --dry-run', "bootstrap", sys.argv[1])

output = bytearray()

def read_until(sequence):
    deadline = time.monotonic() + 10
    while sequence not in output:
        timeout = max(0, deadline - time.monotonic())
        assert select.select([terminal], [], [], timeout)[0], output
        try:
            chunk = os.read(terminal, 4096)
        except OSError as error:
            if error.errno != errno.EIO:
                raise
            chunk = b""
        assert chunk, output
        output.extend(chunk)

waited = False
try:
    read_until(b"\x1b[?1049h")
    assert b"Downloading the Pocket deployment installer" in output
    os.write(terminal, b"\x03")
    read_until(b"\x1b[?1049l")
    _, status = os.waitpid(pid, 0)
    waited = True
    assert os.waitstatus_to_exitcode(status) in (0, 130), output
finally:
    os.close(terminal)
    if not waited:
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        os.waitpid(pid, 0)
PY
test -x "$tmp/pty-cache/deepfork-deploy/Zhenyu-Sun-86587/platform-smolvm/vtest/deepfork-deploy-linux-amd64"

printf 'bad checksum\n' >"$tmp/release/deepfork-deploy-linux-amd64.sha256"
if env -u DEEPFORK_DEPLOY_BIN PATH="$tmp/bin:$(getconf PATH)" TEST_RELEASE_DIR="$tmp/release" XDG_CACHE_HOME="$tmp/badcache" \
    "$tmp/bootstrap/setup.sh" --release-tag vtest --help >/dev/null 2>&1; then exit 1; fi
echo 'PASS standalone bootstrap, release checksums, argv forwarding and interactive pipe'

(umask 077; python3 "$helper" build-bundle --artifacts-dir "$tmp/art" --bundle-dir "$tmp/bundle") >bundle-out.json
for directory in "$tmp/bundle" "$tmp/bundle/lib" "$tmp/bundle/guest"; do
    [[ $(stat -c %a "$directory") == 755 ]]
done
python3 "$helper" gen-server-tls --tls-dir "$tmp/tls" --host 10.10.0.112 --apps-domain apps.example.test >tls-out.json
python3 - "$tmp/bundle/runtime-bundle.json" "$tmp/tls/server.pem" <<'PY'
import hashlib, json, subprocess, sys
from pathlib import Path

manifest = json.loads(Path(sys.argv[1]).read_text())
assert manifest["schema"] == "RuntimeBundle/1"
assert manifest["platform"] == "linux-x86_64"
digest = manifest.pop("bundle_digest")
canonical = json.dumps(manifest, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()
assert digest == "sha256:" + hashlib.sha256(canonical).hexdigest()
for k in ("worker_resource", "capture_control", "statepoint", "guest_identity",
          "block_attachment", "network_attachment", "managed_block_launch",
          "managed_parked_fork", "managed_statepoint", "lifecycle_policy"):
    assert manifest["contracts"][k] == 1, k
assert "system-debian-v1" in manifest["guest"]["boot_profiles"]

cert_text = subprocess.check_output(["openssl", "x509", "-in", sys.argv[2], "-noout", "-text"], text=True)
assert "IP Address:10.10.0.112" in cert_text
assert "DNS:*.apps.example.test" in cert_text
assert "id-ecPublicKey" in cert_text and "prime256v1" in cert_text, cert_text
PY

[[ ! -e "$MUTATION_LOG" ]]
echo 'PASS setup.sh dry-run plans, bilingual UI, RuntimeBundle/1, and TLS SAN checks'

# Worker handles private and host-bound names and runs a UDP-only authority.
# Forward public negatives with the original EDNS request and transport.
python3 -B - "$repo_root/guest/templates/system-debian/selfhost-dns.py" <<'PY'
import runpy
import sys
from unittest.mock import Mock, patch

resolve = runpy.run_path(sys.argv[1])["resolve"]
def query(name):
    labels = b"".join(bytes([len(label)]) + label for label in name.split(b"."))
    question = labels + bytes.fromhex("0000010001")
    return bytes.fromhex("593501000001000000000001") + question + bytes.fromhex("00002904d0000000000000")

for name, status, forwarded in [(b"host.private", 3, False), (b"host", 3, False),
                                (b"private.example", 0, False), (b"public.example", 3, True)]:
    packet = query(name)
    authority = packet[:2] + bytes([0x85, status]) + packet[4:]
    recursive = packet[:2] + bytes.fromhex("8180") + packet[4:]
    exchange = Mock(side_effect=[authority, recursive])
    with patch.dict(resolve.__globals__, gateway=lambda: "10.203.0.1", exchange=exchange):
        assert resolve(packet, tcp=True) == (recursive if forwarded else authority)
    args = exchange.call_args_list[0].args
    assert args[1] == "10.203.0.1" and args[0][10:12] == bytes(2)
    assert exchange.call_count == 1 + forwarded
    if forwarded:
        assert exchange.call_args.args == (packet, resolve.__globals__["RECURSOR"], True)

exchange = Mock(side_effect=OSError("authority offline"))
with patch.dict(resolve.__globals__, gateway=lambda: "10.203.0.1", exchange=exchange):
    assert resolve(query(b"unavailable.private"))[3] & 15 == 2
    assert exchange.call_count == 1
PY
echo 'PASS guest DNS authority and public UDP/TCP forwarding rules'

# A fresh all-in-one install starts at 4x (or a lower configured ceiling).
# Re-running setup leaves the operator's saved policy alone.
python3 -B - "$helper" "$tmp" <<'PY'
import argparse
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import runpy
import sqlite3
import sys
from unittest.mock import patch

folder = Path(sys.argv[2])
config = folder / "capacity.json"
config.write_text(json.dumps({"api": {"public_origin": "http://localhost"}, "state_dir": str(folder)}))
password = folder / "fixture-password"
password.write_text("test")
args = argparse.Namespace(config=config, password_file=password, ca_file="", wait_worker="", timeout=1, init_local_ratios=True)
query = runpy.run_path(sys.argv[1])["cmd_query_control"]
auth = {"csrf_token": "test", "control_epoch": "epoch"}
budget = dict(editable=True, revision=7, cpu_ratio=16, memory_ratio=3, storage_ratio=16)
with sqlite3.connect(folder / "platform.db") as db:
    db.execute("CREATE TABLE meta(id INTEGER PRIMARY KEY,settings_json TEXT)")
    db.execute("INSERT INTO meta VALUES(1,'{}')")
    db.commit()
    calls = []
    def api(origin, method, path, body=None, headers=None, ca_file=None, listen=""):
        assert path == "/v1/system/oversubscription"
        if method == "GET":
            return 200, budget, {}
        assert method == "PATCH" and headers["If-Match"] == '"7"'
        calls.append(body)
        return 200, {}, {}
    with patch.dict(query.__globals__, _platform_http_request=api, login_and_get_control=lambda *a, **k: (auth, "cookie")), redirect_stdout(io.StringIO()):
        query(args)
        db.execute("UPDATE meta SET settings_json=?", (json.dumps({"oversubscription": {"cpu_ratio": 9}}),))
        db.commit()
        query(args)
    assert calls == [dict(cpu_ratio=4, memory_ratio=3, storage_ratio=4)]
PY
echo 'PASS self-host broker ceilings and initial admission policy'
