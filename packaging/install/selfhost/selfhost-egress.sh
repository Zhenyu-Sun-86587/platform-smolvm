#!/bin/bash
# Attach this installation's managed router to the outbound interface.
set -euo pipefail
export LC_ALL=C
if [[ ${1-} == --install ]]; then
    lib_dir=${2:?installed helper directory}
    # Unit arguments are absolute paths provided by the installation.
    [[ $lib_dir =~ ^/[a-zA-Z0-9_./-]+$ && $3 =~ ^/[a-zA-Z0-9_./-]+$ ]]
    if [[ $(realpath "$0") != "$(realpath -m "$lib_dir/selfhost-egress.sh")" ]]; then
        install -Dm755 "$0" "$lib_dir/selfhost-egress.sh"
    fi
    unit=/etc/systemd/system/deepfork-guest-egress
    cat >"$unit.service" <<UNIT
[Unit]
Description=Connect the Deepfork guest router to the worker uplink
After=deepfork-resourced.service network-online.target
[Service]
Type=oneshot
ExecStart=/bin/bash $lib_dir/selfhost-egress.sh $3 $4 $5
UNIT
    cat >"$unit.path" <<UNIT
[Unit]
Description=Watch for new Deepfork guest router namespaces
PartOf=deepfork-resourced.service
ConditionFileIsExecutable=$lib_dir/selfhost-egress.sh
[Path]
PathChanged=$3
[Install]
WantedBy=deepfork-resourced.service
UNIT
    cat >"$unit.timer" <<UNIT
[Unit]
Description=Reconcile the Deepfork guest uplink after route and resolver changes
PartOf=deepfork-resourced.service
ConditionFileIsExecutable=$lib_dir/selfhost-egress.sh
[Timer]
OnBootSec=2s
OnUnitInactiveSec=15s
AccuracySec=1s
[Install]
WantedBy=deepfork-resourced.service
UNIT
    chmod 0644 "$unit.service" "$unit.path" "$unit.timer"
    systemctl daemon-reload
    systemctl enable --now deepfork-guest-egress.path deepfork-guest-egress.timer
    systemctl start deepfork-guest-egress.service
    exit
fi
pins=${1:?worker network-namespaces directory}
cidr=${2:?guest network CIDR}
gateway=${3:?guest router IPv4}
host_if=df-out-host
router_if=df-out
transit_host=169.254.245.1
transit_peer=169.254.245.2

# Worker namespaces are pinned as nsfs mounts while a TAP is published.
# A different installation on this host may own other pins or interfaces.
for pin in "$pins"/router-*; do
    mountpoint -q "$pin" || continue
    ns=(nsenter --net="$pin" --)
    if ! "${ns[@]}" ip -o -4 address show dev lo | grep -Fq " $gateway/32 "; then continue; fi

    wan=$(ip -j -4 route get 1.1.1.1 | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["dev"])')
    [[ $wan =~ ^[[:alnum:]_.-]+$ && $wan != "$host_if" ]]
    upstream=$(python3 - <<'PY'
import ipaddress
from pathlib import Path
for path in [Path("/etc/resolv.conf"), Path("/run/systemd/resolve/resolv.conf")]:
    if path.is_file():
        for line in path.read_text().splitlines():
            fields = line.split()
            if fields[:1] == ["nameserver"] and len(fields) >= 2:
                addr = ipaddress.ip_address(fields[1])
                if addr.version == 4 and not addr.is_loopback and not addr.is_unspecified:
                    print(addr)
                    raise SystemExit
raise SystemExit("no routable IPv4 resolver configured on worker")
PY
)
    state=/run/deepfork-selfhost-egress
    mkdir -p "$state"
    desired="$(stat -Lc '%d:%i' "$pin") $wan $upstream $cidr"
    # Reject a conflicting operator route before creating links or changing nft.
    for prefix in "$cidr" 169.254.245.0/30; do
        route=$(ip -4 route show exact "$prefix")
        if [[ -n $route && " $route " != *" dev $host_if "* ]]; then
            echo "Self-host egress network overlaps an existing route: $route" >&2
            exit 1
        fi
    done
    if [[ -e "$state/ready" && $(cat "$state/ready") == "$desired" ]] &&
        [[ -e /sys/class/net/$host_if ]] && nft list table ip deepfork_egress >/dev/null 2>&1 &&
        [[ $(sysctl -n net.ipv4.ip_forward) == 1 ]] &&
        [[ " $(ip -4 route show exact "$cidr") " == *" via $transit_peer dev $host_if "* ]] &&
        [[ " $("${ns[@]}" ip -4 route show default) " == *"default via $transit_host dev $router_if "* ]]; then
        exit 0
    fi
    if ! "${ns[@]}" ip link show "$router_if" >/dev/null 2>&1; then
        if ip link show "$host_if" >/dev/null 2>&1; then
            [[ $(cat /sys/class/net/$host_if/ifalias) == deepfork-selfhost-egress ]]
            ip link del "$host_if"
        fi
        "${ns[@]}" ip link add "$router_if" type veth peer name "$host_if" netns 1
        ip link set "$host_if" alias deepfork-selfhost-egress
    fi
    [[ $(cat /sys/class/net/$host_if/ifalias) == deepfork-selfhost-egress ]]

    # Install host-side policy before bringing up the link. Private DNS stays
    # in the Worker. Only the transit DNS endpoint reaches the host's resolver.
    nft -f - <<NFT
add table ip deepfork_egress
delete table ip deepfork_egress
table ip deepfork_egress {
 chain dns {
  type nat hook prerouting priority dstnat; policy accept;
  iifname "$host_if" ip daddr $transit_host udp dport 53 dnat to $upstream
  iifname "$host_if" ip daddr $transit_host tcp dport 53 dnat to $upstream
 }
 chain host_input {
  type filter hook input priority filter; policy accept;
  iifname "$host_if" drop
 }
 chain guests {
  type filter hook forward priority filter; policy accept;
  iifname "$host_if" ip saddr != $cidr drop
  iifname "$host_if" oifname != "$wan" drop
  iifname "$host_if" ct status dnat ip daddr $upstream udp dport 53 accept
  iifname "$host_if" ct status dnat ip daddr $upstream tcp dport 53 accept
  iifname "$host_if" ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4 } drop
  oifname "$host_if" ct state != { established, related } drop
 }
 chain nat {
  type nat hook postrouting priority srcnat; policy accept;
  iifname "$host_if" oifname "$wan" ip saddr $cidr masquerade
 }
}
NFT
    ip addr replace "$transit_host/30" dev "$host_if"
    ip link set "$host_if" up
    "${ns[@]}" ip addr replace "$transit_peer/30" dev "$router_if"
    "${ns[@]}" ip link set "$router_if" up
    ip route replace "$cidr" via "$transit_peer" dev "$host_if"
    sysctl -qw net.ipv4.ip_forward=1
    "${ns[@]}" ip route replace default via "$transit_host" dev "$router_if"
    echo "$desired" >"$state/ready"
    exit 0
done
