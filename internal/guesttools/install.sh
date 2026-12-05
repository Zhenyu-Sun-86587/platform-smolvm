#!/bin/sh
set -eu
export PATH=/usr/sbin:/usr/bin:/sbin:/bin

stage=$1
payload_sha=$2
release_sha=$3
skill=/usr/local/share/sandbox-platform/skills/sandboxctl-guest
support=/usr/local/share/sandbox-platform/agent-tools

# Stage each replacement on the destination filesystem for atomic renames.
tmp=
receipt_tmp=
clean() {
    for file in "$tmp" "$receipt_tmp"; do
        if [ -n "$file" ]; then rm -f -- "$file"; fi
    done
}
replace() {
    tmp=$(mktemp "$(dirname -- "$2")/.sandbox-release.XXXXXXXX")
    install -T -m "$3" -- "$1" "$tmp"
    mv -fT -- "$tmp" "$2"
    tmp=
}
trap clean EXIT
umask 022
printf '%s  %s\n' "$payload_sha" "$stage/guest-tools.tar.gz" | sha256sum -c --status
tar --no-same-owner -xzf "$stage/guest-tools.tar.gz" -C "$stage"
"$stage/sandboxctl" --version >/dev/null
mkdir -p -- /usr/local/bin /usr/local/sbin /etc/profile.d "$skill" "$support/claude" "$support/clipboard" \
    "$skill/../sandboxctl-automation" "$skill/../sandboxctl-desktop"
receipt_tmp=$(mktemp "$skill/.release.XXXXXXXX")
printf '%s\n' "$release_sha" >"$receipt_tmp"
chmod 0644 "$receipt_tmp"
for file in bridge.mjs package.json package-lock.json; do
    replace "$stage/claude/$file" "$support/claude/$file" 0644
done
replace "$stage/sandboxctl-install-agent" /usr/local/sbin/sandboxctl-install-agent 0755
replace "$stage/clipboard-xclip" "$support/clipboard/xclip" 0755
replace "$stage/clipboard-profile.sh" /etc/profile.d/sandbox-device-clipboard.sh 0644
replace "$stage/SKILL.md" "$skill/SKILL.md" 0644
replace "$stage/automation-SKILL.md" "$skill/../sandboxctl-automation/SKILL.md" 0644
replace "$stage/desktop-SKILL.md" "$skill/../sandboxctl-desktop/SKILL.md" 0644
if [ -f "$stage/sandbox-agent-session" ]; then
    replace "$stage/sandbox-agent-session" /usr/local/bin/sandbox-agent-session 0755
fi
replace "$stage/sandboxctl" /usr/local/bin/sandboxctl 0755
ln -sfnT -- sandboxctl /usr/local/bin/pock
