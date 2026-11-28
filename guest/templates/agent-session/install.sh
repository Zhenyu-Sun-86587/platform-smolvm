#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
    echo "usage: install.sh GUEST_ROOTFS AGENT_SESSION_BINARY" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
binary=$(realpath -e -- "$2")
destination=$root/usr/local/bin/sandbox-agent-session

if [ "$root" = / ] || [ ! -d "$root" ] || [ ! -x "$binary" ]; then
    echo "expected a prepared Guest rootfs and an executable adapter" >&2
    exit 2
fi
case "$(realpath -m -- "$destination")" in
    "$root"/*) ;;
    *)
        echo "adapter path escapes the Guest rootfs" >&2
        exit 2
        ;;
esac

install -D -m 0755 -- "$binary" "$destination"
