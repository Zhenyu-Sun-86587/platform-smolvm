#!/usr/bin/env bash
set -euo pipefail
umask 022

if (( $# != 2 )); then
    printf 'Usage: %s OFFLINE_WORKSPACE OUTPUT_DIRECTORY\n' "${0##*/}" >&2
    exit 2
fi
workspace=$(realpath -- "$1")
scripts=$(realpath -- "$(dirname -- "$0")")
source_dir="$scripts/../../internal/composio/worker"
output=$(realpath -m -- "$2")
test ! -e "$output"
stage=$(mktemp -d "$(dirname -- "$output")/.composio-build.XXXXXXXX")
trap 'rm -r -- "$stage"' EXIT
mkdir "$stage/npm-cache" "$stage/worker" "$stage/component"
cp -a --reflink=auto "${DEEPFORK_NPM_CACHE:-$HOME/.npm}/_cacache" "$stage/npm-cache/"
cp -- "$source_dir"/{package.json,package-lock.json} "$stage/worker/"

offline="$workspace/.build/builder231"
sudo -n bwrap --unshare-net --ro-bind "$offline" / --proc /proc --dev /dev \
    --tmpfs /mnt --bind "$stage" /mnt/stage --ro-bind "$workspace/.build/toolchains/npm/package" /mnt/npm \
    --chdir /mnt/stage/worker /usr/bin/setpriv --reuid="$(id -u)" --regid="$(id -g)" --clear-groups \
    /usr/bin/env PATH=/usr/local/bin:/usr/bin:/bin npm_config_cache=/mnt/stage/npm-cache \
    /usr/local/bin/node /mnt/npm/bin/npm-cli.js ci --offline --omit=dev --ignore-scripts --no-audit --no-fund

python3 -B "$scripts/composio_release.py" "$source_dir" "$stage/worker/node_modules" "$offline/usr/local/bin/node" "$stage/component"
chmod 755 "$stage/component"
mv -T -- "$stage/component" "$output"
