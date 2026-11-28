package execbridge

import (
	"errors"
	"testing"
)

func TestManagedSSHEnvironmentConfigPreservesOpenSSHValues(t *testing.T) {
	config, err := sshEnvironmentConfig(map[string]string{
		"Z_LAST":  "spaces # and \"quotes\" and \\slashes",
		"A_EMPTY": "",
	})
	want := "SetEnv \"A_EMPTY=\"\nSetEnv \"Z_LAST=spaces # and \\\"quotes\\\" and \\\\slashes\"\n"
	if err != nil || config != want {
		t.Fatal("OpenSSH configuration did not preserve the supplied value")
	}
	if _, err := sshEnvironmentConfig(map[string]string{"SSH_VALUE": "multi\nline"}); !errors.Is(err, ErrSSHEnvironment) {
		t.Fatal("unrepresentable SSH value was not rejected")
	}
}
