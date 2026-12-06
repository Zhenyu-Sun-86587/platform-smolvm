#!/bin/bash
# Enrich an offline, whole-filesystem Debian ext4 image. Work on a private
# sibling copy and publish it by rename only after an offline filesystem check.
set -euo pipefail
export LC_ALL=C

usage() {
    echo "Usage: sudo $0 [--dry-run] IMAGE.ext4"
    echo "Use a staged image for a new immutable template generation. --dry-run reads/checks the source."
    echo "Set ENRICH_APT_FREE_MIB for a larger apt transaction (default 384 MiB)."
}
die() { echo "$*" >&2; exit 1; }

mode=apply
case ${1-} in
    --dry-run) mode=inspect; shift ;;
    --private-worker) mode=worker; shift ;;
    --help|-h) usage; exit 0 ;;
esac
[[ $# == 1 && $1 != -* ]] || { usage >&2; exit 2; }
[[ -f $1 && ! -L $1 ]] || die "Expected a regular ext4 image file at $1"
image=$(realpath -e -- "$1")
(( EUID == 0 )) || die "Run as root for loop-device checks and offline image preparation."

# Use the deployed image's own signed apt sources. Never change its suite.
packages=(curl ca-certificates iputils-ping dnsutils vim git jq sudo less unzip iproute2 openssh-client)
# SHA-256 published for this archive in the upstream cli/cli release.
gh_version=2.106.0
gh_archive_sha=a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033
gh_archive="gh_${gh_version}_linux_amd64"

if [[ $mode != inspect ]]; then
    script=$(realpath -e -- "$0")
fi
if [[ $mode == apply ]]; then
    exec unshare --mount --propagation private --uts --pid --fork --kill-child \
        /bin/bash "$script" --private-worker "$image"
fi
if [[ $mode == worker && $$ != 1 ]]; then
    die "The private worker requires the mount, PID and UTS namespaces created by this script."
fi
parent=$(dirname -- "$image")
exec {dir_lock}<"$parent"
flock -n "$dir_lock" || die "Another image operation holds the directory lock on $parent"
loops=$(losetup -j "$image")
[[ -z $loops ]] || die "Detach the image from its loop device before preparation: $loops"
[[ $(blkid -p -s TYPE -o value "$image") == ext4 ]] || die "Expected a whole ext4 filesystem"
metadata=$(dumpe2fs -h "$image")
free_bytes=$(awk '/^Free blocks:/ {f=$NF} /^Reserved block count:/ {r=$NF} /^Block size:/ {b=$NF}
    END {printf "%.0f", (f-r)*b}' <<<"$metadata")
echo "Image: $image ($(stat -c %s "$image") bytes); ext4 free excluding reserve: $free_bytes bytes"
df -B1 --output=target,avail "$parent"
if [[ $mode == inspect ]]; then
    e2fsck -fn "$image"
    exit
fi

config=$(dirname -- "$script")/../../../guest/templates/system-debian/configure-sandbox-user.sh
# The guest configuration assets can also be deployed alongside this script.
[[ -r $config ]] || config=$(dirname -- "$script")/configure-sandbox-user.sh
[[ -f $config && -r $config ]] || die "Missing configure-sandbox-user.sh (guest/templates/system-debian or next to this script)"

legacy_login=${config%/*}/retire-legacy-login.sh
[[ -r $legacy_login ]] || die "Missing $legacy_login"
desktop_dir=$(dirname -- "$config")/../desktop
min_free_mib=${ENRICH_APT_FREE_MIB:-384}
[[ $min_free_mib =~ ^[1-9][0-9]{0,5}$ ]] || die "ENRICH_APT_FREE_MIB must be a positive integer up to 999999"
source_state=$(stat -c '%d:%i:%s:%y:%z' "$image")
hostname localhost
stage=$(mktemp -d -- "$parent/.enrich-debian.XXXXXXXX")
candidate=$stage/image
root=$stage/root
mkdir "$root"
cleanup() {
    if mountpoint -q "$root"; then
        umount -R "$root" || { echo "Unmount failed; staged copy retained at $stage" >&2; return 1; }
    fi
    rm -rf -- "$stage"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
cp --reflink=auto --sparse=always --preserve=all -- "$image" "$candidate"
# e2fsck exit 1 means it corrected the staged filesystem.
fsck_result=0
e2fsck -pf "$candidate" || fsck_result=$?
(( fsck_result <= 1 )) || die "e2fsck failed on the staged image ($fsck_result)"
mount -o loop,ro,noload "$candidate" "$root"
guest() { chroot "$root" /usr/bin/env -i HOME=/root PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C "$@"; }
guest grep -qx 'ID=debian' /etc/os-release || die "Expected Debian"

dns_profile() {
    local asset dest
    for asset in selfhost-dns.py selfhost-dns.service selfhost-resolv.service selfhost-resolv.path; do
        dest="/etc/systemd/system/$asset"
        [[ $asset != *.py ]] || dest="/usr/local/libexec/$asset"
        if [[ $1 == check ]]; then
            guest cmp -s - "$dest" <"${config%/*}/$asset" || return 1
        else
            guest sh -ec 'mkdir -p "${1%/*}"; cat >"$1"; chmod 0644 "$1"' sh "$dest" <"${config%/*}/$asset"
        fi
    done
    for asset in selfhost-dns.service selfhost-resolv.path selfhost-resolv.service; do
        dest="/etc/systemd/system/multi-user.target.wants/$asset"
        if [[ $1 == check ]]; then
            [[ $(guest readlink "$dest") == "../$asset" ]] || return 1
        else
            guest ln -sfn "../$asset" "$dest"
        fi
    done
    if [[ $1 == check ]]; then
        guest grep -Fxq 'nameserver 127.31.53.1' /etc/resolv.conf
    else
        guest /usr/bin/python3 /usr/local/libexec/selfhost-dns.py configure
    fi
}

# Legacy release images contain four temporary SSH test keys. Match their
# exact bytes before cleaning a candidate, preserving unrelated site files.
legacy_keys() {
    guest /bin/sh -seu -- "$1" <<'KEYS'
while read -r digest name; do
    path=/tmp/$name
    [ -f "$path" ] && [ ! -L "$path" ] || continue
    actual=$(sha256sum "$path")
    [ "${actual%% *}" = "$digest" ] || continue
    [ "$1" = clean ] || exit 1
    [ "$(stat -c %h "$path")" = 1 ] || { echo "Unexpected hard links to $path" >&2; exit 1; }
    shred -n 0 -z -u -- "$path"
done <<'DIGESTS'
bc8fee5d0865d1fc8cf671ffaa3abaa2004ac3722adb02604cdd893d743e12bd platform-client
461b6690535845fc791e7a8d8c656c80928a94ed0b49a200418edbb0c9de23ad platform-key-1
e154e54407d15936d83b4ff5e32faa6d2ce72c4d32708c27a66963a562ba4661 platform-key-2
f8574e02eb6d211258679874f0b62c21dcafca9b04c628b524bd4e6041b9f291 platform-key-3
DIGESTS
KEYS
}

missing_packages() {
    guest /bin/sh -ec '
        installed() {
            status=$(dpkg-query -W -f="\${db:Status-Status}" "$1" 2>/dev/null) || status=absent
            [ "$status" = installed ]
        }
        for pkg do
            installed "$pkg" && continue
            # Trixie provides the virtual dnsutils package through bind9-dnsutils.
            if [ "$pkg" = dnsutils ] && installed bind9-dnsutils; then continue; fi
            echo "$pkg"
        done' sh "${packages[@]}"
}
desktop=false
if guest test -x /usr/local/libexec/sandbox-desktop; then
    desktop=true
    [[ -r $desktop_dir/install.sh ]] || die "Missing guest/templates/desktop for the desktop image"
    packages+=(firefox-esr feh gnome-themes-extra librsvg2-common fonts-dejavu-core xfce4-terminal tint2 papirus-icon-theme fonts-jetbrains-mono)
    min_free_mib=${ENRICH_APT_FREE_MIB:-1500}
fi
agent_dirs() {
    guest /bin/sh -seu -- "$1" <<'DIRS'
for path in /home/pock/.claude /home/pock/.codex /home/pock/.gemini /home/pock/.gemini/antigravity; do
    [ ! -L "$path" ] || exit 1
    if [ "$1" = install ]; then
        install -d -m 0700 -o pock -g pock "$path"
    fi
    [ "$(stat -c '%U:%G:%a' "$path")" = pock:pock:700 ]
done
DIRS
}
missing=$(missing_packages)
gh_path=/usr/local/bin/gh
if [[ $(guest readlink "$gh_path") == sandbox-git-credential ]]; then
    # In an assembled guest, the wrapper needs /proc and delegates here.
    gh_path=/usr/local/libexec/sandbox-platform/gh
fi
gh_ready() {
    guest "$gh_path" --version 2>/dev/null | grep -F "gh version $gh_version " >/dev/null
}
if [[ -z $missing && $fsck_result == 0 ]] &&
    grep -Eq '^Filesystem state:[[:space:]]+clean$' <<<"$metadata" &&
    gh_ready && agent_dirs check && { ! $desktop || sh "$desktop_dir/install.sh" "$root" --check; } && dns_profile check && legacy_keys check && guest /bin/sh -s -- --check <"$config" && guest /bin/sh -s -- --check <"$legacy_login" &&
    guest /bin/sh -ec '
        [ -z "$(find /var/lib/apt/lists -mindepth 1 -print -quit)" ] &&
        [ -z "$(find /var/cache/apt/archives -type f ! -name lock -print -quit)" ] &&
        visudo -c >/dev/null &&
        [ "$(runuser -u pock -- sudo -n /usr/bin/id -u)" = 0 ]'; then
    echo "Image already enriched"
    sha256sum "$image"
    exit 0
fi
available=$(df -B1 --output=avail "$root" | awk 'NR==2 {print $1}')
needs_space=false
if [[ -n $missing ]] || ! gh_ready; then needs_space=true; fi
umount "$root"
if $needs_space; then
    # Allow for apt indices, compressed archives and unpacking on small bases.
    # Grow in 64 MiB increments, only before installing missing packages.
    mib=$((1024 * 1024))
    shortfall=$((min_free_mib * mib - available))
    if (( shortfall > 0 )); then
        growth=$(( ((shortfall + 64*mib - 1) / (64*mib)) * 64 ))
        echo "Growing staged ext4 by $growth MiB"
        truncate -s "+${growth}M" "$candidate"
        resize2fs "$candidate"
    fi
fi
mount -o loop "$candidate" "$root"
if ! gh_ready; then
    [[ $(guest dpkg --print-architecture) == amd64 ]] || die "System image requires amd64"
    curl -fLsS --retry 3 --connect-timeout 15 -o "$stage/gh.tar.gz" \
        "https://github.com/cli/cli/releases/download/v${gh_version}/${gh_archive}.tar.gz"
    (cd "$stage" && echo "$gh_archive_sha  gh.tar.gz" | sha256sum -c -)
    tar -xzf "$stage/gh.tar.gz" -C "$stage" "$gh_archive/bin/gh"
    install -D -T -m 0755 -- "$stage/$gh_archive/bin/gh" "$root$gh_path"
    gh_ready || die "GitHub CLI verification failed"
fi
legacy_keys clean
# Keep chroot service sockets, processes and device nodes local to this run.
for dir in dev proc run; do
    [[ -d $root/$dir && ! -L $root/$dir ]] || die "Invalid guest directory /$dir"
done
mount -t tmpfs -o mode=0755,nosuid tmpfs "$root/dev"
for spec in null:3 zero:5 full:7 random:8 urandom:9; do
    mknod -m 666 "$root/dev/${spec%:*}" c 1 "${spec#*:}"
done
mknod -m 666 "$root/dev/tty" c 5 0
mkdir "$root/dev/pts"
mount -t devpts -o newinstance,ptmxmode=0666,mode=0620,gid=5 devpts "$root/dev/pts"
guest ln -s pts/ptmx /dev/ptmx
mount -t proc -o nosuid,nodev,noexec proc "$root/proc"
mount -t tmpfs -o mode=0755,nosuid,nodev tmpfs "$root/run"
guest ln -s /proc/self/fd /dev/fd

if $desktop && [[ " $missing " == *firefox-esr* ]]; then
    curl -fsSL --retry 3 https://packages.mozilla.org/apt/repo-signing-key.gpg -o "$stage/mozilla.asc"
    mkdir -m700 "$stage/gnupg"
    fingerprint=$(gpg --homedir "$stage/gnupg" --batch --show-keys --with-colons "$stage/mozilla.asc" |
        awk -F: '$1=="pub" {primary=1} $1=="fpr" && primary {print $10; primary=0}')
    [[ $fingerprint == 35BAA0B33E9EB396F59CA838C0BA5CE6DC6315A3 ]] || die "Mozilla APT signing key mismatch"
    install -Dm644 "$stage/mozilla.asc" "$root/etc/apt/keyrings/mozilla.asc"
    echo 'deb [arch=amd64 signed-by=/etc/apt/keyrings/mozilla.asc] https://packages.mozilla.org/apt mozilla main' > "$root/etc/apt/sources.list.d/mozilla.list"
fi
if [[ -n $missing ]]; then
    mapfile -t to_install <<<"$missing"
    guest /bin/sh -seu -- "${to_install[@]}" 3</etc/resolv.conf <<'APT'
# Preserve a guest resolver symlink (including a dangling systemd-resolved
# link) and any site-specific service-start policy across the apt transaction.
saved=$(mktemp -d)
for path in /etc/resolv.conf /usr/sbin/policy-rc.d; do
    if [ -e "$path" ] || [ -L "$path" ]; then mv -- "$path" "$saved/"; fi
done
cat <&3 >/etc/resolv.conf
exec 3<&-
chmod 0644 /etc/resolv.conf
printf '#!/bin/sh\nexit 101\n' >/usr/sbin/policy-rc.d
chmod 0755 /usr/sbin/policy-rc.d
export DEBIAN_FRONTEND=noninteractive
apt-get -o Acquire::Retries=3 -o Acquire::Languages=none -o APT::Update::Error-Mode=any update
apt-get -o Acquire::Retries=3 -o Dpkg::Use-Pty=0 -y --no-remove --no-install-recommends install "$@"
for path in /etc/resolv.conf /usr/sbin/policy-rc.d; do
    rm -f -- "$path"
    orig=$saved/${path##*/}
    if [ -e "$orig" ] || [ -L "$orig" ]; then mv -- "$orig" "$path"; fi
done
rmdir "$saved"
APT
fi
guest /bin/sh -s <"$config"
guest /bin/sh -s <"$legacy_login"
dns_profile install
agent_dirs install
if $desktop; then sh "$desktop_dir/install.sh" "$root"; fi
guest /bin/sh -ec 'apt-get clean && find /var/lib/apt/lists -mindepth 1 -delete'
missing=$(missing_packages)
[[ -z $missing ]] || die "Package verification failed for: $missing"
guest visudo -c
uid=$(guest runuser -u pock -- sudo -n /usr/bin/id -u)
[[ $uid == 0 ]] || die "Pock passwordless sudo check failed"
guest /bin/sh -s -- --check <"$legacy_login" || die "Legacy sandbox login retirement check failed"
umount -R "$root"
e2fsck -fn "$candidate"
sync -f "$candidate"
loops=$(losetup -j "$image")
[[ -z $loops && $source_state == "$(stat -c '%d:%i:%s:%y:%z' "$image")" ]] ||
    die "Image changed or was attached during preparation; discarding staged copy"
mv -fT -- "$candidate" "$image"
sync -f "$parent"
sha256sum "$image"
