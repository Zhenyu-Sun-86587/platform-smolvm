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

skill=/usr/local/share/sandbox-platform/skills/sandboxctl-guest/SKILL.md
support=/usr/local/share/sandbox-platform/agent-tools/claude
for target in /usr/local/bin/sandboxctl /usr/local/share/sandbox-platform/guest-relay.json "$skill" \
    /usr/local/sbin/sandboxctl-install-agent "$support/bridge.mjs" "$support/package.json" "$support/package-lock.json"; do
    target=$root$target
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
install -D -T -m 0644 -- "$source_dir/sandboxctl-guest/SKILL.md" "$root$skill"
install -D -T -m 0755 -- "$source_dir/install-agent.sh" "$root/usr/local/sbin/sandboxctl-install-agent"
for file in bridge.mjs package.json package-lock.json; do
    install -D -T -m 0644 -- "$source_dir/../agent-session-claude/$file" "$root$support/$file"
done
if [ "$(id -u)" = 0 ] && [ -x "$root/usr/sbin/runuser" ]; then
    chroot "$root" /bin/sh -s <"$source_dir/link-skill.sh"
fi
