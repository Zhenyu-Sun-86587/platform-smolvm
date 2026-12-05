#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != Darwin ]]; then
    echo "Build Sandbox Menu.app on macOS 26 or later with the macOS 26 SDK." >&2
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
install -m 0644 "$repository/web/src/pocket-a2.png" "$contents/Resources/PocketMark.png"
if [[ -n ${DEEPFORK_RELEASE_TAG:-} ]]; then
    /usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $DEEPFORK_RELEASE_TAG" "$contents/Info.plist"
fi

# Render on the build host, including when packaging the other architecture.
xcrun swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors -O -target "$(uname -m)-apple-macosx26.0" \
    "$source_dir/tools/GenerateAppIcon.swift" -o "$build_dir/generate-icon"
"$build_dir/generate-icon" "$build_dir/AppIcon.iconset" "$repository/web/src/pocket-a2-light.png"
/usr/bin/iconutil -c icns "$build_dir/AppIcon.iconset" -o "$contents/Resources/AppIcon.icns"

case ${SANDBOX_MENU_ARCH:-universal} in
    universal) architectures=(arm64 x86_64) ;;
    arm64|x86_64) architectures=("$SANDBOX_MENU_ARCH") ;;
    *) echo "Unsupported Mac architecture $SANDBOX_MENU_ARCH" >&2; exit 1 ;;
esac

ldflags=""
if [[ -n ${DEEPFORK_RELEASE_TAG:-} ]]; then
    ldflags="-s -w -X sandbox-platform/internal/buildinfo.Version=$DEEPFORK_RELEASE_TAG"
fi
cli_binaries=()
menu_binaries=()
for arch in "${architectures[@]}"; do
    go_arch=$arch
    if [[ $arch == x86_64 ]]; then go_arch=amd64; fi
    cli_binaries+=("$build_dir/sandboxctl-$arch")
    menu_binaries+=("$build_dir/SandboxMenu-$arch")
    (
        cd "$repository"
        CGO_ENABLED=0 GOOS=darwin GOARCH="$go_arch" go build -mod=readonly -buildvcs=false -trimpath \
            -ldflags="$ldflags" -o "$build_dir/sandboxctl-$arch" ./cmd/sandboxctl
    )
    xcrun swiftc -swift-version 5 -strict-concurrency=complete -warnings-as-errors -O -target "$arch-apple-macosx26.0" \
        "$source_dir"/*.swift -framework SwiftUI -framework AppKit -framework ServiceManagement \
        -o "$build_dir/SandboxMenu-$arch"
done
if [[ ${#architectures[@]} -eq 1 ]]; then
    mv "${cli_binaries[0]}" "$contents/Helpers/sandboxctl"
    mv "${menu_binaries[0]}" "$contents/MacOS/SandboxMenu"
else
    xcrun lipo -create "${cli_binaries[@]}" -output "$contents/Helpers/sandboxctl"
    xcrun lipo -create "${menu_binaries[@]}" -output "$contents/MacOS/SandboxMenu"
fi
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
