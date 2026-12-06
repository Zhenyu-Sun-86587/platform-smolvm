package lifecycle

import (
	"context"
	"fmt"
	"strings"

	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// SanitizeGuestHostname converts a display name to a single DNS label.
func SanitizeGuestHostname(name string) string {
	var label strings.Builder
	for _, c := range name {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			label.WriteByte(byte(c))
		} else if label.Len() > 0 && label.String()[label.Len()-1] != '-' {
			label.WriteByte('-')
		}
		if label.Len() == 63 {
			break
		}
	}
	if hostname := strings.TrimSuffix(label.String(), "-"); hostname != "" {
		return hostname
	}
	return "sandbox"
}

const setGuestHostname = `
[ -n "$1" ] || exit 0
name=$1
hosts_current() {
    [ -f /etc/hosts ] && awk -v name="$name" '
        $1 == "127.0.1.1" { count++; if (NF != 2 || ($2 "") != (name "")) wrong=1 }
        END { exit !(count == 1 && !wrong) }' /etc/hosts
}
saved_current() {
    [ -f /etc/hostname ] &&
        { IFS= read -r saved && [ "$saved" = "$name" ] && ! IFS= read -r saved && [ -z "$saved" ]; } </etc/hostname
}
IFS= read -r live </proc/sys/kernel/hostname
if [ "$live" = "$name" ] && saved_current && hosts_current; then exit 0; fi

exec 9</etc
flock -x 9
new_temp() {
    tmp=$(mktemp /etc/.sandbox-hostname.XXXXXX)
    trap 'rm -f -- "$tmp"' 0
}
if ! hosts_current; then
    new_temp
    if [ -f /etc/hosts ]; then
        awk '$1 != "127.0.1.1"' /etc/hosts >"$tmp"
    else
        printf '127.0.0.1 localhost\n::1 localhost ip6-localhost\n' >"$tmp"
    fi
    printf '127.0.1.1 %s\n' "$name" >>"$tmp"
    chmod 0644 "$tmp"
    mv -fT -- "$tmp" /etc/hosts
fi
if ! saved_current; then
    new_temp
    printf '%s\n' "$name" >"$tmp"
    chmod 0644 "$tmp"
    mv -fT -- "$tmp" /etc/hostname
fi
trap - 0
IFS= read -r live </proc/sys/kernel/hostname
[ "$live" = "$name" ] || hostname "$name"
`

// SyncGuestMachineIdentity provisions an execution through its scoped Guest Agent.
// An empty display name requests account provisioning alone.
func SyncGuestMachineIdentity(ctx context.Context, guest rt.NativeGuestControl, ref rt.ExecutionRef, machineName string) error {
	hostname := ""
	if machineName != "" {
		hostname = SanitizeGuestHostname(machineName)
	}
	result, err := guest.GuestExec(ctx, ref, rt.ExecRequest{
		Command:        []string{"/bin/sh", "-ec", systemdebian.RetireLegacyLogin + setGuestHostname, "sandbox-guest-identity", hostname},
		TimeoutSeconds: 5,
	})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("guest identity setup exited with status %d", result.ExitCode)
	}
	return nil
}

// A slow guest write can overlap a second rename. Read the committed name
// again before recording which hostname this execution has actually applied.
func (e *Engine) reconcileGuestHostname(ctx context.Context, guest rt.NativeGuestControl, b registry.Binding, ref rt.ExecutionRef, name string) string {
	for ctx.Err() == nil {
		if err := SyncGuestMachineIdentity(ctx, guest, ref, name); err != nil {
			return ""
		}
		// An automatic restore probes ref before committing its transition
		// from b. Fence against the binding state we actually read.
		current, err := e.DB.GetMachine(ctx, b.MachineID)
		if err != nil || current.DeletedAt != nil || current.CurrentBinding == nil || current.CurrentBinding.ID != b.ID ||
			current.CurrentBinding.ExecutionRef() != b.ExecutionRef() || current.CurrentBinding.PowerState != b.PowerState {
			return ""
		}
		applied := SanitizeGuestHostname(name)
		if applied == SanitizeGuestHostname(current.Name) {
			return applied
		}
		name = current.Name
	}
	return ""
}

// ObserveRenamedGuest schedules the same scoped background observation as a
// newly published execution, once the rename transaction has committed.
func (j *Job) ObserveRenamedGuest(ctx context.Context) {
	b := j.Binding
	// The scheduler's publication callback uses the engine's lifetime. The
	// configure step's own context is canceled as soon as it returns.
	p, _ := ctx.Value(operationWaitKey{}).(*pendingOperation)
	if p != nil && p.publish != nil && b.PowerState == registry.PowerRunning && !bindingRuntime(b).Legacy() {
		p.publish(b.MachineID, b.ExecutionRef())
	}
}
