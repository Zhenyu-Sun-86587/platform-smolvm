# Run inside the guest, with its installed helper and API method in "$@".
queue=/sys/block/vda/queue/read_ahead_kb
unit=sandbox-desktop.service
if [ -f /usr/local/libexec/sandbox-desktop-gateway.py ] && [ ! -d /run/sandbox-desktop ] &&
   [ -w "$queue" ] && [ "$(findmnt -nro MAJ:MIN /)" = "$(cat /sys/block/vda/dev)" ]; then
    read -r previous < "$queue"
    if [ "$previous" -ge 4096 ]; then
        # The transient unit owns cleanup even if the requesting RPC disconnects.
        # Restore only settings this start actually changed.
        state=/run/sandbox-desktop-startup-io
        cpus=/sys/fs/cgroup/system.slice/$unit/cpuset.cpus
        restore="/bin/sh -c 'if grep -qx 128 $queue; then echo $previous > $queue; fi
            if [ -f $state/start-cpu ] && [ -f $cpus ] && grep -Fqxf $state/start-cpu $cpus; then cat $state/allowed > $cpus; fi; exit 0'"
        # A large virtio optimal I/O size induces 8 MiB read-ahead. Sparse ELF
        # faults need much less. Launching on one vCPU also reduces contention
        # while X, Openbox and feh fault in their initial working sets.
        systemd-run --quiet --collect --wait --pipe --unit=sandbox-desktop-startup-io \
            --property=RuntimeDirectory=sandbox-desktop-startup-io --property="ExecStopPost=$restore" \
            /bin/sh -es -- "$queue" "$unit" "$cpus" "$state" >&2 <<'START' || :
queue=$1
unit=$2
cpus=$3
state=$4
echo 128 > "$queue"
systemctl start --no-block "$unit"
for attempt in 1 2 3 4 5; do
    if [ -f "$cpus" ]; then
        read -r mask < "$cpus"
        read -r allowed < "$cpus.effective"
        if [ -z "$mask" ] && [ "$allowed" = "$(cat /sys/devices/system/cpu/possible)" ] &&
           [ "$allowed" != "${allowed%%[-,]*}" ]; then
            echo "$allowed" > "$state/allowed"
            echo "${allowed%%[-,]*}" > "$state/start-cpu"
            cat "$state/start-cpu" > "$cpus" || :
        fi
        break
    fi
    sleep 0.02
done
systemctl start "$unit"
START
    fi
fi
exec "$@"
