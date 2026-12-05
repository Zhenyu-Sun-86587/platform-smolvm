#!/bin/sh
# Install from a GitHub Release, or from its downloaded assets with --local-dir.
set -eu

usage() {
    cat <<'HELP'
Usage: sh -s -- [--tag TAG] [--cli-only | --no-menubar] [--bin-dir DIR]
                [--local-dir DIR] [--no-open]

Install pock on Linux or macOS, and Pocket Menu on macOS.
DEEPFORK_REPO defaults to Zhenyu-Sun-86587/platform-smolvm.
DEEPFORK_RELEASE_TAG defaults to latest. --tag overrides it.
--local-dir reads all assets and checksums from DIR without network access.
HELP
}

fail() {
    finish_status
    printf 'install-client: %s\n' "$*" >&2
    exit 1
}

status() {
    if [ "$redraw_status" = true ]; then
        printf '\r\033[2K%s' "$1" >&2
        status_visible=true
    else
        printf '%s\n' "$1" >&2
    fi
}

finish_status() {
    if [ "${status_visible:-false}" = true ]; then
        printf '\r\033[2K' >&2
        status_visible=false
    fi
}

fetch() {
    if [ -n "$local_dir" ]; then
        cp "$local_dir/$1" "$stage/$1"
    else
        if ! curl -q -fsSL --retry 2 --proto '=https' --proto-redir '=https' \
            -o "$stage/$1" "$release_url/$1" 2>"$stage/download-error"; then
            finish_status
            cat "$stage/download-error" >&2
            fail "could not download $1"
        fi
    fi
}

verified_asset() {
    status "Downloading $2…"
    fetch "$1"
    status "Verifying $2…"
    fetch "$1.sha256"
    if [ "$os" = darwin ]; then
        sum=$(shasum -a 256 < "$stage/$1")
    else
        sum=$(sha256sum < "$stage/$1")
    fi
    # Check the digest of this specific file, including for digest-only sidecars.
    awk -v hash="${sum%% *}" -v asset="$1" '
        NR != 1 || ("sha256:" tolower($1)) != ("sha256:" hash) { exit 1 }
        !(NF == 1 || (NF == 2 && ($2 == asset || $2 == "*" asset))) { exit 1 }
        END { if (NR != 1) exit 1 }
    ' "$stage/$1.sha256" || fail "SHA-256 verification failed for $1"
}

wordmark() {
    cat <<'LOGO'
██████▄    ▄████▄    ▄█████  ██   ▄██
██   ██   ██    ██  ██       ██  ▄██
██████▀   ██    ██  ██       █████▀
██        ██    ██  ██       ██  ▀██
██         ▀████▀    ▀█████  ██   ▀██
LOGO
}

show_brand() {
    printf '\n'
    if [ -t 1 ] && [ -z "${NO_COLOR+x}" ] && [ "${TERM:-}" != dumb ]; then
        # stdout inside command substitution is a pipe. Keep the terminal on fd 3.
        { dimensions=$(stty size <&3 2>/dev/null) || dimensions=; } 3>&1
        set -- $dimensions
        if [ "${2:-0}" -gt 0 ] && [ "$2" -lt 37 ]; then
            printf 'POCK\n\n'
            return
        fi
        if [ "${1:-0}" -gt 7 ] && [ "${2:-0}" -ge 37 ]; then
            case ${SANDBOXCTL_REDUCE_MOTION:-} in
                1|true|yes) ;;
                *)
                    for visible in 1 2 3 4; do
                        wordmark | awk -v n="$visible" '{ if (NR <= n) print $0; else print "" }'
                        sleep 0.12
                        printf '\033[5A'
                    done ;;
            esac
        fi
    fi
    wordmark
    printf '\n'
}

main() {
    repo=${DEEPFORK_REPO:-Zhenyu-Sun-86587/platform-smolvm}
    tag=${DEEPFORK_RELEASE_TAG:-latest}
    local_dir=
    bin_dir=${HOME:?HOME must be set}/.local/bin
    menu=true
    launch=true
    update_from=
    while [ "$#" -gt 0 ]; do
        case $1 in
            --tag|--bin-dir|--local-dir|--update-from)
                case ${2-} in ''|--*) fail "$1 needs a value" ;; esac
                case $1 in
                    --tag) tag=$2 ;;
                    --bin-dir) bin_dir=$2 ;;
                    --local-dir) local_dir=$2 ;;
                    --update-from) update_from=$2 ;;
                esac
                shift ;;
            --cli-only|--no-menubar) menu=false ;;
            --no-open) launch=false ;;
            --help|-h) usage; return ;;
            *) fail "unknown option $1 (see --help)" ;;
        esac
        shift
    done
    case $(uname -s) in
        Darwin) os=darwin; : "${SHELL:=/bin/zsh}" ;;
        Linux) os=linux; menu=false; : "${SHELL:=/bin/bash}" ;;
        *) fail "supported systems are macOS and Linux" ;;
    esac
    export SHELL
    case $(uname -m) in
        arm64|aarch64) arch=arm64 ;;
        x86_64|amd64) arch=amd64 ;;
        *) fail "supported architectures are arm64 and amd64" ;;
    esac
    case $bin_dir in /*) ;; *) bin_dir=$PWD/$bin_dir ;; esac
    if [ -n "$local_dir" ]; then
        case $local_dir in /*) ;; *) local_dir=$PWD/$local_dir ;; esac
        [ -d "$local_dir" ] || fail "missing local asset directory $local_dir"
    else
        case $repo in
            ''|*[!a-zA-Z0-9._/-]*|/*|*/|*/*/*|.|..|./*|../*|*/.|*/..) fail "expected DEEPFORK_REPO=OWNER/REPO" ;;
            */*) ;;
            *) fail "expected DEEPFORK_REPO=OWNER/REPO" ;;
        esac
        releases=https://github.com/$repo/releases
        if [ "$tag" = latest ]; then
            redirect=$(curl -q -fsSI --retry 2 --proto '=https' -o /dev/null \
                -w '%{redirect_url}' "$releases/latest")
            case $redirect in
                "$releases/tag/"?*) tag_path=${redirect#"$releases/tag/"} ;;
                *) fail "could not resolve $releases/latest to a release tag" ;;
            esac
            if [ "$update_from" = "$tag_path" ]; then
                printf 'Pocket is already up to date (%s).\n' "$update_from"
                return
            fi
            # GitHub can leave slashes in tag page URLs. Downloads take a single segment.
            tag_path=$(printf '%s' "$tag_path" | sed 's|/|%2F|g')
        else
            case $tag in
                .|..) fail "invalid release tag $tag" ;;
                *[!a-zA-Z0-9._~-]*)
                    tag_path=$(printf '%s' "$tag" | od -An -v -tx1 | awk '{for (i=1;i<=NF;i++) printf "%%%s", $i}') ;;
                *) tag_path=$tag ;;
            esac
        fi
        release_url=$releases/download/$tag_path
    fi

    stage=$(mktemp -d "${TMPDIR:-/tmp}/sandbox-client.XXXXXXXX")
    redraw_status=false
    if [ -t 2 ] && [ "${TERM:-dumb}" != dumb ]; then
        redraw_status=true
    fi
    trap 'finish_status; rm -rf "$stage"' EXIT
    trap 'exit 1' HUP INT TERM
    if [ -n "$update_from" ]; then
        set -- client update --bin-dir "$bin_dir"
        if [ "$menu" = true ] && ! pgrep -u "$(id -u)" -x SandboxMenu >/dev/null; then
            launch=false
        fi
    else
        show_brand
        set -- client install --yes --skills --bin-dir "$bin_dir"
    fi
    if [ "$menu" = true ]; then
        archive=Pocket-Menu-macos-$arch.zip
        verified_asset "$archive" "Pocket for macOS"
        ditto -x -k "$stage/$archive" "$stage/menu"
        app="$stage/menu/Sandbox Menu.app"
        [ -d "$app" ] || fail "$archive is missing Sandbox Menu.app"
        source_binary="$app/Contents/Helpers/sandboxctl"
        [ -x "$source_binary" ] || fail "$archive is missing the pock CLI"
        codesign --verify --deep --strict "$app"
        if command -v xattr >/dev/null && ! xattr -dr com.apple.quarantine "$app" 2>/dev/null; then
            # Some versions report missing attributes on unquarantined bundle members.
            xattr -lr "$app" > "$stage/attributes"
            if grep -q 'com.apple.quarantine:' "$stage/attributes"; then
                fail "could not remove quarantine from the verified Pocket Menu bundle"
            fi
        fi
        set -- "$@" --menubar --menubar-app "$app"
    else
        cli=pock-$os-$arch
        verified_asset "$cli" "pock CLI"
        source_binary="$stage/$cli"
        if [ "$os" = darwin ] && command -v xattr >/dev/null && xattr -p com.apple.quarantine "$source_binary" >/dev/null 2>&1; then
            xattr -d com.apple.quarantine "$source_binary"
        fi
        chmod 755 "$source_binary"
        if [ -z "$update_from" ]; then
            set -- "$@" --menubar=false
        fi
    fi
    status "Installing Pocket…"
    "$source_binary" "$@" --source "$source_binary" </dev/null > "$stage/choices"
    finish_status
    "$bin_dir/pock" --version
    printf 'Installed %s\n' "$bin_dir/pock"
    if [ "$menu" = true ]; then
        installed_app="$HOME/Applications/Sandbox Menu.app"
        printf 'Installed Pocket Menu in %s\n' "$HOME/Applications"
        if [ "$launch" = true ]; then
            osascript -e 'tell application id "org.smolvm.sandbox-menu" to quit' >/dev/null 2>&1 || true
            pkill -x SandboxMenu >/dev/null 2>&1 || true
            sleep 0.3 2>/dev/null || sleep 1
            open "$installed_app" || printf 'Open Pocket Menu from Finder to launch it.\n' >&2
        else
            printf 'Open Pocket Menu from Finder when ready.\n'
        fi
    fi
    case ${SHELL##*/} in
        bash|fish|zsh) ;;
        *) printf 'Add %s to PATH in your shell startup file.\n' "$bin_dir" ;;
    esac
    if [ -n "$update_from" ]; then
        return
    fi
    printf 'CLI skill installed. View it with pock client skill.\n'
    if grep -Eq '"completions"[[:space:]]*:[[:space:]]*true' "$stage/choices"; then
        printf 'Shell completions enabled in new terminals.\n'
    else
        printf 'Shell completions disabled.\n'
    fi
    printf '\nSign in from a new terminal\n\n  pock pair <pair-code>\n  pock login https://your-host:8443\n'
}

# A piped shell must receive the entire program before it starts installing.
main "$@"
