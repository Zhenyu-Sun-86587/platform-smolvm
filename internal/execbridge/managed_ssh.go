package execbridge

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	rt "sandbox-platform/internal/runtime"
)

const managedSSHChunkSize = 64 << 10
const managedSSHReapWait = 2 * time.Second
const managedSSHHostKeyPath = "/run/sandbox-ssh-inetd/host_ed25519_key"

// Read the private host key before consuming any SSH transport bytes.
const managedSSHLauncher = `set -eu
mask=$(umask)
umask 077
dir=/run/sandbox-ssh-inetd
mkdir -p "$dir"
install -d -m 0755 -o root -g root /run/sshd
key=$(mktemp "$dir/.host-key.XXXXXX")
trap 'rm -f -- "$key"' EXIT
head -c "$1" >"$key"
test "$(wc -c <"$key")" -eq "$1"
mv -T -- "$key" "$dir/host_ed25519_key"
shift
file=$(mktemp "$dir/.config.XXXXXX")
trap 'rm -f -- "$file"' EXIT
printf '%s' "$SANDBOX_GUEST_SSH_CONFIG" >"$file"
unset SANDBOX_GUEST_SSH_CONFIG
exec 3<"$file"
rm -f -- "$file"
trap - EXIT
umask "$mask"
printf '\001'
"$@" -f "/proc/$$/fd/3"
exit $?`

// OpenManagedSSHD runs one inetd-mode OpenSSH process on an already scoped
// System Agent connection. The context limits startup. The caller closes the
// returned stream when the authorized tunnel ends.
func OpenManagedSSHD(ctx context.Context, socket net.Conn, publicKey ssh.PublicKey, hostKey []byte, environment map[string]string) (_ *SSHDStream, err error) {
	defer func() {
		if err != nil {
			socket.Close()
		}
	}()
	if publicKey == nil || publicKey.Type() != ssh.KeyAlgoED25519 || len(hostKey) == 0 || len(hostKey) > 4096 {
		return nil, rt.ErrInvalid
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	// Both parts of the key are fixed-format tokens. No shell, client
	// comment, authorization file, or user-controlled option is involved.
	keyCommand := "AuthorizedKeysCommand=/bin/echo restrict,pty,port-forwarding ssh-ed25519 " +
		base64.StdEncoding.EncodeToString(publicKey.Marshal())
	command := []string{
		"/usr/sbin/sshd", "-i", "-e", "-h", managedSSHHostKeyPath,
		"-o", "AllowUsers=root",
		"-o", "PermitRootLogin=prohibit-password",
		"-o", "AuthenticationMethods=publickey",
		"-o", "PasswordAuthentication=no",
		"-o", "KbdInteractiveAuthentication=no",
		"-o", "AuthorizedKeysFile=none",
		"-o", "AuthorizedKeysCommandUser=root",
		"-o", keyCommand,
		"-o", "LoginGraceTime=30",
		"-o", "UsePAM=yes",
		"-o", "PermitTTY=yes",
		"-o", "AllowTcpForwarding=yes",
		"-o", "AllowAgentForwarding=no",
		"-o", "X11Forwarding=no",
		"-o", "PermitUserRC=no",
		"-o", "Subsystem=sftp internal-sftp",
	}
	config, err := sshEnvironmentConfig(environment)
	if err != nil {
		return nil, err
	}
	if len(config) > 120<<10 {
		return nil, ErrSSHEnvironment
	}
	if err := startGuestCommand(ctx, socket, rt.ExecSessionRequest{
		ID: hex.EncodeToString(random[:]), ExecRequest: rt.ExecRequest{
			Command: append([]string{"/bin/sh", "-c", managedSSHLauncher, "sandbox-ssh-inetd", strconv.Itoa(len(hostKey))}, command...),
			Env:     map[string]string{"SANDBOX_GUEST_SSH_CONFIG": config}, Cwd: "/",
		}, Interactive: true,
	}); err != nil {
		return nil, err
	}
	stream := &SSHDStream{GuestSession: &GuestSession{socket: socket}}
	err = guestHandshake(ctx, socket, func() error {
		if err := guestStdin(socket, hostKey); err != nil {
			return err
		}
		for {
			frame, err := readGuestFrame(socket)
			if err != nil {
				return err
			}
			if frame.Status == "stderr" {
				continue
			}
			if frame.Status != "stdout" || len(frame.Data) == 0 || frame.Data[0] != 1 {
				return errors.New("managed sshd did not confirm its host identity")
			}
			stream.pending = frame.Data[1:]
			return nil
		}
	})
	return stream, err
}

// SSHDStream carries binary SSH; diagnostics stay on the Agent stderr channel.
type SSHDStream struct {
	*GuestSession
	readMu  sync.Mutex
	pending []byte
	exited  bool
}

func (s *SSHDStream) Send(output func([]byte) error) error {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if len(s.pending) > 0 {
		if err := output(s.pending); err != nil {
			return err
		}
	}
	code, _, err := s.Relay(func(stream string, data []byte, _ *string) error {
		if stream == "stdout" {
			return output(data)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.exited = true
	if *code != 0 {
		return fmt.Errorf("managed sshd exited with status %d", *code)
	}
	return nil
}

func (s *SSHDStream) Write(data []byte) (int, error) {
	total := len(data)
	for len(data) > 0 {
		size := min(len(data), managedSSHChunkSize)
		if err := guestStdin(s.socket, data[:size]); err != nil {
			return total - len(data), err
		}
		data = data[size:]
	}
	return total, nil
}

func (s *SSHDStream) CloseWrite() error { return guestStdin(s.socket, []byte{}) }

func (s *SSHDStream) Close() {
	defer s.socket.Close()
	if conn, ok := s.socket.(interface{ CloseWrite() error }); ok && conn.CloseWrite() == nil {
		timer := time.AfterFunc(managedSSHReapWait, func() { s.socket.Close() })
		defer timer.Stop()
		s.readMu.Lock()
		defer s.readMu.Unlock()
		if !s.exited {
			// The Agent reaps its owned child before sending the exit receipt.
			_, _, _ = s.Relay(func(string, []byte, *string) error { return nil })
		}
	}
}
