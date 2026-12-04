#!/usr/bin/env bash
set -euo pipefail

if [[ $(uname -s) != Darwin || $# != 2 ]]; then
    echo "Usage on macOS 26: $0 EXPORTED_VERSIONS_JSON MENU_COMMAND_JSON" >&2
    exit 2
fi

source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
export SDK_MENU_INPUT="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
export SDK_MENU_RECEIPT="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
[[ -f "$SDK_MENU_INPUT" && ! -e "$SDK_MENU_RECEIPT" ]]
temporary=$(mktemp -d "${TMPDIR:-/tmp}/sdk-snapshot-menu.XXXXXXXX")
trap 'rm -rf "$temporary"' EXIT
app="$temporary/Snapshot Menu Test.app"
mkdir -p "$app/Contents/"{MacOS,Helpers} "$temporary/config"
cp "$source_dir/Info.plist" "$app/Contents/Info.plist"
/usr/libexec/PlistBuddy -c 'Set :CFBundleIdentifier org.smolvm.sandbox-menu.snapshot-test' "$app/Contents/Info.plist"
install -m 755 "$source_dir/tools/snapshot-menu-record.py" "$app/Contents/Helpers/sandboxctl"

sources=()
for file in "$source_dir"/*.swift; do
    if [[ $(basename "$file") != SandboxMenuApp.swift ]]; then
        sources+=("$file")
    fi
done
xcrun --sdk macosx swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors \
    -target "$(uname -m)-apple-macosx26.0" "${sources[@]}" "$source_dir/tools/TestSnapshotMenuLive.swift" \
    -framework SwiftUI -framework AppKit -framework ServiceManagement -framework Vision -o "$app/Contents/MacOS/SandboxMenu"
"$app/Contents/MacOS/SandboxMenu" --profile fixture --config-dir "$temporary/config"
test -s "$SDK_MENU_RECEIPT"
