#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
    echo "usage: install.sh GUEST_ROOTFS BINARY_DIR" >&2
    exit 2
fi

source_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(realpath -e -- "$1")
binary=$(realpath -e -- "$2")/sandboxctl
if [ "$root" = / ] || [ ! -d "$root" ] || [ ! -x "$binary" ]; then
    echo "a prepared Guest rootfs and executable sandboxctl are required" >&2
    exit 2
fi

for target in "$root/usr/local/bin/sandboxctl" "$root/usr/local/share/sandbox-platform/guest-relay.json"; do
    resolved=$(realpath -m -- "$target")
    case "$resolved" in
        "$root"/*) ;;
        *)
            printf 'Guest installation path escapes the rootfs %s\n' "$target" >&2
            exit 2
            ;;
    esac
done

install -D -T -m 0755 -- "$binary" "$root/usr/local/bin/sandboxctl"
install -D -T -m 0644 -- "$source_dir/guest-relay.json" "$root/usr/local/share/sandbox-platform/guest-relay.json"
