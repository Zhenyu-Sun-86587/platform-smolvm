#!/bin/sh
set -eu

if [ "$#" -ne 3 ]; then
    echo "usage: install-playwright.sh ROOTFS CHROMIUM_1255_DIR PLAYWRIGHT_CORE_1_65_2" >&2
    exit 2
fi

root=$(realpath -e -- "$1")
chrome=$(realpath -e -- "$2")
playwright=$(realpath -e -- "$3")
source_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
destination=/opt/sandbox-browser
test "$root" != /
test -x "$root/opt/sandbox-automation/bin/node"
test -x "$chrome/chrome"
version=$("$root/opt/sandbox-automation/bin/node" -p 'require(process.argv[1]).version' "$playwright/package.json")
test "$version" = 1.65.2

# The Mozilla package already ships the matching NSS/NSPR libraries on v7.
for lib in libnspr4 libplc4 libplds4 libnss3 libnssutil3 libsmime3; do
    test -r "$root/usr/lib/firefox-esr/$lib.so"
done
for target in "$destination" /usr/local/bin/sandbox-playwright /usr/local/bin/sandbox-browser /usr/local/libexec/sandbox-desktop-session; do
    case "$(realpath -m -- "$root$target")" in
        "$root"/*) ;;
        *) echo "Playwright installation path escapes the rootfs: $target" >&2; exit 2 ;;
    esac
done

browser_dir=$root$destination/browsers/chromium-1255/chrome-linux64
install -d "$browser_dir" "$root$destination/playwright"
cp -a "$playwright/." "$root$destination/playwright/"
cp -a "$chrome/." "$browser_dir/"
install -Dm755 "$source_dir/sandbox-playwright" "$root/usr/local/bin/sandbox-playwright"
install -Dm755 "$source_dir/sandbox-browser" "$root/usr/local/bin/sandbox-browser"
install -Dm755 "$source_dir/start-session" "$root/usr/local/libexec/sandbox-desktop-session"
install -Dm644 "$source_dir/browser-controller.mjs" "$root$destination/controller.mjs"

# Offline extraction may preserve the development user's ownership and mode.
chown -hR 0:0 "$root$destination"
find "$root$destination" \( -type d -o -type f \) -exec chmod go-w -- {} +
