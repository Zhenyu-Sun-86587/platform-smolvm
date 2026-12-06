package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"

	"sandbox-platform/internal/gateway"
)

const tunnelProtocol = "sandbox.tunnel.v1"

var safeSSHUser = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type sshMachineDetails struct {
	Name                  string `json:"name"`
	PowerState            string `json:"power_state"`
	GuestManagementStatus string `json:"guest_management_status"`
	Health                struct {
		GuestManagement string `json:"guest_management"`
	} `json:"health"`
	ID           string          `json:"machine_id"`
	Capabilities sshCapabilities `json:"capabilities"`
	Binding      struct {
		Identity struct {
			Ready bool   `json:"ssh_ready"`
			Key   string `json:"ssh_host_key"`
		} `json:"guest_management_evidence"`
		ManagedPin *struct {
			Key string `json:"host_key"`
		} `json:"managed_ssh_pin"`
	} `json:"binding"`
}

func (c *client) readSSHMachine(ctx context.Context, id string) (sshMachineDetails, error) {
	return c.readSSHMachineView(ctx, id, "?view=ssh")
}

func (c *client) readSSHMachineView(ctx context.Context, id, view string) (sshMachineDetails, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var details sshMachineDetails
	if !safeMachineID.MatchString(id) {
		return details, errors.New("invalid machine ID")
	}
	if err := c.get(ctx, res("machines", id)+view, &details); err != nil {
		return details, err
	}
	if details.ID != id {
		return details, errors.New("platform returned a different machine ID")
	}
	return details, nil
}

func parseSSHHostKey(raw string) (ssh.PublicKey, error) {
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(raw))
	if err != nil || len(options) != 0 || len(rest) != 0 {
		return nil, errors.New("platform returned an invalid Guest SSH host key")
	}
	return key, nil
}

func (c *client) portForward() *cobra.Command {
	var port int
	cmd := sub("port-forward SERVICE", "Forward a local loopback port to an authorized Guest service", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if port < 0 || port > 65535 {
			return errors.New("invalid local port")
		}
		if err := c.setup(); err != nil {
			return err
		}
		listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return err
		}
		defer listener.Close()
		stop := context.AfterFunc(cmd.Context(), func() { _ = listener.Close() })
		defer stop()
		fmt.Fprintf(cmd.ErrOrStderr(), "Forwarding %s to service %s\n", listener.Addr(), args[0])
		slots := make(chan struct{}, 64)
		for {
			conn, err := listener.Accept()
			if err != nil {
				if cmd.Context().Err() != nil {
					return nil
				}
				return err
			}
			select {
			case slots <- struct{}{}:
			default:
				conn.Close()
				continue
			}
			go func(cn *net.TCPConn) {
				defer cn.Close()
				defer func() { <-slots }()
				if err := c.tunnel(cmd.Context(), res("services", args[0])+"/tunnel", cn, cn, cn.CloseWrite); err != nil && cmd.Context().Err() == nil {
					fmt.Fprintln(cmd.ErrOrStderr(), err)
				}
			}(conn.(*net.TCPConn))
		}
	})
	cmd.Flags().IntVar(&port, "local-port", 8080, "Local TCP port (0 requests an available port)")
	return cmd
}

func (c *client) tunnel(ctx context.Context, path string, source io.Reader, sink io.Writer, closeWrite func() error) error {
	return c.tunnelWithDialBudget(ctx, path, nil, source, sink, closeWrite, 15*time.Second)
}

func (c *client) dialStream(ctx context.Context, path, protocol string, extraHeaders http.Header, dialBudget time.Duration) (*websocket.Conn, error) {
	endpoint, err := c.endpoint(path)
	if err != nil {
		return nil, err
	}
	if endpoint.Scheme == "https" {
		endpoint.Scheme = "wss"
	} else {
		endpoint.Scheme = "ws"
	}
	headers := extraHeaders.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Authorization", "Bearer "+c.token)
	if c.organization != "" {
		headers.Set("X-Sandbox-Organization", c.organization)
	}
	connect, cancelConnect := context.WithTimeout(ctx, dialBudget)
	ws, response, err := websocket.Dial(connect, endpoint.String(), &websocket.DialOptions{
		HTTPClient: c.http, HTTPHeader: headers, Subprotocols: []string{protocol}, CompressionMode: websocket.CompressionDisabled,
	})
	cancelConnect()
	if err != nil {
		if response != nil && response.Body != nil {
			defer response.Body.Close()
			if response.StatusCode >= 400 {
				return nil, readAPIError(response)
			}
		}
		return nil, err
	}
	if ws.Subprotocol() != protocol {
		ws.CloseNow()
		return nil, errors.New("server did not negotiate " + protocol)
	}
	return ws, nil
}

func (c *client) tunnelWithDialBudget(ctx context.Context, path string, extraHeaders http.Header, source io.Reader, sink io.Writer, closeWrite func() error, dialBudget time.Duration) error {
	ws, err := c.dialStream(ctx, path, tunnelProtocol, extraHeaders, dialBudget)
	if err != nil {
		return err
	}
	return gateway.TunnelStream(ctx, ws, nil, true, gateway.ReaderSource(source), sink, closeWrite)
}
