#!/usr/bin/env bash
# Run on Linux with Go, curl, Python 3, shasum and sha256sum.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
installer="$root/install-client.sh"
sh -n "$installer"
test "$(uname -s)" = Linux
case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) echo 'Expected a supported Linux test host.' >&2; exit 1 ;;
esac

work=$(mktemp -d)
server_pid=
cleanup() {
    if [[ -n $server_pid ]]; then
        kill "$server_pid" 2>/dev/null || true
        wait "$server_pid" 2>/dev/null || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT
tag=v-client-test
repo=Zhenyu-Sun-86587/platform-smolvm
webroot="$work/http"
assets="$webroot/$repo/releases/download/$tag"
shim="$work/commands"
test_home="$work/test home"
mkdir -p "$assets" "$shim" "$test_home"
cp "$installer" "$webroot/install-client.sh"
(
    cd "$root"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
        -ldflags="-s -w -X sandbox-platform/internal/buildinfo.Version=$tag" \
        -o "$assets/pock-linux-$arch" ./cmd/sandboxctl
)

# Each Darwin executable stands in for client install on Linux. Verify the CLI
# comes from the signed bundle when the macOS app is selected.
for cpu in arm64 amd64; do
    binary="$assets/pock-darwin-$cpu"
    cat > "$binary" <<'MOCK'
#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo 'pock version v-client-test'; exit 0; fi
test "$1 $2" = 'client install'
shift 2
menu=false
app=
while [ "$#" -gt 0 ]; do
    case $1 in
        --source) test "$2" = "$0"; shift ;;
        --bin-dir) bin=$2; shift ;;
        --menubar-app) app=$2; shift ;;
        --yes|--skills) ;;
        --menubar) menu=true ;;
        --menubar=false) menu=false ;;
        *) exit 1 ;;
    esac
    shift
done
test "$menu" = "$EXPECT_MENU"
if [ "$menu" = true ]; then
    test "$0" = "$app/Contents/Helpers/sandboxctl"
    test "$(cat "$app/Contents/arch")" = "$EXPECT_ARCH"
    grep -Fxq "clear $app" "$MAC_EVENTS"
    mkdir -p "$HOME/Applications"
    cp -R "$app" "$HOME/Applications/Sandbox Menu.app"
else
    test "$(basename "$0")" = "pock-darwin-$EXPECT_ARCH"
fi
mkdir -p "$bin"
cp "$0" "$bin/pock"
MOCK
    python3 - "$assets/Pocket-Menu-macos-$cpu.zip" "$cpu" "$binary" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as archive:
    archive.writestr("Sandbox Menu.app/Contents/arch", sys.argv[2])
    archive.write(sys.argv[3], "Sandbox Menu.app/Contents/Helpers/sandboxctl")
PY
done
(cd "$assets" && for asset in pock-* *.zip; do sha256sum "$asset" > "$asset.sha256"; done)

cat > "$work/server.py" <<'PY'
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import sys
webroot, ready, repo, tag = sys.argv[1:]
class Releases(SimpleHTTPRequestHandler):
    def do_HEAD(self):
        if self.path == f"/{repo}/releases/latest":
            self.send_response(302)
            self.send_header("Location", f"https://github.com/{repo}/releases/tag/{tag}")
            self.end_headers()
        else:
            super().do_HEAD()
server = ThreadingHTTPServer(("127.0.0.1", 0), partial(Releases, directory=webroot))
Path(ready).write_text(str(server.server_port))
server.serve_forever()
PY
python3 "$work/server.py" "$webroot" "$work/port" "$repo" "$tag" > "$work/http.log" 2>&1 &
server_pid=$!
for ((i=0; i<100; i++)); do
    [[ -s $work/port ]] && break
    sleep .05
done
base=http://127.0.0.1:$(cat "$work/port")
# Route only the expected repository to loopback. Use the real curl for each request.
cat > "$shim/curl" <<'PY'
#!/usr/bin/env python3
import os, sys
args = sys.argv[1:]
url = args[-1]
prefix = "https://github.com/" + os.environ["DEEPFORK_REPO"] + "/"
if os.environ.get("OFFLINE") or not url.startswith(prefix):
    sys.exit("unexpected network request: " + url)
args[-1] = os.environ["HTTP_BASE"] + "/" + url[len("https://github.com/"):]
args = ["=http" if arg == "=https" else arg for arg in args]
os.execv(os.environ["REAL_CURL"], ["curl", *args])
PY
cat > "$shim/uname" <<'MOCK'
#!/bin/sh
case $1 in
    -s) echo Darwin ;;
    -m) echo "$MAC_MACHINE" ;;
esac
MOCK
cat > "$shim/ditto" <<'MOCK'
#!/bin/sh
set -eu
test "$1 $2" = '-x -k'
python3 -m zipfile -e "$3" "$4"
chmod 755 "$4/Sandbox Menu.app/Contents/Helpers/sandboxctl"
MOCK
cat > "$shim/codesign" <<'MOCK'
#!/bin/sh
set -eu
test "$1 $2 $3" = '--verify --deep --strict'
test -s "$4/Contents/arch"
MOCK
cat > "$shim/xattr" <<'MOCK'
#!/bin/sh
case $1 in
    -lr) printf '%s: com.apple.quarantine: fixture\n' "$2" ;;
    -dr) test "$2" = com.apple.quarantine && echo "clear $3" >> "$MAC_EVENTS" ;;
    -p) exit 1 ;;
    *) exit 1 ;;
esac
MOCK
cat > "$shim/open" <<'MOCK'
#!/bin/sh
test -f "$1/Contents/arch" && echo "open $1" >> "$MAC_EVENTS"
MOCK
chmod +x "$shim"/*
# Enable Darwin tools only for simulated macOS runs.
mkdir "$work/http-bin"
ln -s "$shim/curl" "$work/http-bin/curl"
config="$test_home/config"
real_curl=$(command -v curl)
common=(env HOME="$test_home" SHELL=/bin/bash SANDBOXCTL_CONFIG_DIR="$config"
        DEEPFORK_REPO="$repo" DEEPFORK_RELEASE_TAG=latest HTTP_BASE="$base" REAL_CURL="$real_curl")
linux=("${common[@]}" PATH="$work/http-bin:$PATH")
verify_shell() {
    "${linux[@]}" bash -es -- "$1" <<'BASH'
. "$HOME/.bashrc"
test "$(command -v pock)" = "$1"
complete -p pock >/dev/null
BASH
}
"$real_curl" -fsSL "$base/install-client.sh" | "${linux[@]}" sh > "$work/result"
bin="$test_home/.local/bin/pock"
test "$("$bin" --version)" = "pock version $tag"
grep -Fqx "Installed $bin" "$work/result"
grep -Fxq "pock version $tag" "$work/result"
grep -Fxq '██████▄    ▄████▄    ▄█████  ██   ▄██' "$work/result"
if grep -Fq $'\033[' "$work/result"; then
    echo 'Piped installer output contains terminal escapes.' >&2
    exit 1
fi
grep -Fq 'Shell completions enabled' "$work/result"
grep -Fq 'CLI skill installed' "$work/result"
grep -Fq 'pock pair <pair-code>' "$work/result"
grep -Fq 'pock login https://your-host:8443' "$work/result"
grep -Fq "HEAD /$repo/releases/latest" "$work/http.log"
grep -Fq "GET /$repo/releases/download/$tag/pock-linux-$arch.sha256" "$work/http.log"
grep -Fq "$tag" "$config/skills/sandboxctl/SKILL.md"
verify_shell "$bin"

# Reinstall from local files with a custom directory. Preserve the shell setup.
custom="$test_home/bin with space"
# Keep stdin piped as in curl | sh and give stdout a terminal to exercise the reveal.
"${linux[@]}" OFFLINE=1 python3 - "$installer" "$assets" "$custom" <<'PY'
import errno, fcntl, os, pty, struct, subprocess, sys, termios
installer, assets, destination = sys.argv[1:]
env = dict(os.environ, TERM="xterm", SANDBOXCTL_REDUCE_MOTION="0")
env.pop("NO_COLOR", None)
master, slave = pty.openpty()
fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 80, 0, 0))
with open(installer, "rb") as script:
    child = subprocess.Popen(["sh", "-s", "--", "--local-dir", assets, "--bin-dir", destination],
                             stdin=script, stdout=slave, stderr=slave, env=env)
os.close(slave)
output = bytearray()
try:
    while chunk := os.read(master, 8192):
        output.extend(chunk)
except OSError as error:
    if error.errno != errno.EIO:
        raise
finally:
    os.close(master)
assert child.wait() == 0
assert output.count(b"\x1b[5A") == 4, output
for phase in ("Downloading pock CLI", "Verifying pock CLI", "Installing Pocket"):
    assert b"\r\x1b[2K" + phase.encode() in output, output
PY
test "$("$custom/pock" --version)" = "pock version $tag"
test "$(grep -Fc '# sandboxctl client integration' "$test_home/.bashrc")" = 1
verify_shell "$custom/pock"

# The installed CLI should update the registered path, not create another copy
# or reset the selected components. Use a real client stamped with an older tag.
CGO_ENABLED=0 go build -trimpath -ldflags='-X sandbox-platform/internal/buildinfo.Version=v-client-old' \
    -o "$work/old-pock" "$root/cmd/sandboxctl"
"${linux[@]}" "$custom/pock" client update --binary "$work/old-pock" > /dev/null
cp "$config/client-install.json" "$work/prior-choices"
"${linux[@]}" "$custom/pock" update > "$work/updated"
grep -Fxq "pock version $tag" "$work/updated"
test "$("$custom/pock" --version)" = "pock version $tag"
cmp "$work/prior-choices" "$config/client-install.json"
downloads=$(grep -c "GET /$repo/releases/download/$tag/pock-linux-$arch" "$work/http.log")
"${linux[@]}" "$custom/pock" upgrade > "$work/current"
grep -Fq 'already up to date' "$work/current"
test "$downloads" = "$(grep -c "GET /$repo/releases/download/$tag/pock-linux-$arch" "$work/http.log")"

reject() {
    if "$@" < "$installer" > "$work/failure" 2>&1; then
        echo 'Expected verification to reject the asset.' >&2
        exit 1
    fi
    grep -Fq 'SHA-256 verification failed' "$work/failure"
}
printf 'changed\n' >> "$assets/pock-linux-$arch"
reject "${linux[@]}" OFFLINE=1 sh -s -- --local-dir "$assets" --bin-dir "$work/rejected"
test ! -e "$work/rejected"
"${linux[@]}" "$custom/pock" client update --binary "$work/old-pock" > /dev/null
reject "${linux[@]}" "$custom/pock" update
test "$("$custom/pock" --version)" = 'pock version v-client-old'

for pair in 'arm64 arm64' 'x86_64 amd64'; do
    read -r machine cpu <<< "$pair"
    mac_home="$work/mac $cpu"
    events="$mac_home/events"
    mkdir -p "$mac_home"
    mac=("${common[@]}" HOME="$mac_home" PATH="$shim:$PATH" MAC_MACHINE="$machine" EXPECT_ARCH="$cpu" MAC_EVENTS="$events")
    app="$mac_home/Applications/Sandbox Menu.app"
    if [[ $cpu == arm64 ]]; then
        "${mac[@]}" EXPECT_MENU=true DEEPFORK_RELEASE_TAG=wrong sh -s -- --tag "$tag" < "$installer" > "$work/result"
        grep -Fxq "open $app" "$events"
        grep -Fq "GET /$repo/releases/download/$tag/Pocket-Menu-macos-$cpu.zip HTTP/" "$work/http.log"
        grep -Fq "GET /$repo/releases/download/$tag/Pocket-Menu-macos-$cpu.zip.sha256 HTTP/" "$work/http.log"
        ! grep -Fq "GET /$repo/releases/download/$tag/pock-darwin-$cpu" "$work/http.log" || exit 1
    else
        "${mac[@]}" EXPECT_MENU=true OFFLINE=1 sh -s -- --local-dir "$assets" --no-open < "$installer" > "$work/result"
        ! grep -q '^open ' "$events" || exit 1
    fi
    grep -Fxq "Installed Pocket Menu in $mac_home/Applications" "$work/result"
    test "$(cat "$app/Contents/arch")" = "$cpu"
    test -x "$mac_home/.local/bin/pock"
    cmp "$app/Contents/Helpers/sandboxctl" "$mac_home/.local/bin/pock"
    # The checksum names another asset with a valid digest. Reject before invoking the CLI.
    cp "$assets/pock-darwin-$cpu.sha256" "$assets/Pocket-Menu-macos-$cpu.zip.sha256"
    reject "${mac[@]}" EXPECT_MENU=true OFFLINE=1 sh -s -- --local-dir "$assets" --bin-dir "$work/rejected"
    test ! -e "$work/rejected"
    for skip in --cli-only --no-menubar; do
        "${mac[@]}" EXPECT_MENU=false OFFLINE=1 sh -s -- --local-dir "$assets" "$skip" < "$installer"
    done
done
printf 'Passed Linux installation, release redirects, offline checksums and both simulated macOS installations.\n'
