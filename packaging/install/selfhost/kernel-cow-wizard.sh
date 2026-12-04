#!/usr/bin/env bash
set -euo pipefail
pmd=6.18.65-smolvm-cow-pmd-ksm
release=$pmd
legacy=6.18.65-smolvm-cow-canary
# Sysfs identifies the syscall ABI. Its QUERY operation returns the feature mask.
query_pmd() {
    python3 -I - <<'PYQUERY'
import ctypes
import os
import platform
import struct
from pathlib import Path

marker = Path("/sys/kernel/smolvm_cow/abi")
expected = (
    "abi_id=smolvm_cow_v1",
    "syscall_nr=500",
    "layout_sha256=03e38c51fd9ac381993e22a9e9116060a0d867f39da57de3b717a2c6fa3a37a2",
)
if platform.machine() != "x86_64" or not marker.is_file() or marker.read_text().splitlines() != list(expected):
    raise SystemExit("Kernel CoW ABI v1 unavailable.")
reply = struct.Struct("=4I4Q")
buffer = ctypes.create_string_buffer(reply.size)
libc = ctypes.CDLL(None, use_errno=True)
libc.syscall.restype = ctypes.c_long
if libc.syscall(500, 0, ctypes.byref(buffer), ctypes.c_size_t(reply.size)) != 0:
    raise SystemExit("Kernel CoW QUERY: " + os.strerror(ctypes.get_errno()))
version, features, import_size, page_size, *reserved = reply.unpack(buffer.raw)
if (version, import_size, page_size) != (1, 56, 4096) or any(reserved):
    raise SystemExit("Unexpected Kernel CoW QUERY reply.")
print("pmd_2mb=" + str(int(features & 7 == 7)))
PYQUERY
}
if [[ $# == 1 && $1 == --query-pmd ]]; then
    query_pmd
    exit
fi
usage() {
    cat <<'HELP'
Usage: kernel-cow-wizard.sh [--dry-run | --apply | --find-deb] [--rollback | --verify | --promote] [--deb FILE] [--stock-release RELEASE]
Default: inspect local Linux images, initrds and Debian/Ubuntu GRUB 2 entries and print the plan.
deepfork-deploy kernel --apply --yes finds the local amd64 image or downloads and verifies the release asset.
Use --find-deb to print the automatically selected local package, if available.
Use --deb FILE to select a trusted local image, including a legacy 6.18.65 canary.
Apply pins the stock kernel as the persistent GRUB fallback and selects the next boot only.
Verify checks the running PMD kernel and its stock fallback. Promote makes that verified boot persistent.
Rollback restores the stock default and selects it for the next boot. Reboot manually with console access.
Exit 0: query, plan or selection succeeded. Exit 1: unmet prerequisite. Exit 2: invalid arguments.
HELP
}
fail() { echo "$*" >&2; exit 1; }
invalid() { usage >&2; exit 2; }
# Files implicitly discovered in the working directory must have a trusted path.
# A sticky directory protects its trusted owner's child from replacement.
local_package() {
    local path=$1 uid mode
    [[ -f "$path" ]] || return 1
    # An explicitly selected artifact directory has the same trust as --deb.
    if [[ $2 == explicit ]]; then return 0; fi
    while [[ "$path" != / ]]; do
        read -r uid mode < <(stat -c '%u %a' -- "$path") || return 1
        [[ ! -L "$path" && ( $uid == 0 || $uid == "$EUID" || $uid == "${SUDO_UID:-}" ) ]] || return 1
        if (( 8#$mode & 0022 )); then
            [[ -d "$path" && -k "$path" ]] || return 1
        fi
        path=${path%/*}
        path=${path:-/}
    done
}
find_deb() {
    local dir path candidate source
    local -a dirs=(.) candidates
    if [[ -n ${ARTIFACTS_DIR:-} ]]; then dirs=("$ARTIFACTS_DIR/kernel" .); fi
    shopt -s nullglob
    for dir in "${dirs[@]}"; do
        [[ -d "$dir" ]] || continue
        source=implicit
        if [[ "$dir" != . ]]; then source=explicit; fi
        dir=$(cd -- "$dir" && pwd -P) || return 1
        path="$dir/linux-image-$release-amd64.deb"
        if local_package "$path" "$source"; then printf '%s\n' "$path"; return; fi
        candidates=()
        for candidate in "$dir"/linux-image-"$release"_*_amd64.deb "$dir"/linux-image-unsigned-"$release"_*_amd64.deb; do
            if local_package "$candidate" "$source"; then candidates+=("$candidate"); fi
        done
        (( ${#candidates[@]} <= 1 )) || fail 'Several kernel packages found. Select one with --deb.'
        if (( ${#candidates[@]} == 1 )); then printf '%s\n' "${candidates[0]}"; return; fi
    done
}
if [[ $# == 1 && $1 == --find-deb ]]; then find_deb; exit; fi
mode='' rollback=false verify=false promote=false deb='' stock=''
while (( $# )); do
    case "$1" in
        --apply|--dry-run) [[ -z "$mode" || "$mode" == "$1" ]] || invalid; mode=$1 ;;
        --rollback) rollback=true ;;
        --verify) verify=true ;;
        --promote) promote=true ;;
        --deb) (( $# >= 2 )) && [[ -n "$2" && "$2" != -* ]] || invalid; deb=$2; shift ;;
        --stock-release) (( $# >= 2 )) && [[ -n "$2" && "$2" != -* ]] || invalid; stock=$2; shift ;;
        -h|--help) usage; exit 0 ;;
        *) invalid ;;
    esac
    shift
done
mode=${mode:---dry-run}
modes=0
for flag in "$rollback" "$verify" "$promote"; do if "$flag"; then modes=$((modes+1)); fi; done
(( modes <= 1 )) || invalid
[[ -z "$deb" || $modes == 0 ]] || invalid
[[ "$verify" == false || "$mode" == --dry-run ]] || invalid
[[ -z "$stock" || ( "$stock" =~ ^[a-zA-Z0-9._+-]+$ && "$stock" != *smolvm-cow* ) ]] || invalid
cfg=/boot/grub/grub.cfg
fallback=/etc/default/grub.d/99-smolvm-stock.cfg
promotion=/etc/default/grub.d/99-smolvm-tested.cfg
running=$(uname -r)
shopt -s nullglob
images=(/boot/vmlinuz-*)
if (( modes > 0 )) && [[ "$running" == "$legacy" ]]; then release=$legacy; fi
if (( modes == 0 )) && [[ -z "$deb" && ! -s /boot/vmlinuz-$release ]]; then
    deb=$(find_deb)
fi
if [[ "$mode" == --apply && $modes == 0 && -z "$deb" && ! -s /boot/vmlinuz-$release ]]; then
    # Standalone entry point: use the installer's verified downloader.
    deploy=${DEEPFORK_DEPLOY_BIN:-$(command -v deepfork-deploy || true)}
    [[ -x "$deploy" ]] || fail 'Run deepfork-deploy kernel --apply --yes to fetch the verified release, or supply --deb FILE.'
    args=(kernel --apply --yes)
    if [[ -n "$stock" ]]; then args+=(--stock-release "$stock"); fi
    exec "$deploy" "${args[@]}"
fi
if [[ -n "$deb" ]]; then
    deb=$(realpath -e -- "$deb") || fail 'Kernel deb not found.'
    pkg=$(dpkg-deb -f "$deb" Package)
    arch=$(dpkg-deb -f "$deb" Architecture)
    [[ "$arch" == amd64 ]] || fail 'Expected an amd64 kernel package.'
    case "$pkg" in
        linux-image-"$release"|linux-image-unsigned-"$release") ;;
        linux-image-"$legacy"|linux-image-unsigned-"$legacy") release=$legacy ;;
        smolvm-worker-kernel-canary)
            # This older package name does not identify the kernel it contains.
            payload_release=$(dpkg-deb --fsys-tarfile "$deb" | tar -tf - | awk -v p="$release" -v l="$legacy" '
                { sub(/^\.\//, "") }
                $0=="boot/vmlinuz-" p || $0=="boot/vmlinuz-" l { sub(/^boot\/vmlinuz-/, ""); print; n++ }
                END { exit n>1 }') || fail 'Cannot identify a unique kernel in the legacy package.'
            # Some packages create the image in postinst. Check the boot files after dpkg.
            release=${payload_release:-$pmd}
            ;;
        *) fail 'Unexpected kernel package name.' ;;
    esac
    if [[ ${deb##*/} == "linux-image-$pmd-amd64.deb" && "$release" != "$pmd" ]]; then
        fail "Release asset contains $release, expected $pmd."
    fi
    printf 'Verified package metadata: %s %s (%s)\n' "$pkg" "$arch" "$deb"
fi
echo "Stock kernels use Native Fork. Booting $release enables Kernel CoW Fork for eligible machines after the Worker detects smolvm_cow_v1."
echo "Running: $running"
printf 'Kernel images: %s\n' "${images[*]:-(none)}"

# Match GRUB's version-specific, non-recovery menu IDs and their own submenu.
# A different distribution, layout or ambiguous entry needs manual selection.
entry_for() {
    [[ -r "$cfg" ]] || return 1
    awk -F"'" -v release="$1" '
        /^submenu / { parent=$(NF-1) }
        /^}/ { parent="" }
        /^[[:space:]]+menuentry / && parent ~ /^gnulinux-advanced-[A-Za-z0-9-]+$/ {
            id=$(NF-1)
            if (id == "gnulinux-" release "-advanced-" substr(parent, 19)) {
                entry=parent ">" id; n++
            }
        }
        END { if (n==1) print entry; else exit 1 }
    ' "$cfg"
}
bootable() { [[ -s "/boot/vmlinuz-$1" && -s "/boot/initrd.img-$1" ]]; }
if [[ -z "$stock" ]]; then
    if [[ "$running" != *smolvm-cow* ]]; then
        stock=$running
    elif [[ -r "$fallback" ]]; then
        for image in "${images[@]}"; do
            candidate=${image#/boot/vmlinuz-}
            [[ "$candidate" != *smolvm-cow* ]] || continue
            if entry=$(entry_for "$candidate") && grep -Fxq "GRUB_DEFAULT='$entry'" "$fallback"; then
                stock=$candidate
                break
            fi
        done
    fi
fi
stock_entry=''
if [[ -n "$stock" ]]; then stock_entry=$(entry_for "$stock" || true); fi
cow_entry=$(entry_for "$release" || true)
echo "Stock fallback: ${stock:-choose --stock-release}  GRUB: ${stock_entry:-unverified}"
echo "Kernel CoW GRUB: ${cow_entry:-unverified}"
if [[ ! -r "$cfg" ]]; then echo "Read access to $cfg is required to verify entries (try sudo with --dry-run)."; fi

# grub-reboot can leave next_entry pinned indefinitely on diskfilter/LVM.
# Probe the environment block itself, since /boot can be a separate device.
grubenv=/boot/grub/grubenv
oneshot=unknown
if layers=$(grub-probe --target=abstraction "$grubenv" 2>/dev/null); then
    oneshot=available
    for layer in $layers; do
        case "$layer" in diskfilter|lvm) oneshot="blocked ($layer)";; esac
    done
fi
echo "GRUB one-shot environment: $oneshot"

verify_cow() {
    [[ "$running" == "$release" ]] || fail "Boot $release using the one-shot test first."
    bootable "$stock" && bootable "$release" && [[ -n "$stock_entry" && -n "$cow_entry" ]] || fail 'Stock and tested images, initrds and unique GRUB entries are required.'
    [[ -f "$fallback" ]] && grep -Fxq "GRUB_DEFAULT='$stock_entry'" "$fallback" || fail 'Verified stock fallback missing.'
    local features
    features=$(query_pmd) || return 1
    [[ "$features" == pmd_2mb=1 ]] || fail '2 MiB PMD capability unavailable.'
    [[ -r /sys/kernel/mm/ksm/run ]] || fail 'KSM is unavailable in this kernel.'
    echo "Verified running PMD CoW + KSM kernel and bootable stock fallback: $stock"
}
if "$verify"; then verify_cow; exit; fi
promoted_line="GRUB_DEFAULT='$cow_entry'"
if [[ -e "$promotion" || -L "$promotion" ]]; then
    [[ ! -L "$promotion" && -f "$promotion" ]] || fail "Inspect conflicting $promotion."
    previous=$(cat "$promotion")
    if [[ -z "$cow_entry" || "$previous" != "$promoted_line" ]]; then
        # A stock boot may still have a promotion for the other supported image.
        other=$legacy
        if [[ "$release" == "$legacy" ]]; then other=$pmd; fi
        other_entry=$(entry_for "$other") && [[ "$previous" == "GRUB_DEFAULT='$other_entry'" && "$promote" == false ]] || fail "Inspect conflicting $promotion."
    fi
fi
if "$promote"; then
    echo "Plan: verify running PMD CoW + KSM, then promote $cow_entry. Retain stock fallback $stock_entry."
    [[ "$mode" == --apply ]] || exit 0
    (( EUID == 0 )) || fail 'Use sudo for --apply.'
    verify_cow
    if [[ ! -e "$promotion" ]]; then
        tmp=$(mktemp /etc/default/grub.d/.smolvm-tested.XXXXXX)
        trap 'rm -f -- "$tmp"' EXIT
        printf '%s\n' "$promoted_line" >"$tmp"; chmod 644 "$tmp"
        ln -- "$tmp" "$promotion"
    fi
    if ! update-grub || ! grep -Fq "set default=\"$cow_entry\"" "$cfg"; then
        rm -f -- "$promotion"
        update-grub || fail 'GRUB regeneration failed. Inspect the stock fallback before rebooting.'
        fail 'Could not verify promoted default; restored stock selection.'
    fi
    echo "Verified persistent default: $cow_entry. Stock fallback remains available."
    exit 0
fi
target=$release
if "$rollback"; then target=$stock; fi
echo "Plan: pin the stock entry in $fallback, then run update-grub and verify the rendered default."
if ! "$rollback" && [[ ! -s /boot/vmlinuz-$release ]]; then
    printf 'Install trusted kernel package: dpkg -i %q\n' "${deb:-<verified release .deb>}"
fi
next_entry=$cow_entry
if "$rollback"; then next_entry=$stock_entry; fi
echo "Verify kernel and initrd for ${target:-stock}."
if [[ -n "$next_entry" ]]; then
    printf 'Select the next boot: grub-reboot %q\n' "$next_entry"
else
    echo "Select the next boot: grub-reboot '<verified submenu ID>><verified kernel entry ID>'"
fi
echo 'After manual reboot run sudo deepfork-deploy kernel --verify. Roll back with sudo deepfork-deploy kernel --rollback --apply --yes.'
[[ "$mode" == --apply ]] || exit 0

(( EUID == 0 )) || fail 'Use sudo for --apply.'
[[ -n "$stock" && -n "$stock_entry" ]] && bootable "$stock" || fail 'Cannot verify a bootable stock fallback. Check --stock-release and GRUB.'
[[ "$oneshot" == available ]] || fail 'GRUB cannot verify a clearable one-shot entry on this boot device.'
for cmd in update-grub grub-reboot grub-editenv; do command -v "$cmd" >/dev/null || fail "Missing $cmd."; done
grub-editenv "$grubenv" list >/dev/null || fail 'Cannot read the GRUB environment.'
[[ -d /etc/default/grub.d ]] || fail 'Debian GRUB configuration directory missing.'
line="GRUB_DEFAULT='$stock_entry'"
if [[ -e "$fallback" || -L "$fallback" ]]; then
    [[ ! -L "$fallback" && -f "$fallback" && "$(cat "$fallback")" == "$line" ]] || fail "Inspect conflicting $fallback before proceeding."
else
    # Create atomically without replacing another administrator's file.
    tmp=$(mktemp /etc/default/grub.d/.smolvm-stock.XXXXXX)
    trap 'rm -f -- "$tmp"' EXIT
    printf '%s\n' "$line" >"$tmp"
    chmod 644 "$tmp"
    ln -- "$tmp" "$fallback"
fi
verify_default() {
    [[ "$(entry_for "$stock")" == "$stock_entry" ]] && bootable "$stock" &&
        grep -Fq "set default=\"$stock_entry\"" "$cfg" &&
        grep -Fq 'set default="${next_entry}"' "$cfg" &&
        grep -Eq '^[[:space:]]*save_env[[:space:]]+next_entry[[:space:]]*$' "$cfg"
}
# A new one-shot test or rollback must always start with the stock default.
if [[ -f "$promotion" ]]; then rm -- "$promotion"; fi
update-grub
verify_default || fail 'Stock default or GRUB one-shot support not verified. Inspect GRUB before rebooting.'
if ! "$rollback" && [[ ! -s /boot/vmlinuz-$release ]]; then
    dpkg -i "$deb"
fi
if ! "$rollback"; then
    [[ -s /boot/vmlinuz-$release ]] || fail "Package did not install /boot/vmlinuz-$release."
    if [[ ! -s /boot/initrd.img-$release ]]; then update-initramfs -c -k "$release"; fi
    update-grub
fi
verify_default && bootable "$target" || fail 'Boot files or stock fallback could not be verified.'
selected=$(entry_for "$target") || fail "Cannot resolve exact GRUB entry for $target."
grub-reboot "$selected"
grub-editenv "$grubenv" list | grep -Fxq "next_entry=$selected" || fail 'Could not verify next_entry.'
echo "Verified next boot: $selected. Persistent fallback: $stock_entry. Reboot when ready."
