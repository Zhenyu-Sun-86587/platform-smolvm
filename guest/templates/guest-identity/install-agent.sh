#!/bin/sh
set -eu
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
umask 022

codex_version=0.172.0
claude_version=2.1.332
agy_version=1.5.18
node_version=24.22.1
support=/usr/local/share/sandbox-platform/agent-tools

usage() {
    cat <<EOF
Usage: sandboxctl-install-agent codex|claude|antigravity [AGY_BINARY]

Install Codex $codex_version or the Claude Agent SDK with Claude Code $claude_version
from their official distributions. For Antigravity supply the original Linux
x86-64 agy $agy_version binary obtained from Google. Run inside the destination
Debian guest with sudo. Use the provider's normal login inside the guest.
EOF
}

fail() { printf '%s\n' "$*" >&2; exit 1; }

case "${1-}" in
    codex|claude) [ "$#" = 1 ] || { usage >&2; exit 2; } ;;
    antigravity) [ "$#" = 2 ] || { usage >&2; exit 2; } ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
esac
[ "$(id -u)" = 0 ] || fail 'Run inside the destination guest with sudo.'
[ "$(uname -s)" = Linux ] && [ "$(uname -m)" = x86_64 ] || fail 'This installer requires Linux x86-64.'

work=$(mktemp -d /opt/.sandboxctl-agent.XXXXXXXX)
temp=
trap 'if [ -n "$temp" ]; then rm -f -- "$temp"; fi; rm -rf -- "$work"' EXIT

fetch() {
    curl -fLsS --proto '=https' --proto-redir '=https' --retry 2 --connect-timeout 15 -o "$work/download" "$1"
    printf '%s  %s\n' "$2" "$work/download" | sha256sum -c --status || fail 'Provider archive checksum mismatch.'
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
        install -T -m 0755 -- "$2" "$work/agent"
        printf '%s  %s\n' 7c96ad8c944c1a8d195ca34d2041a3d74d5166c96662b52183b748a3c455d52f "$work/agent" |
            sha256sum -c --status || fail 'Expected the verified Antigravity Linux x86-64 binary.'
        [ "$("$work/agent" --version)" = "$agy_version" ] || fail 'Unexpected Antigravity version.'
        publish_binary /usr/local/bin/agy
        ;;
esac
printf '%s\n' 'Agent tool installed. Check the child with sandboxctl guest agent harnesses CHILD.'
