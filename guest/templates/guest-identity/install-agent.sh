#!/bin/sh
set -eu
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
umask 022

codex_version=0.172.0
claude_version=2.1.332
agy_version=1.5.24
node_version=24.22.1
support=/usr/local/share/sandbox-platform/agent-tools

usage() {
    cat <<EOF
Usage: sandboxctl-install-agent codex|claude|antigravity

Install Codex $codex_version, the Claude Agent SDK with Claude Code $claude_version
or Antigravity $agy_version from their official distributions. Run inside the
destination Debian guest with sudo. Use the provider's normal login inside the guest.
EOF
}

fail() { printf '%s\n' "$*" >&2; exit 1; }

if [ "${1-}" = claude-code ]; then shift; set -- claude "$@"; fi
case "${1-}" in
    codex|claude|antigravity) [ "$#" = 1 ] || { usage >&2; exit 2; } ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
esac
[ "$(id -u)" = 0 ] || fail 'Run inside the destination guest with sudo.'
[ "$(uname -s)" = Linux ] && [ "$(uname -m)" = x86_64 ] || fail 'This installer requires Linux x86-64.'

exec 9>"/opt/.sandboxctl-install-$1.lock"
flock -w 240 9 || fail "Another $1 installation is still running."

work=$(mktemp -d /opt/.sandboxctl-agent.XXXXXXXX)
temp=
trap 'if [ -n "$temp" ]; then rm -f -- "$temp"; fi; rm -rf -- "$work"' EXIT

fetch() {
    curl -fLsS --proto '=https' --proto-redir '=https' --retry 2 --connect-timeout 15 --max-time 300 -o "$work/download" "$1"
    printf '%s  %s\n' "$2" "$work/download" | "${3:-sha256sum}" -c --status || fail 'Provider archive checksum mismatch.'
}

publish_binary() {
    target=$1
    if [ -e "$target" ] || [ -L "$target" ]; then
        cmp -s -- "$work/agent" "$target" || fail "$target already exists. Keep it or move it before installing this version."
        return
    fi
    temp=$(mktemp /usr/local/bin/.sandbox-agent.XXXXXXXX)
    install -T -m 0755 -- "$work/agent" "$temp"
    mv -nT -- "$temp" "$target"
    if [ -e "$temp" ]; then
        fail "$target appeared during installation."
    fi
    temp=
}

case "$1" in
    codex)
        if [ -e /usr/local/bin/codex ] || [ -L /usr/local/bin/codex ]; then
            [ -x /usr/local/bin/codex ] && [ "$(/usr/local/bin/codex --version)" = "codex-cli $codex_version" ] ||
                fail '/usr/local/bin/codex already exists. Keep it or move it before installing this version.'
            exit 0
        fi
        member=codex-x86_64-unknown-linux-musl
        fetch "https://github.com/openai/codex/releases/download/rust-v$codex_version/$member.tar.gz" \
            a2342a8f7f68f088be30620ccfe9cb84162c93a6b56177855961cda3ed6be392
        tar -xOzf "$work/download" "$member" >"$work/agent"
        chmod 0755 "$work/agent"
        [ "$("$work/agent" --version)" = "codex-cli $codex_version" ] || fail 'Unexpected Codex version.'
        publish_binary /usr/local/bin/codex
        ;;
    claude)
        destination=/opt/sandbox-agent-session-claude
        if [ -e "$destination" ] || [ -L "$destination" ]; then
            cmp -s "$support/claude/package-lock.json" "$destination/package-lock.json" &&
                cmp -s "$support/claude/bridge.mjs" "$destination/bridge.mjs" && [ -x "$destination/bin/node" ] &&
                [ -x "$destination/node_modules/@anthropic-ai/claude-agent-sdk-linux-x64/claude" ] ||
                fail "$destination already exists. Review that installation before replacing it."
            exit 0
        fi
        node=node-v$node_version-linux-x64
        fetch "https://nodejs.org/dist/v$node_version/$node.tar.xz" \
            6c172a9ab6718f7b801fb5a7bd486af2ee5e32758086a04b84fcce2aa77095e6
        tar --no-same-owner -xJf "$work/download" -C "$work"
        prepared=$work/$node
        cp -- "$support/claude/"* "$prepared/"
        "$prepared/bin/node" "$prepared/lib/node_modules/npm/bin/npm-cli.js" ci \
            --prefix "$prepared" --cache "$work/npm-cache" --userconfig /dev/null \
            --omit=dev --ignore-scripts --no-audit --no-fund
        native=$prepared/node_modules/@anthropic-ai/claude-agent-sdk-linux-x64/claude
        [ -x "$native" ] && [ "$("$native" --version)" = "$claude_version (Claude Code)" ] || fail 'Unexpected Claude Code version.'
        chmod 0755 "$prepared"
        mv -nT -- "$prepared" "$destination"
        [ ! -e "$prepared" ] || fail "$destination appeared during installation."
        ;;
    antigravity)
        if [ -e /usr/local/bin/agy ] || [ -L /usr/local/bin/agy ]; then
            [ -x /usr/local/bin/agy ] || fail '/usr/local/bin/agy already exists and is not executable.'
            case "$(/usr/local/bin/agy --version)" in
                "$agy_version"|1.5.18) exit 0 ;;
                *) fail '/usr/local/bin/agy already exists. Keep it or move it before installing this version.' ;;
            esac
        fi
        fetch 'https://storage.googleapis.com/antigravity-public/antigravity-cli/1.5.24-5270640559783936/linux-x64/cli_linux_x64.tar.gz' \
            00366289579d1e30e65a8b98ffff59ede938f3c2faf0b216701e2c78f0e9b71406026a93fced86aec98746e52f4c509cf7f5a2a96831d0441de1f34da1e20fe4 sha512sum
        tar -xOzf "$work/download" antigravity >"$work/agent"
        chmod 0755 "$work/agent"
        [ "$("$work/agent" --version)" = "$agy_version" ] || fail 'Unexpected Antigravity version.'
        publish_binary /usr/local/bin/agy
        ;;
esac
printf '%s\n' 'Agent tool installed. Check the child with sandboxctl guest agent harnesses CHILD.'
