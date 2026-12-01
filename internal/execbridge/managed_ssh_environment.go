package execbridge

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var ErrSSHEnvironment = errors.New("environment value cannot be delivered to OpenSSH")
var sshEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var sshEnvQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func sshEnvironmentConfig(values map[string]string) (string, error) {
	if len(values) == 0 {
		return "", nil
	}
	// OpenSSH takes the first SetEnv directive. Put all pairs in that list.
	var config strings.Builder
	config.WriteString("SetEnv")
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
		if !sshEnvName.MatchString(key) || strings.ContainsAny(value, "\x00\r\n") {
			return "", fmt.Errorf("%w: %s", ErrSSHEnvironment, key)
		}
		config.WriteString(` "` + key + "=" + sshEnvQuote.Replace(value) + `"`)
	}
	config.WriteByte('\n')
	return config.String(), nil
}
