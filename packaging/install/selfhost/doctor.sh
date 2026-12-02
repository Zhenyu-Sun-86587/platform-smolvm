#!/usr/bin/env bash
# Read-only preflight for a Linux Worker host. Exit 0 ready (possibly with
# installation advisories), 1 host prerequisite failed, 2 invalid invocation.
set -eu
case "${1:-}" in
    -h|--help) echo 'Usage: doctor.sh [--json]  (0 ready, 1 host prerequisite failed, 2 usage)'; exit 0 ;;
    ''|--json) ;;
    *) echo 'Usage: doctor.sh [--json]' >&2; exit 2 ;;
esac
(( $# <= 1 )) || exit 2
exec python3 -B - "${1:-}" <<'PY'
import json
import os
import platform
import shutil
import stat
import subprocess
import sys
from pathlib import Path

checks = {}


def check(name, status, detail):
    checks[name] = {"status": status, "detail": detail}


def read(path):
    try:
        return Path(path).read_text().strip()
    except OSError:
        return ""


def output(*argv):
    try:
        result = subprocess.run(argv, capture_output=True, text=True, timeout=4)
        return result.stdout.strip() if result.returncode == 0 else ""
    except (OSError, subprocess.TimeoutExpired):
        return ""


check("kernel", "ok", platform.release())
kvm = Path("/dev/kvm")
try:
    kvm_stat = kvm.stat()
    usable = stat.S_ISCHR(kvm_stat.st_mode) and os.access(kvm, os.R_OK | os.W_OK)
    detail = f"{kvm} mode={stat.filemode(kvm_stat.st_mode)} gid={kvm_stat.st_gid} uid={os.geteuid()}"
except OSError as error:
    usable, detail = False, str(error)
check("kvm", "ok" if usable else "fail", detail if usable else detail + " (read/write character device required)")
nested = {p.parent.parent.name: read(p) for p in Path("/sys/module").glob("kvm_*/parameters/nested")}
enabled = any(v.lower() in ("1", "y", "yes") for v in nested.values())
check("nested_virtualization", "ok" if enabled else "warn", nested or "module setting unavailable")

abi = dict(line.split("=", 1) for line in read("/sys/kernel/smolvm_cow/abi").splitlines() if "=" in line)
supported = abi.get("abi_id") == "smolvm_cow_v1" and abi.get("syscall_nr") == "500" and platform.machine() == "x86_64"
backend = "Kernel CoW Fork" if supported else "Native Fork"
check("smolvm_cow_abi", "warn" if abi and not supported else "ok", abi or "absent")
check("auto_fork", "ok", backend + " for an eligible machine on this Worker")

controllers = read("/sys/fs/cgroup/cgroup.controllers").split()
check("cgroup_v2", "ok" if "memory" in controllers else "fail", controllers)
systemd = Path("/run/systemd/system").is_dir()
check("systemd", "ok" if systemd else "fail", "running" if systemd else "system manager unavailable")
props = output("systemctl", "show", "smolvmdeep.slice", "-p", "LoadState", "-p", "ActiveState",
               "-p", "FragmentPath", "-p", "MemoryHigh")
props = dict(line.split("=", 1) for line in props.splitlines() if "=" in line)
slice_status = "ok" if props.get("ActiveState") == "active" else "warn"
if props.get("MemoryHigh") not in (None, "", "infinity", "18446744073709551615"):
    slice_status = "fail"
check("smolvmdeep.slice", slice_status, props or "unavailable before Worker deployment")

mem_mib = next((int(line.split()[1]) // 1024 for line in read("/proc/meminfo").splitlines()
                if line.startswith("MemAvailable:")), 0)
check("available_memory_mib", "ok" if mem_mib >= 2048 else "warn", mem_mib)
data = Path(os.getenv("SANDBOX_ROLE_DATA") or "/var/lib")
try:
    free = shutil.disk_usage(data).free
    check("disk", "ok" if free else "fail", {"path": str(data), "available_bytes": free})
except OSError as error:
    check("disk", "fail", str(error))

release = Path(os.getenv("SANDBOX_INSTALL_ROOT") or "/opt/sandbox-platform") / "current"
for name in ("platformd", "sandbox-node", "sandboxctl", "smolvm", "smolvm-resourced"):
    candidates = [release / "bin" / name, release / name]
    if os.getenv("SANDBOX_BUNDLE_ROOT"):
        candidates.insert(0, Path(os.environ["SANDBOX_BUNDLE_ROOT"]) / name)
    path = shutil.which(name) or next((str(p) for p in candidates if p.is_file() and os.access(p, os.X_OK)), "")
    if not path:
        check(name, "warn", "missing from PATH and release directories")
        continue
    version = ""
    if name in ("sandboxctl", "smolvm", "smolvm-resourced"):
        version = output(path, "--version")
    else:
        # These daemons have no version subcommand. Read their release metadata.
        binary = Path(path).resolve()
        for parent in (binary.parent, binary.parent.parent):
            try:
                version = json.loads((parent / "release-manifest.json").read_text())["version"]
                break
            except (OSError, ValueError, KeyError, TypeError):
                pass
        if not version:
            version = next((line.split("vcs.revision=", 1)[1] for line in
                            output("go", "version", "-m", path).splitlines() if "vcs.revision=" in line), "")
    check(name, "ok" if version else "warn", {"path": path, "version": version or "unknown"})

ready = all(v["status"] != "fail" for v in checks.values())
if sys.argv[1] == "--json":
    print(json.dumps({"ready": ready, "auto_fork": backend, "checks": checks}))
else:
    for name, item in checks.items():
        print(f"{item['status'].upper():4}  {name}: {item['detail']}")
    print("Host prerequisites ready" if ready else "Host prerequisites need attention")
sys.exit(0 if ready else 1)
PY
