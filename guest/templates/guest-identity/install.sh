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

skills=/usr/local/share/sandbox-platform/skills
support=/usr/local/share/sandbox-platform/agent-tools/claude
clipboard=/usr/local/share/sandbox-platform/agent-tools/clipboard
for target in /usr/local/bin/sandboxctl /usr/local/share/sandbox-platform/guest-relay.json \
    "$skills/sandboxctl-guest/SKILL.md" "$skills/sandboxctl-automation/SKILL.md" "$skills/sandboxctl-desktop/SKILL.md" \
    /etc/profile.d/sandbox-device-clipboard.sh "$clipboard/xclip" \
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
for name in sandboxctl-guest sandboxctl-automation sandboxctl-desktop; do
    install -D -T -m 0644 -- "$source_dir/$name/SKILL.md" "$root$skills/$name/SKILL.md"
done
install -D -T -m 0755 -- "$source_dir/install-agent.sh" "$root/usr/local/sbin/sandboxctl-install-agent"
install -D -T -m 0755 -- "$source_dir/clipboard/xclip" "$root$clipboard/xclip"
install -D -T -m 0644 -- "$source_dir/clipboard/profile.sh" "$root/etc/profile.d/sandbox-device-clipboard.sh"
for file in bridge.mjs package.json package-lock.json; do
    install -D -T -m 0644 -- "$source_dir/../agent-session-claude/$file" "$root$support/$file"
done
if [ "$(id -u)" = 0 ] && [ -x "$root/usr/sbin/runuser" ]; then
    chroot "$root" /bin/sh -s <"$source_dir/link-skill.sh"
fi
