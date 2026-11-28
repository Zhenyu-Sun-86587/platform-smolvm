#!/bin/sh
set -eu

if [ "$#" -ne 3 ]; then
    echo "usage: $0 GUEST_ROOTFS NODE_BINARY LOCKED_NODE_MODULES" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
node=$(realpath -e -- "$2")
dependencies=$(realpath -e -- "$3")
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
destination=$root/opt/sandbox-agent-session-claude

if [ "$root" = / ] || [ ! -d "$root" ] || [ ! -x "$node" ]; then
    echo "expected a prepared Guest rootfs and executable Node runtime" >&2
    exit 2
fi
for target in "$destination/bin/node" "$destination/bridge.mjs" "$destination/node_modules"; do
    case "$(realpath -m -- "$target")" in
        "$root"/*) ;;
        *)
            echo "Claude SDK installation path escapes the Guest rootfs" >&2
            exit 2
            ;;
    esac
done

architecture=$("$node" -p 'process.arch')
"$node" -e 'process.exit(Number(process.versions.node.split(".")[0]) >= 22 ? 0 : 1)'
sdk=$dependencies/@anthropic-ai/claude-agent-sdk/package.json
native=$dependencies/@anthropic-ai/claude-agent-sdk-linux-$architecture/claude
if [ "$("$node" -p 'require(process.argv[1]).version' "$sdk")" != 0.3.332 ] || [ ! -x "$native" ]; then
    echo "expected Claude Agent SDK 0.3.332 and its Linux glibc native CLI" >&2
    exit 2
fi

install -d "$destination/bin" "$destination/node_modules"
install -m 0755 -- "$node" "$destination/bin/node"
install -m 0644 -- "$here/bridge.mjs" "$destination/bridge.mjs"
cp -a -- "$dependencies/." "$destination/node_modules/"
