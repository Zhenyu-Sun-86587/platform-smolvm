#!/usr/bin/env bash
set -euo pipefail

repo=$(cd -- "$(dirname -- "$0")/../.." && pwd)
if [[ $# == 4 && $2 == --managed ]]; then
    version=$1
    inputs=$(realpath -e "$3")
    output=$(realpath -m "$4")
    [[ $version =~ ^[0-9]+[.][0-9]+[.][0-9]+([.-][a-zA-Z0-9]+)*$ && ! -e $output ]]
    work=$(mktemp -d "$(dirname -- "$output")/.sandbox-release.XXXXXX")
    trap 'rm -rf -- "$work"' EXIT
    if [[ -e $repo/.git ]]; then
        [[ -z $(git -C "$repo" status --porcelain) ]] || { echo "Platform release source must be clean" >&2; exit 1; }
        commit=$(git -C "$repo" rev-parse HEAD)
    else
        # archive-release.sh provides the commit it resolved and extracted.
        commit=${SANDBOX_RELEASE_ARCHIVE_COMMIT:?Managed source archive requires its resolved Git commit}
    fi
    python3 -B - "$repo" "$commit" "$version" "$inputs" "$work" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile

repo, commit, version, input_file, stage = sys.argv[1:]
repo, stage = Path(repo), Path(stage)
sys.path.insert(0, str(repo / "packaging/deep"))
from bundle import verify_bundle
from bundle_inputs import BundleError, fields, file_digest, read_json, require, unique_object
from catalog_readers import supports_schema
from managed_evidence import EVIDENCE, SYSTEM_TEMPLATE

role_units = {
    "control": ["sandbox-control@.service"],
    "worker": ["sandbox-worker@.service", "sandbox-worker-serve@.service", "sandbox-node-managed@.service", "smolvmdeep.slice"],
    "proxy": ["sandbox-proxy@.service"],
}
compiled_commands = {
    "bin/platformd": "platformd",
    "bin/sandboxctl": "sandboxctl",
    "bin/sandbox-node": "sandbox-node",
    "guest/bin/sandboxctl": "sandboxctl",
    "guest/bin/sandbox-git-credential": "sandbox-git-credential",
    "guest/bin/sandbox-agent-session": "sandbox-agent-session",
    "guest/bin/taskd": "sandbox-taskd",
    "guest/bin/taskctl": "sandbox-taskctl",
    "guest/bin/task-runner": "sandbox-task-runner",
}
required_components = compiled_commands.keys() | {
    "guest/packages/automation.tgz", "guest/packages/client.tgz", "composio/bin/node",
}


def run(*args):
    return subprocess.check_output(args, text=True, env={**os.environ, "GOTOOLCHAIN": "local"}).strip()


def checksum(filename):
    if filename.stat().st_size == 0:
        return hashlib.sha256(b"").hexdigest()
    return file_digest(filename)[0]


def source_path(raw, name):
    require(isinstance(raw, str) and Path(raw).is_absolute(), f"{name} must be an absolute source path")
    return Path(raw).resolve(strict=True)


def copy(source, name):
    require(source.is_file(), f"{name} requires a regular source file")
    dest = stage / name
    dest.parent.mkdir(parents=True, exist_ok=True)
    require(not dest.exists(), f"duplicate release member {name}")
    subprocess.run(("cp", "--reflink=auto", "--", str(source), str(dest)), check=True)
    dest.chmod(0o755 if source.stat().st_mode & 0o111 else 0o644)


def write_json(filename, value):
    filename.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def check_binary(filename, command):
    lines = [line.split() for line in run("go", "version", "-m", str(filename)).splitlines()[1:]]
    settings = {line[1] for line in lines if len(line) >= 2 and line[0] == "build"}
    require(["path", f"sandbox-platform/cmd/{command}"] in lines and {
        "GOOS=linux", "GOARCH=amd64", f"vcs.revision={commit}", "vcs.modified=false",
    } <= settings, f"{command} does not identify the exact clean Linux/amd64 platform source")
    require(filename.stat().st_mode & 0o111, f"{command} is not executable")


def copy_composio(modules):
    src = repo / "internal/composio/worker"
    names = ("worker.mjs", "connections.mjs", "catalogue.mjs", "package.json", "package-lock.json")
    for name in names:
        copy(src / name, f"composio/{name}")
    lock = json.loads((src / "package-lock.json").read_text(encoding="utf-8"), object_pairs_hook=unique_object)
    require(lock.get("lockfileVersion") == 3 and isinstance(lock.get("packages"), dict), "invalid Composio npm lock")
    for name, package in lock["packages"].items():
        if not name or package.get("dev"):
            continue
        require(name.startswith("node_modules/"), "invalid Composio npm lock path")
        path = modules / name.removeprefix("node_modules/") / "package.json"
        if package.get("optional") and not path.exists():
            continue
        installed = json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique_object)
        require(installed["version"] == package["version"], f"Composio dependency {name} differs from the npm lock")
    require(modules.is_dir(), "Composio production node_modules is missing")
    for directory, folders, files in os.walk(modules):
        root = Path(directory)
        if root == modules:
            # npm creates executable links and an internal cache index. The
            # Composio worker imports its dependencies directly.
            folders[:] = [name for name in folders if name != ".bin"]
            files = [name for name in files if name != ".package-lock.json"]
        require(not any((root / name).is_symlink() for name in folders + files), "Composio dependency tree contains a symlink")
        for filename in sorted(files):
            path = root / filename
            copy(path, f"composio/node_modules/{path.relative_to(modules).as_posix()}")


def package():
    inputs = read_json(Path(input_file))
    fields(inputs, "source_commits runtime_bundle worker_kernel_archive_source components composio_node_modules", "managed release inputs")
    commits = inputs["source_commits"]
    fields(commits, "platform runtime libkrun libkrunfw worker_kernel_archive", "release source commits")
    require(all(isinstance(value, str) and re.fullmatch("[0-9a-f]{40}", value) for value in commits.values()),
            "the release requires five exact Git commits")
    require(commits["platform"] == commit, "the release platform commit differs from the build source")
    kernel = source_path(inputs["worker_kernel_archive_source"], "worker_kernel_archive_source")
    require(run("git", "-C", str(kernel), "rev-parse", "--show-toplevel") == str(kernel)
            and run("git", "-C", str(kernel), "rev-parse", "HEAD") == commits["worker_kernel_archive"]
            and not run("git", "-C", str(kernel), "status", "--porcelain"),
            "Worker kernel archive is not the exact clean Git source")
    bundle = source_path(inputs["runtime_bundle"], "runtime_bundle")
    digest = verify_bundle(bundle)
    bundle_manifest = read_json(bundle / "runtime-bundle.json")
    for role, name in (("runtime", "smolvm"), ("libkrun", "libkrun"), ("libkrunfw", "libkrunfw")):
        require(commits[role] == bundle_manifest["sources"][name]["commit"], f"{name} commit differs from the Bundle")
    require("system-debian-v1" in bundle_manifest["guest"]["boot_profiles"] and (bundle / SYSTEM_TEMPLATE).is_file(),
            "the managed release requires measured System Guest evidence")
    with tarfile.open(bundle / "sources/smolvm.tar.gz", "r:gz") as archive:
        require(archive.pax_headers.get("comment") == commits["runtime"], "Runtime archive provenance differs from the Bundle")
        with archive.extractfile("Cargo.toml") as cargo, archive.extractfile("crates/smolvm-resourced/src/catalog.rs") as catalog:
            runtime_version, = re.findall(r'^version = "([0-9.]+)"$', cargo.read().decode(), re.M)
            worker_schema = max(map(int, re.findall(r'tx\.pragma_update\(None, "user_version", ([0-9]+)\)\?', catalog.read().decode())))
    schema = max(int(p.name.split("_", 1)[0]) for p in (repo / "migrations").glob("[0-9]*_*.sql"))
    require(supports_schema("platform", schema) and supports_schema("worker", worker_schema),
            "deploy observer and historical Bundle tools must support the release catalog schemas")
    components = inputs["components"]
    require(isinstance(components, dict) and required_components <= components.keys(), "required managed release components are missing")
    for name, source in sorted(components.items()):
        require(name in required_components or (re.fullmatch(r"(guest|client|metadata)/[A-Za-z0-9@._+/-]+", name)
                and all(part not in {"", ".", ".."} for part in name.split("/"))), f"unexpected release component destination {name}")
        source = source_path(source, name)
        require(source.is_file() and source.stat().st_size > 0, f"{name} must be a nonempty regular file")
        if name in compiled_commands:
            check_binary(source, compiled_commands[name])
        if name == "composio/bin/node":
            node_version = re.fullmatch(r"v([0-9]+)\.([0-9]+)\.([0-9]+)", run(str(source), "--version"))
            require(node_version and tuple(map(int, node_version.groups())) >= (22, 22, 3), "Composio requires Node 22.22.3 or newer")
        copy(source, name)
    evidence = read_json(bundle / EVIDENCE)
    require(evidence["platformd_sha256"] == "sha256:" + checksum(stage / "bin/platformd"),
            "the packaged platformd differs from the measured managed System Guest release")
    require(run(str(stage / "bin/sandboxctl"), "--version") == f"sandboxctl version {version}",
            "packaged sandboxctl is not stamped with the release version")
    copy_composio(source_path(inputs["composio_node_modules"], "composio_node_modules"))
    subprocess.run(("cp", "-a", "--reflink=auto", "--", str(bundle), str(stage / "runtime")), check=True)
    for unit in sorted(set().union(*map(set, role_units.values()))):
        copy(repo / "packaging/systemd" / unit, f"systemd/{unit}")
    copy(repo / "packaging/install/install.sh", "install.sh")
    copy(repo / "packaging/install/README.md", "MAINTENANCE.md")
    copy(repo / "packaging/install/deploy.managed.example.yaml", "deploy.example.yaml")
    copy(repo / "packaging/install/config.example.yaml", "config.example.yaml")
    for name in ("console-source.tar.gz", "console-notices.txt"):
        copy(repo / "web/dist/assets" / name, f"client/web/{name}")
    pins = {f"runtime/{entry['path']}": entry["sha256"] for entry in bundle_manifest["artifacts"]}
    files = {}
    for filename in sorted(stage.rglob("*")):
        require(not filename.is_symlink(), "managed release contains a symlink")
        if filename.is_dir():
            continue
        name = filename.relative_to(stage).as_posix()
        require(re.fullmatch(r"[A-Za-z0-9@._+/-]+", name), f"unsupported release path {name}")
        files[name] = checksum(filename)
        if name in pins:
            require(files[name] == pins[name], f"copied RuntimeBundle artifact {name} differs")
    manifest = {
        "format": 2, "version": version, "schema_version": schema, "worker_schema_version": worker_schema,
        "runtime_version": runtime_version, "architecture": "amd64", "source_commits": commits,
        "runtime_bundle": {
            "manifest": "runtime/runtime-bundle.json", "digest": digest,
            "state_reader_id": bundle_manifest["contracts"]["state_reader_id"],
        },
        "files": [{"path": name, "sha256": sha} for name, sha in files.items()],
        "roles": {
            "control": ["bin/platformd", "bin/sandboxctl", *[name for name in files if name.startswith("composio/")]],
            "worker": ["bin/sandbox-node", "bin/sandboxctl", *[name for name in files if name.startswith(("runtime/", "guest/"))]],
            "proxy": ["bin/sandboxctl"],
        },
    }
    for role, units in role_units.items():
        manifest["roles"][role].extend(f"systemd/{unit}" for unit in units)
        manifest["roles"][role].sort()
    write_json(stage / "release-manifest.json", manifest)


try:
    package()
except (BundleError, OSError, KeyError, ValueError, TypeError, tarfile.TarError, subprocess.CalledProcessError) as error:
    sys.exit(f"managed release: {error}")
PY
    chmod 0755 "$work"
    mv -nT "$work" "$output"
    test ! -e "$work"
    exit 0
fi
gates="$repo/packaging/managed-template-gates.json"
if [[ $# == 2 ]]; then
    version=$1
    output=$(realpath -m "$2")
    basename=$(jq -r '.default_archive.basename' "$gates")
    default_digest=$(jq -r '.default_archive.sha256' "$gates")
    template=$(realpath -m "${SANDBOX_MANAGED_TEMPLATE_DIR:-/var/lib/smolvm-phase1-images}/$basename")
    if [[ ! -f "$template" || $(sha256sum "$template" | cut -d ' ' -f 1) != "$default_digest" ]]; then
        echo "Verified default template $basename is missing or has a different SHA-256. Set SANDBOX_MANAGED_TEMPLATE_DIR to its directory or supply an archive explicitly." >&2
        exit 2
    fi
elif [[ $# == 3 ]]; then
    version=$1
    template=$(realpath "$2")
    output=$(realpath -m "$3")
else
    echo "Usage: $0 VERSION [MANAGED_TEMPLATE.tar] OUTPUT_DIRECTORY" >&2
    echo "       $0 VERSION --managed INPUTS.json OUTPUT_DIRECTORY" >&2
    exit 2
fi
[[ $version =~ ^[0-9]+[.][0-9]+[.][0-9]+([.-][a-zA-Z0-9]+)*$ ]]
[[ -f "$template" && ! -e "$output" ]]
work=$(mktemp -d "$(dirname -- "$output")/.sandbox-release.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
cd "$repo"
mkdir "$work/bin" "$work/systemd"
for executable in platformd sandboxctl sandbox-node; do
    CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -trimpath \
        -ldflags "-X sandbox-platform/internal/buildinfo.Version=$version" \
        -o "$work/bin/$executable" "./cmd/$executable"
done
cp packaging/runtime-manifest.json "$work/runtime-manifest.json"
cp packaging/systemd/{platformd.service,sandbox-node.service,sandbox-node.example.yaml,smolvm-serve.service,smolvm-status.socket,smolvm-status@.service,grant-runtime-socket,read-runtime-status} "$work/systemd/"
cp packaging/install/install.sh "$work/install.sh"
cp packaging/install/config.example.yaml "$work/config.example.yaml"
cp "$template" "$work/managed-template.tar"
cd "$work"
template_hash=$(sha256sum managed-template.tar | cut -d ' ' -f 1)
runtime_version=$(jq -r .version runtime-manifest.json)
jq -n --arg digest "$template_hash" --arg runtime "$runtime_version" --slurpfile gates "$gates" '
  ($gates[0].archives[$digest] | if .runtime_version == $runtime and .architecture == "amd64" then . else null end) as $gate
  | (($gate.catalog_version // 1)
      | if type == "number" and . >= 1 and . == floor then . else error("invalid template catalog_version") end) as $catalog_version
  | ("debian-managed-" + $digest[0:12]) as $name
  | [{
      template_id:($name + (if $catalog_version == 1 then "" else "-v" + ($catalog_version | tostring) end)),
      name:$name, version:$catalog_version, image_digest:("sha256:" + $digest),
      spec:({local_image:($name + ".tar")}
          + (if $gate == null then {} else {verification_evidence:$gate.evidence} end)),
      capabilities:(reduce ($gate.capabilities // [])[] as $name ({};
          .[$name] = {supported:true, verified_profile:$gate.verified_profile}))
    } + (if $gate == null then {} else {guest_release:"Debian 12", verified_at:$gate.verified_at} end)]
' > templates.json
members=(bin/platformd bin/sandboxctl bin/sandbox-node systemd/sandbox-node.service systemd/sandbox-node.example.yaml runtime-manifest.json systemd/platformd.service
    systemd/smolvm-serve.service systemd/smolvm-status.socket systemd/smolvm-status@.service
    systemd/grant-runtime-socket systemd/read-runtime-status install.sh config.example.yaml
    managed-template.tar templates.json)
files=$(sha256sum "${members[@]}" | jq -Rn '[inputs | capture("(?<sha256>[a-f0-9]{64})  (?<path>.+)")]')
schema=$(find "$repo/migrations" -maxdepth 1 -name '[0-9]*_*.sql' -printf '%f\n' | cut -d_ -f1 | sort -n | tail -1)
schema=$((10#$schema))
jq -n --arg version "$version" --arg runtime "$runtime_version"     --argjson schema "$schema" --argjson files "$files"     '{format:1, version:$version, schema_version:$schema, runtime_version:$runtime, architecture:"amd64", files:$files}' > release-manifest.json
mv -nT "$work" "$output"
test ! -e "$work"
