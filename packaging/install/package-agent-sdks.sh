#!/usr/bin/env bash
set -euo pipefail

if (( $# != 2 )); then
  printf 'Usage: %s OFFLINE_WORKSPACE OUTPUT_DIRECTORY\n' "${0##*/}" >&2
  exit 2
fi
workspace=$(realpath -- "$1")
checkout=$(realpath -- "$(dirname -- "$0")/../..")
output=$(realpath -m -- "$2")
stage=$(mktemp -d "${TMPDIR:-/tmp}/deepfork-agent-sdk.XXXXXXXX")
trap 'rm -r -- "$stage"' EXIT
mkdir -p -- "$stage/npm-cache" "$stage/typescript/automation" "$stage/python" "$stage/publish"
cp -a --reflink=auto "${DEEPFORK_NPM_CACHE:-/home/dev/.npm}/_cacache" "$stage/npm-cache/"
cp -a -- "$checkout"/sdk/typescript/{.npmignore,package.json,package-lock.json,tsconfig.json,src,test} "$stage/typescript/"
cp -a -- "$checkout"/sdk/typescript/automation/{README.md,package.json,package-lock.json,tsconfig.json,src} "$stage/typescript/automation/"
cp -a -- "$checkout"/sdk/python/{pyproject.toml,sandbox_platform} "$stage/python/"

node_tools() {
  local directory=$1
  shift
  sudo -n bwrap --unshare-net --ro-bind "$workspace/.build/builder231" / --proc /proc --dev /dev \
    --tmpfs /mnt --bind "$stage" /mnt/stage --ro-bind "$workspace/.build/toolchains/npm/package" /mnt/npm \
    --chdir "/mnt/stage/$directory" /usr/bin/setpriv --reuid="$(id -u)" --regid="$(id -g)" --clear-groups \
    /usr/bin/env PATH=/usr/local/bin:/usr/bin:/bin npm_config_cache=/mnt/stage/npm-cache \
    npm_config_offline=true /usr/local/bin/node /mnt/npm/bin/npm-cli.js "$@"
}

# Automation uses the declarations freshly built by Client.
for directory in typescript typescript/automation; do
  node_tools "$directory" ci --offline --ignore-scripts --no-audit --no-fund
  node_tools "$directory" run build
  node_tools "$directory" pack --offline --ignore-scripts --pack-destination /mnt/stage/publish --json > "$stage/${directory##*/}.json"
done

PIP_DISABLE_PIP_VERSION_CHECK=1 PYTHONDONTWRITEBYTECODE=1 python3 -m pip wheel --no-index \
  --no-build-isolation --no-deps --no-cache-dir --wheel-dir "$stage/publish" "$stage/python"

python3 - "$stage" <<'PY'
import json
import pathlib
import sys
import tarfile
import zipfile

stage = pathlib.Path(sys.argv[1])
client, = json.loads((stage / "typescript.json").read_text())
automation, = json.loads((stage / "automation.json").read_text())
for package, modules in (
    (client, ("agent-sessions", "node", "node-guest", "node-local-browser", "vsock")),
    (automation, ("index", "redact")),
):
    with tarfile.open(stage / "publish" / package["filename"], "r:gz") as npm:
        for name in modules:
            for suffix in (".js", ".d.ts"):
                assert npm.getmember("package/dist/" + name + suffix).size > 0

wheel, = (stage / "publish").glob("sandbox_platform-*.whl")
with zipfile.ZipFile(wheel) as python:
    for name in ("agent_sessions.py", "guest.py"):
        assert python.getinfo("sandbox_platform/" + name).file_size > 0
    metadata, = [path for path in python.namelist() if path.endswith(".dist-info/METADATA")]
    assert f"Version: {client['version']}" in python.read(metadata).decode().splitlines()
PY

mkdir -p -- "$output"
cp -- "$stage"/publish/* "$output/"
for artifact in "$stage"/publish/*; do
  sha256sum -- "$output/${artifact##*/}"
done
