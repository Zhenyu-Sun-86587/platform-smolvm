#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != Darwin ]]; then
    echo "Run the Sandbox Menu tests on macOS 26 with the macOS 26 SDK." >&2
    exit 1
fi

source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/sandbox-menu-test.XXXXXXXX")
trap 'rm -rf "$test_dir"' EXIT

xcrun --sdk macosx swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors \
    -target "$(uname -m)-apple-macosx26.0" \
    "$source_dir/CLI.swift" "$source_dir/CLIModels.swift" "$source_dir/tools/TestSnapshotMenu.swift" \
    -o "$test_dir/test-snapshot-menu"
"$test_dir/test-snapshot-menu"
