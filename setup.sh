#!/usr/bin/env bash
# Start the Pocket Linux deployment console from a local build or a release.
set -euo pipefail
entry_file=${BASH_SOURCE[0]:-}

launch() {
    if [[ -z $entry_file && -t 1 ]] && { exec 3</dev/tty; } 2>/dev/null; then
        exec "$@" <&3 3<&-
    fi
    exec "$@"
}

main() {
    local repo=${DEEPFORK_RELEASE_REPO:-Zhenyu-Sun-86587/platform-smolvm} tag=${DEEPFORK_RELEASE_TAG:-latest} art=
    local i here candidate base url arch asset cache file
    local -a args=("$@") candidates=()
    for ((i=0; i<${#args[@]}; i++)); do
        case "${args[i]}" in
            --repo) repo=${args[i+1]:?missing --repo value} ;;
            --repo=*) repo=${args[i]#*=} ;;
            --release-tag) tag=${args[i+1]:?missing --release-tag value} ;;
            --release-tag=*) tag=${args[i]#*=} ;;
            --artifacts-dir) art=${args[i+1]:?missing --artifacts-dir value} ;;
            --artifacts-dir=*) art=${args[i]#*=} ;;
        esac
    done
    if [[ -n ${DEEPFORK_DEPLOY_BIN:-} ]]; then
        launch "$DEEPFORK_DEPLOY_BIN" "$@"
    fi
    if [[ -n $entry_file ]]; then
        here=$(cd -- "$(dirname -- "$entry_file")" && pwd)
        candidates=("$here/deepfork-deploy" "$here/bin/deepfork-deploy")
    fi
    if [[ -n $art ]]; then
        candidates=("$art/deepfork-deploy" "$art/bin/deepfork-deploy" "$art/build-artifacts/deepfork-deploy" "${candidates[@]}")
    fi
    for candidate in "${candidates[@]}"; do
        [[ -f $candidate && -x $candidate ]] && launch "$candidate" "$@"
    done
    if [[ -n $entry_file ]] && command -v deepfork-deploy >/dev/null; then
        launch deepfork-deploy "$@"
    fi
    [[ $(uname -s) == Linux ]] || { echo 'deepfork-deploy requires Linux' >&2; exit 1; }
    case $(uname -m) in
        x86_64) arch=amd64 ;;
        *) echo "No published deepfork-deploy binary for $(uname -m)" >&2; exit 1 ;;
    esac
    [[ $repo =~ ^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$ && $tag =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || exit 2
    base="https://github.com/$repo/releases"
    if [[ $tag == latest ]]; then
        url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$base/latest")
        tag=${url##*/}
        [[ $url == "$base/tag/$tag" && $tag =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || exit 1
    fi
    asset="deepfork-deploy-linux-$arch"
    cache="${XDG_CACHE_HOME:-${HOME:-/var/tmp}/.cache}/deepfork-deploy/$repo/$tag"
    umask 077
    mkdir -p -- "$cache"
    if [[ ! -x $cache/$asset ]]; then
        if [[ -t 2 ]]; then
            printf 'Downloading the Pocket deployment installer…\n' >&2
        fi
        tmp=$(mktemp -d "$cache/.download.XXXXXX")
        trap 'rm -rf -- "$tmp"' EXIT
        for file in "$asset" "$asset.sha256"; do
            curl -fsSL --retry 3 -o "$tmp/$file" "$base/download/$tag/$file"
        done
        (cd "$tmp" && sha256sum "$asset" | cmp -s - "$asset.sha256") || { echo 'Installer checksum mismatch' >&2; exit 1; }
        chmod 755 "$tmp/$asset"
        mv -f -- "$tmp/$asset" "$cache/$asset"
        rm -rf -- "$tmp"
        trap - EXIT
    fi
    export DEEPFORK_RELEASE_TAG="$tag" DEEPFORK_RELEASE_REPO="$repo"
    launch "$cache/$asset" "$@"
}

# Read the whole launcher before downloading anything or reopening stdin.
main "$@"
