#!/usr/bin/env bash
set -euo pipefail
canary=6.18.65-smolvm-cow-canary
usage() {
    cat <<'HELP'
Usage: kernel-cow-wizard.sh [--dry-run | --apply] [--rollback | --verify | --promote] [--deb FILE] [--stock-release RELEASE]
Default: inspect local Linux images, initrds and Debian/Ubuntu GRUB 2 entries and print the plan.
Install accepts a trusted local amd64 linux-image deb (searches the current directory by default).
Apply pins the stock kernel as the persistent GRUB fallback and selects the next boot only.
Verify checks a running PMD canary and its stock fallback. Promote makes that verified boot persistent.
Rollback restores the stock default and selects it for the next boot. Reboot manually with console access.
Exit 0: plan printed or selection verified. Exit 1: unmet prerequisite. Exit 2: invalid arguments.
HELP
}
fail() { echo "$*" >&2; exit 1; }
invalid() { usage >&2; exit 2; }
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
echo "Stock kernels use Native Fork. Booting $canary enables Kernel CoW Fork for eligible machines after the Worker detects smolvm_cow_v1."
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
            release=${image#/boot/vmlinuz-}
            [[ "$release" != *smolvm-cow* ]] || continue
            if entry=$(entry_for "$release") && grep -Fxq "GRUB_DEFAULT='$entry'" "$fallback"; then
                stock=$release
                break
            fi
        done
    fi
fi
stock_entry=''
if [[ -n "$stock" ]]; then stock_entry=$(entry_for "$stock" || true); fi
canary_entry=$(entry_for "$canary" || true)
echo "Stock fallback: ${stock:-choose --stock-release}  GRUB: ${stock_entry:-unverified}"
echo "Canary GRUB: ${canary_entry:-unverified}"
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

if (( modes == 0 )) && [[ -z "$deb" ]]; then
    candidates=(./linux-image-"$canary"_*.deb ./linux-image-unsigned-"$canary"_*.deb)
    if (( ${#candidates[@]} == 1 )); then deb=${candidates[0]}; fi
    if (( ${#candidates[@]} > 1 )); then echo 'Several kernel debs found. Select one with --deb.'; fi
fi
if [[ -n "$deb" ]]; then
    deb=$(realpath -e -- "$deb") || fail 'Kernel deb not found.'
    pkg=$(dpkg-deb -f "$deb" Package)
    arch=$(dpkg-deb -f "$deb" Architecture)
    [[ "$arch" == amd64 && ( "$pkg" == "linux-image-$canary" || "$pkg" == "linux-image-unsigned-$canary" ) ]] || fail 'Unexpected kernel deb package or architecture.'
    printf 'Verified package metadata: %s %s (%s)\n' "$pkg" "$arch" "$deb"
fi

verify_canary() {
    [[ "$running" == "$canary" ]] || fail "Boot $canary using the one-shot test first."
    bootable "$stock" && bootable "$canary" && [[ -n "$stock_entry" && -n "$canary_entry" ]] || fail 'Stock and tested images, initrds and unique GRUB entries are required.'
    [[ -f "$fallback" ]] && grep -Fxq "GRUB_DEFAULT='$stock_entry'" "$fallback" || fail 'Verified stock fallback missing.'
    grep -Fxq 'abi_id=smolvm_cow_v1' /sys/kernel/smolvm_cow/abi &&
        grep -Fxq 'syscall_nr=500' /sys/kernel/smolvm_cow/abi || fail 'Kernel CoW ABI v1 unavailable.'
    { cat /sys/kernel/smolvm_cow/abi; if [[ -r /sys/kernel/smolvm_cow/features ]]; then cat /sys/kernel/smolvm_cow/features; fi; } | awk '
        {gsub(/features=/,""); n=split(tolower($0),tokens,/[,[:space:]]+/);
         for (i=1;i<=n;i++) if (tokens[i] ~ /pmd/ && tokens[i] !~ /=(0|false|no|disabled)$/) found=1}
        END {exit !found}' || fail '2 MiB PMD capability unavailable.'
    [[ -r /sys/kernel/mm/ksm/run ]] || fail 'KSM is unavailable in this kernel.'
    echo "Verified running PMD CoW + KSM kernel and bootable stock fallback: $stock"
}
if "$verify"; then verify_canary; exit; fi
promoted_line="GRUB_DEFAULT='$canary_entry'"
if [[ -e "$promotion" || -L "$promotion" ]]; then
    [[ ! -L "$promotion" && -f "$promotion" && -n "$canary_entry" && $(cat "$promotion") == "$promoted_line" ]] || fail "Inspect conflicting $promotion."
fi
if "$promote"; then
    echo "Plan: verify running PMD CoW + KSM, then promote $canary_entry. Retain stock fallback $stock_entry."
    [[ "$mode" == --apply ]] || exit 0
    (( EUID == 0 )) || fail 'Use sudo for --apply.'
    verify_canary
    if [[ ! -e "$promotion" ]]; then
        tmp=$(mktemp /etc/default/grub.d/.smolvm-tested.XXXXXX)
        trap 'rm -f -- "$tmp"' EXIT
        printf '%s\n' "$promoted_line" >"$tmp"; chmod 644 "$tmp"
        ln -- "$tmp" "$promotion"
    fi
    if ! update-grub || ! grep -Fq "set default=\"$canary_entry\"" "$cfg"; then
        rm -f -- "$promotion"
        update-grub || fail 'GRUB regeneration failed. Inspect the stock fallback before rebooting.'
        fail 'Could not verify promoted default; restored stock selection.'
    fi
    echo "Verified persistent default: $canary_entry. Stock fallback remains available."
    exit 0
fi
target=$canary
if "$rollback"; then target=$stock; fi
echo "Plan: pin the stock entry in $fallback, then run update-grub and verify the rendered default."
if ! "$rollback" && ! bootable "$canary"; then
    printf 'Install trusted kernel package: dpkg -i %q\n' "${deb:-<supply --deb FILE>}"
fi
next_entry=$canary_entry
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
if ! "$rollback" && ! bootable "$canary"; then [[ -n "$deb" ]] || fail 'Provide a trusted local --deb FILE.'; fi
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
        grep -Fq 'set default="${next_entry}"' "$cfg"
}
# A new one-shot test or rollback must always start with the stock default.
if [[ -f "$promotion" ]]; then rm -- "$promotion"; fi
update-grub
verify_default || fail 'Stock default or GRUB one-shot support not verified. Inspect GRUB before rebooting.'
if ! "$rollback" && ! bootable "$canary"; then
    dpkg -i "$deb"
    update-grub
fi
verify_default && bootable "$target" || fail 'Boot files or stock fallback could not be verified.'
selected=$(entry_for "$target") || fail "Cannot resolve exact GRUB entry for $target."
grub-reboot "$selected"
grub-editenv "$grubenv" list | grep -Fxq "next_entry=$selected" || fail 'Could not verify next_entry.'
echo "Verified next boot: $selected. Persistent fallback: $stock_entry. Reboot when ready."
