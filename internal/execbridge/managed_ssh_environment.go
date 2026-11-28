package execbridge

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var ErrSSHEnvironment = errors.New("environment value cannot be delivered to OpenSSH")
var sshEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var sshEnvQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// OpenSSH expands SetEnv in each session, including SFTP. The short-lived
// anonymous configuration is passed to the daemon by file descriptor so the
// value appears in neither its arguments nor a named Guest file.
const sshEnvironmentLauncher = `
umask 077
file=$(/usr/bin/mktemp /run/sandbox-ssh-env.XXXXXXXX) || exit 1
trap '/bin/rm -f -- "$file"' EXIT
printf '%s' "$SANDBOX_GUEST_SSH_CONFIG" >"$file" || exit 1
unset SANDBOX_GUEST_SSH_CONFIG
exec 3<"$file" || exit 1
/bin/rm -f -- "$file" || exit 1
trap - EXIT
"$@" -f "/proc/$$/fd/3"
status=$?
exit "$status"
`

func sshEnvironmentConfig(values map[string]string) (string, error) {
	var keys []string
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		return "", nil
	}
	// OpenSSH takes the first SetEnv directive. Put all pairs in that list.
	var config strings.Builder
	config.WriteString("SetEnv")
	for _, key := range keys {
		value := values[key]
		if !sshEnvName.MatchString(key) || strings.ContainsAny(value, "\x00\r\n") {
			return "", fmt.Errorf("%w: %s", ErrSSHEnvironment, key)
		}
		config.WriteString(` "` + key + "=" + sshEnvQuote.Replace(value) + `"`)
	}
	config.WriteByte('\n')
	return config.String(), nil
}
