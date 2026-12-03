#!/usr/bin/env bash
# Package a verified build-artifacts directory into a self-host GitHub Release tarball + .sha256.
set -euo pipefail

usage() {
    echo "Usage: pack-selfhost-release.sh --tag TAG --artifacts-dir DIR --out-dir DIR"
}

TAG="" ARTIFACTS_DIR="" OUT_DIR=""
while (( $# > 0 )); do
    case "$1" in
        --tag) TAG="$2"; shift 2 ;;
        --artifacts-dir) ARTIFACTS_DIR="$2"; shift 2 ;;
        --out-dir) OUT_DIR="$2"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
[[ -n "$TAG" && -n "$ARTIFACTS_DIR" && -n "$OUT_DIR" ]] || { usage >&2; exit 2; }
[[ -d "$ARTIFACTS_DIR" ]] || { echo "Artifacts dir not found: $ARTIFACTS_DIR" >&2; exit 1; }

mkdir -p "$OUT_DIR"
ASSET="deepfork-smolvm-${TAG}-linux-amd64.tar.gz"
STAGE="$(mktemp -d)"
trap 'rm -rf -- "$STAGE"' EXIT

TOP="deepfork-smolvm-${TAG}-linux-amd64"
mkdir -p "$STAGE/$TOP/runtime" "$STAGE/$TOP/firmware" "$STAGE/$TOP/guest"

[[ -x "$ARTIFACTS_DIR/deepfork-deploy" ]] || { echo "Stage the executable deepfork-deploy release binary in $ARTIFACTS_DIR" >&2; exit 1; }
install -m 0755 "$ARTIFACTS_DIR/deepfork-deploy" "$STAGE/$TOP/deepfork-deploy"
install -m 0755 "$(dirname -- "$0")/../../../setup.sh" "$STAGE/$TOP/setup.sh"
printf '%s\n' "$TAG" > "$STAGE/$TOP/release-tag"
cp -a "$ARTIFACTS_DIR/platformd" "$STAGE/$TOP/"
cp -a "$ARTIFACTS_DIR/sandbox-node" "$STAGE/$TOP/"
[[ -f "$ARTIFACTS_DIR/sandboxctl" ]] && cp -a "$ARTIFACTS_DIR/sandboxctl" "$STAGE/$TOP/"
[[ -f "$ARTIFACTS_DIR/sandbox-taskd" ]] && cp -a "$ARTIFACTS_DIR/sandbox-taskd" "$STAGE/$TOP/"
cp -a "$ARTIFACTS_DIR/libkrun.so" "$STAGE/$TOP/"
cp -a "$ARTIFACTS_DIR/runtime/smolvm" "$STAGE/$TOP/runtime/"
cp -a "$ARTIFACTS_DIR/runtime/smolvm-resourced" "$STAGE/$TOP/runtime/"
cp -a "$ARTIFACTS_DIR/firmware/libkrunfw.so" "$STAGE/$TOP/firmware/"
cp -a "$ARTIFACTS_DIR/firmware/vmlinux" "$STAGE/$TOP/firmware/"
cp -a "$ARTIFACTS_DIR/firmware/kernel.config" "$STAGE/$TOP/firmware/"
cp -a "$ARTIFACTS_DIR/guest/identity-helper" "$STAGE/$TOP/guest/"
# An explicitly staged prepared disk supersedes the original build archive.
if [[ -f "$ARTIFACTS_DIR/guest/system-debian.ext4" ]]; then
    tar -C "$ARTIFACTS_DIR/guest" --sparse -czf "$STAGE/$TOP/guest/system-debian.tar.gz" system-debian.ext4
else
    cp -a "$ARTIFACTS_DIR/guest/system-debian.tar.gz" "$STAGE/$TOP/guest/"
fi

tar -C "$STAGE" -czf "$OUT_DIR/$ASSET" "$TOP"
install -m 0755 "$STAGE/$TOP/deepfork-deploy" "$OUT_DIR/deepfork-deploy-linux-amd64"
(cd "$OUT_DIR" && sha256sum deepfork-deploy-linux-amd64 >deepfork-deploy-linux-amd64.sha256)
(cd "$OUT_DIR" && sha256sum "$ASSET" > "${ASSET}.sha256")
kernel=linux-image-6.18.65-smolvm-cow-pmd-ksm-amd64.deb
if [[ -f "$ARTIFACTS_DIR/kernel/$kernel" ]]; then
    install -m 0644 "$ARTIFACTS_DIR/kernel/$kernel" "$OUT_DIR/$kernel"
    (cd "$OUT_DIR" && sha256sum "$kernel" >"$kernel.sha256")
fi
ls -lh "$OUT_DIR/$ASSET" "$OUT_DIR/${ASSET}.sha256"
cat "$OUT_DIR/${ASSET}.sha256"
