#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != Darwin ]]; then
    echo "Build Sandbox Menu.app on macOS with Xcode Command Line Tools." >&2
    exit 1
fi

source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repository=$(cd "$source_dir/../.." && pwd)
output=${1:-"$PWD/.build/macos"}
mkdir -p "$output"
output=$(cd "$output" && pwd)
final="$output/Sandbox Menu.app"
if [[ -e "$final" || -L "$final" ]]; then
    echo "Choose an output directory without an existing Sandbox Menu.app." >&2
    exit 1
fi

build_dir=$(mktemp -d "$output/.sandbox-menu.XXXXXXXX")
trap 'rm -rf "$build_dir"' EXIT
app="$build_dir/Sandbox Menu.app"
contents="$app/Contents"
mkdir -p "$contents/MacOS" "$contents/Helpers" "$contents/Resources" "$build_dir/AppIcon.iconset"
cp "$source_dir/Info.plist" "$contents/Info.plist"
if [[ -n ${DEEPFORK_RELEASE_TAG:-} ]]; then
    /usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $DEEPFORK_RELEASE_TAG" "$contents/Info.plist"
fi

# Render on the build host, including when packaging the other architecture.
xcrun swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors -O -target "$(uname -m)-apple-macos13.0" \
    "$source_dir/tools/GenerateAppIcon.swift" -o "$build_dir/generate-icon"
"$build_dir/generate-icon" "$build_dir/AppIcon.iconset"
/usr/bin/iconutil -c icns "$build_dir/AppIcon.iconset" -o "$contents/Resources/AppIcon.icns"

arch=${SANDBOX_MENU_ARCH:-$(uname -m)}
case "$arch" in
    arm64) go_arch=arm64 ;;
    x86_64) go_arch=amd64 ;;
    *) echo "Unsupported Mac architecture $arch" >&2; exit 1 ;;
esac

(
    cd "$repository"
    ldflags=""
    if [[ -n ${DEEPFORK_RELEASE_TAG:-} ]]; then
        ldflags="-s -w -X sandbox-platform/internal/buildinfo.Version=$DEEPFORK_RELEASE_TAG"
    fi
    CGO_ENABLED=0 GOOS=darwin GOARCH="$go_arch" go build -mod=readonly -buildvcs=false -trimpath \
        -ldflags="$ldflags" -o "$contents/Helpers/sandboxctl" ./cmd/sandboxctl
)
xcrun swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors -O -target "$arch-apple-macos13.0" \
    "$source_dir/CLI.swift" "$source_dir/Terminal.swift" "$source_dir/Popover.swift" \
    "$source_dir/LoginItem.swift" "$source_dir/Settings.swift" "$source_dir/main.swift" -framework ServiceManagement \
    -o "$contents/MacOS/SandboxMenu"
/usr/bin/plutil -lint "$contents/Info.plist" "$source_dir/SandboxMenu.entitlements"

identity=${SANDBOX_MENU_SIGN_IDENTITY:--}
declare -a sign_options=()
if [[ "$identity" != - ]]; then
    sign_options=(--options runtime --timestamp)
else
    sign_options=(--timestamp=none)
fi
/usr/bin/codesign --force --sign "$identity" "${sign_options[@]}" "$contents/Helpers/sandboxctl"
/usr/bin/codesign --force --sign "$identity" "${sign_options[@]}" \
    --entitlements "$source_dir/SandboxMenu.entitlements" "$app"
/usr/bin/codesign --verify --deep --strict --verbose=2 "$app"
mv "$app" "$final"
printf '%s\n' "$final"
