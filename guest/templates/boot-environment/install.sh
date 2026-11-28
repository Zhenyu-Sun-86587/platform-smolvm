#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    echo 'usage: install.sh DEBIAN_ROOTFS' >&2
    exit 2
fi
source_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(realpath -e -- "$1")
if [ "$root" = / ] || [ ! -x "$root/usr/bin/python3" ]; then
    echo 'use a prepared System Debian Guest rootfs with python3 installed' >&2
    exit 2
fi
commands="$root/usr/local/libexec"
units="$root/etc/systemd/system"
unit=sandbox-boot-environment.service
for path in "$commands/sandbox-boot-environment" "$units/$unit" "$units/sysinit.target.wants/$unit"; do
    case "$(realpath -m -- "$path")" in
        "$root"/*) ;;
        *) echo 'boot environment installation path escapes the Guest rootfs' >&2; exit 2 ;;
    esac
done
install -d -m 0755 "$commands" "$units/sysinit.target.wants"
install -T -m 0755 "$source_dir/sandbox-boot-environment" "$commands/sandbox-boot-environment"
install -T -m 0644 "$source_dir/$unit" "$units/$unit"
ln -sfn "../$unit" "$units/sysinit.target.wants/$unit"
