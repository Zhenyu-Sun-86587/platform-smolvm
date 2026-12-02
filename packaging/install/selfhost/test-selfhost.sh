#!/usr/bin/env bash
set -euo pipefail
scripts=$(cd -- "$(dirname -- "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
cd "$tmp"
mkdir bin
# Catch accidental mutations even when the test is run as root.
for cmd in dpkg update-grub grub-reboot grub-set-default reboot shutdown sudo; do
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
grep -q 'dpkg -i\|Canary GRUB: gnulinux-' default
grep -q 'grub-reboot' default
"$wizard" --rollback --dry-run >rollback
! grep -q 'dpkg -i' rollback || exit 1
for args in '--dry-run --apply' '--apply --dry-run' '--unknown' '--deb' '--stock-release ../bad'; do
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
