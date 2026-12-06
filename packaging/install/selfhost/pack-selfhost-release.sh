#!/usr/bin/env bash
# Publish the files in OUT_DIR as assets of TAG. Reused layers stay on their original tag.
set -euo pipefail

usage() {
    echo "Usage: pack-selfhost-release.sh --tag TAG --artifacts-dir DIR --out-dir DIR [--reuse-manifest FILE] [--monolith] [--allow-unqualified]"
}

tag= artifacts= out= reuse= monolith=false allow_unqualified=false
while (( $# > 0 )); do
    case "$1" in
        --tag) tag=${2:?}; shift 2 ;;
        --artifacts-dir) artifacts=${2:?}; shift 2 ;;
        --out-dir) out=${2:?}; shift 2 ;;
        --reuse-manifest) reuse=${2:?}; shift 2 ;;
        --monolith) monolith=true; shift ;;
        --allow-unqualified) allow_unqualified=true; shift ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
export LC_ALL=C
[[ $tag =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ && -d $artifacts && -n $out ]] || { usage >&2; exit 2; }
[[ -x $artifacts/deepfork-deploy ]] || { echo "Stage the executable deepfork-deploy in $artifacts" >&2; exit 1; }
qualification=$artifacts/selfhost-qualification.json
if [[ ! -f $qualification ]] && ! "$allow_unqualified"; then
    echo "Missing self-host capability evidence; run measure-selfhost.py against the final release artifacts first." >&2
    exit 1
fi

vmm_exports=$(nm -D --defined-only --format=posix "$artifacts/libkrun.so" | cut -d' ' -f1)
for symbol in krun_set_hugepage_2mb krun_set_trusted_memory_merge krun_import_worker_kernel_cow_anchor_pmd_v1; do
    if ! grep -Fxq -- "$symbol" <<<"$vmm_exports"; then
        echo "Cannot package the Worker: libkrun.so lacks $symbol" >&2
        exit 1
    fi
done

scripts=$(cd -- "$(dirname -- "$0")" && pwd)
mkdir -p -- "$out"
stage=$(mktemp -d "$out/.pack-XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
top=deepfork-smolvm-${tag}-linux-amd64
tree=$stage/$top
mkdir -p "$tree"/{runtime,firmware,guest} "$stage/assets"
install -m755 "$scripts/../../../setup.sh" "$tree/setup.sh"
install -m644 "$artifacts/composio.tar.gz" "$tree/composio.tar.gz"
printf '%s\n' "$tag" > "$tree/release-tag"
chmod 644 "$tree/release-tag"
for file in platformd sandbox-node deepfork-deploy runtime/{smolvm,smolvm-resourced} guest/identity-helper; do
    install -m755 "$artifacts/$file" "$tree/$file"
done
for file in sandboxctl sandbox-taskd sandbox-agent-session; do
    if [[ -f $artifacts/$file ]]; then install -m755 "$artifacts/$file" "$tree/$file"; fi
done
for file in libkrun.so firmware/{libkrunfw.so,vmlinux,kernel.config}; do
    install -m644 "$artifacts/$file" "$tree/$file"
done
# Normalize the inner sparse archive as well when a prepared disk is staged.
tar_flags=(--format=gnu --sort=name --mtime=@1767225600 --owner=0 --group=0 --numeric-owner -I 'gzip -n')
if [[ -f $artifacts/guest/system-debian.ext4 ]]; then
    tar "${tar_flags[@]}" --mode=0644 --sparse -C "$artifacts/guest" -cf "$tree/guest/system-debian.tar.gz" system-debian.ext4
    chmod 644 "$tree/guest/system-debian.tar.gz"
else
    install -m644 "$artifacts/guest/system-debian.tar.gz" "$tree/guest/"
fi
if [[ -f $qualification ]]; then
    install -m644 "$qualification" "$tree/selfhost-qualification.json"
    python3 -B "$scripts/measure-selfhost.py" --artifacts-dir "$tree" --check "$tree/selfhost-qualification.json"
fi

python3 "$scripts/pack-selfhost-layers.py" "$tag" "$tree" "$stage/assets" "$reuse"
if "$monolith"; then
    chmod 755 "$tree" "$tree"/{runtime,firmware,guest}
    tar "${tar_flags[@]}" -C "$stage" -cf "$stage/assets/$top.tar.gz" "$top"
fi
install -m755 "$tree/setup.sh" "$stage/assets/setup.sh"
install -m755 "$tree/deepfork-deploy" "$stage/assets/deepfork-deploy-linux-amd64"
kernel=linux-image-6.18.65-smolvm-cow-pmd-ksm-amd64.deb
if [[ -f $artifacts/kernel/$kernel ]]; then
    install -m644 "$artifacts/kernel/$kernel" "$stage/assets/"
fi
# Layer sidecars were computed while naming the archives.
(cd "$stage/assets" && for file in *; do
    case $file in deepfork-layer-*) continue ;; esac
    sha256sum -- "$file" > "$file.sha256"
done)
manifest=$top-manifest.json
for path in "$stage/assets/"*; do
    [[ ${path##*/} == "$manifest" ]] || mv -f -- "$path" "$out/"
done
mv -f -- "$stage/assets/$manifest" "$out/"
cat "$out/$manifest.sha256"
