#!/bin/sh
set -eu

if [ "$#" != 6 ]; then
    echo "usage: $0 ROOTFS NODE_BINARY PYTHON_PREFIX RUNNER_NODE_MODULES AUTOMATION_PACKAGE CLIENT_PACKAGE" >&2
    exit 2
fi

root=$1
node=$2
python=$3
dependencies=$4
automation=$5
client=$6
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
destination="${root%/}/opt/sandbox-automation"

test -d "$root"
test "$("$node" --version)" = v24.22.1
case "$("$python/bin/python3" --version)" in
    'Python 3.12.'*) ;;
    *) echo "expected CPython 3.12" >&2; exit 2 ;;
esac
test -f "$automation/dist/redact.js"
test -f "$client/dist/vsock.js"
test -f "$dependencies/typescript/lib/typescript.js"
test -f "$dependencies/cron-parser/package.json"
install -d "$destination/bin" "$destination/python" "$destination/node_modules/@sandbox-platform" "${root%/}/usr/local/bin"
install -m 0755 "$node" "$destination/bin/node"
cp -a "$python/." "$destination/python/"
cp -a "$dependencies/." "$destination/node_modules/"
for name in automation client; do
    source_dir=$automation
    if [ "$name" = client ]; then source_dir=$client; fi
    package_dir="$destination/node_modules/@sandbox-platform/$name"
    install -d "$package_dir"
    install -m 0644 "$source_dir/package.json" "$package_dir/package.json"
    cp -a "$source_dir/dist" "$package_dir/"
done
install -m 0644 "$here/preflight.mjs" "$here/runner.mjs" "$here/objects.mjs" "$here/schedule.mjs" "$destination/"
install -m 0755 "$here/sandbox-automation" "${root%/}/usr/local/bin/sandbox-automation"
