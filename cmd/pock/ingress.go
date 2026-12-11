package main

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) ingressCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "ingress", Short: "Manage machine HTTPS, SSH, raw ports, and domains"}
	machinePath := func(cmd *cobra.Command, reference string) (string, error) {
		m, err := c.machine(cmd.Context(), reference)
		if err != nil {
			return "", err
		}
		return res("machines", m.ID) + "/ingress", nil
	}
	show := sub("show MACHINE", "Show ingress configuration and observed availability", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		path, err := machinePath(cmd, args[0])
		if err != nil {
			return err
		}
		return c.show(cmd, path)
	})
	var https, protocol, bot, ssh string
	settings := sub("settings MACHINE", "Change default HTTPS, SSH ingress, or browser checks", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		path, err := machinePath(cmd, args[0])
		if err != nil {
			return err
		}
		body := map[string]any{}
		if https == "auto" {
			body["https_mode"] = "auto"
		} else if https != "" {
			port, err := parseIngressPort(https)
			if err != nil {
				return err
			}
			body["https_mode"], body["https_port"] = "manual", port
		}
		if protocol != "" {
			if https == "" || https == "auto" || (protocol != "http" && protocol != "https") {
				return errors.New("--upstream requires a manual port and accepts http or https")
			}
			body["https_protocol"] = protocol
		}
		if ssh != "" {
			if ssh != "on" && ssh != "off" {
				return errors.New("--ssh accepts on or off")
			}
			body["ssh_enabled"] = ssh == "on"
		}
		if bot != "" {
			body["bot_protection"] = bot
		}
		if len(body) == 0 {
			return errors.New("supply a setting to change")
		}
		expected := c.revision
		if expected == 0 {
			var state struct {
				Settings struct {
					Revision int64 `json:"revision"`
				} `json:"settings"`
			}
			if err := c.get(cmd.Context(), path, &state); err != nil {
				return err
			}
			expected = state.Settings.Revision
		}
		return c.mutation(cmd, http.MethodPut, path+"/settings", body, expected)
	})
	settings.Flags().StringVar(&https, "https", "", "Default HTTPS target (auto or Guest port)")
	settings.Flags().StringVar(&protocol, "upstream", "", "Upstream HTTP protocol for a manual target")
	settings.Flags().StringVar(&ssh, "ssh", "", "SSH ingress (on or off)")
	settings.Flags().StringVar(&bot, "bot", "", "Default HTTPS browser check (on, sleep_only, or off)")
	cmd.AddCommand(show, settings)

	raw := &cobra.Command{Use: "raw", Short: "Publish raw TCP and UDP ports"}
	var protocols []string
	set := sub("set MACHINE GUEST_PORT", "Create or replace the protocols on a stable raw publication", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.changeRawIngress(cmd, args[0], args[1], http.MethodPut, protocols)
	})
	set.Flags().StringSliceVar(&protocols, "protocols", []string{"tcp"}, "Protocols to publish (tcp, udp, or tcp,udp)")
	remove := sub("remove MACHINE GUEST_PORT", "Remove a raw publication", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.changeRawIngress(cmd, args[0], args[1], http.MethodDelete, nil)
	})
	raw.AddCommand(set, remove)

	domain := &cobra.Command{Use: "domain", Short: "Plan and bind custom HTTPS domains"}
	domainPath := func(cmd *cobra.Command, args []string) (string, error) {
		path, err := machinePath(cmd, args[0])
		if err != nil {
			return "", err
		}
		return path + "/" + res("domains", args[1]), nil
	}
	planPath := func(path string, aliases bool) string {
		if aliases {
			return path + "/plan?proxy_subdomains=true"
		}
		return path + "/plan"
	}
	var planAliases, addAliases bool
	plan := sub("plan MACHINE HOST", "Print the DNS records and certificate issuance mode", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		path, err := domainPath(cmd, args)
		if err != nil {
			return err
		}
		return c.show(cmd, planPath(path, planAliases))
	})
	var confirm bool
	add := sub("add MACHINE HOST", "Confirm a custom domain and start DNS verification", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		path, err := domainPath(cmd, args)
		if err != nil {
			return err
		}
		if !confirm {
			if err := c.show(cmd, planPath(path, addAliases)); err != nil {
				return err
			}
			if c.jsonOutput {
				return nil
			}
			fmt.Fprint(cmd.ErrOrStderr(), "Confirm this domain binding [y/N] ")
			answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil || !strings.EqualFold(strings.TrimSpace(answer), "y") {
				return nil
			}
		}
		body := map[string]bool{"confirm": true}
		if cmd.Flags().Changed("proxy-subdomains") {
			body["proxy_subdomains"] = addAliases
		}
		return c.mutation(cmd, http.MethodPut, path, body, 0)
	})
	plan.Flags().BoolVar(&planAliases, "proxy-subdomains", false, "Plan a wildcard record for named HTTPS proxies")
	add.Flags().BoolVar(&addAliases, "proxy-subdomains", false, "Use a wildcard record for named HTTPS proxies")
	add.Flags().BoolVar(&confirm, "confirm", false, "Confirm the planned DNS records")
	drop := sub("remove MACHINE HOST", "Unbind an HTTPS domain", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		path, err := domainPath(cmd, args)
		if err != nil {
			return err
		}
		expected := c.revision
		if expected == 0 {
			var state struct {
				Domains []struct {
					Host     string `json:"host"`
					Revision int64  `json:"revision"`
				} `json:"domains"`
			}
			if err := c.get(cmd.Context(), strings.Split(path, "/domains/")[0], &state); err != nil {
				return err
			}
			for _, d := range state.Domains {
				if d.Host == strings.ToLower(strings.TrimSuffix(args[1], ".")) {
					expected = d.Revision
					break
				}
			}
			if expected == 0 {
				return errors.New("domain was not found on the machine")
			}
		}
		return c.mutation(cmd, http.MethodDelete, path, struct{}{}, expected)
	})
	domain.AddCommand(plan, add, drop)
	cmd.AddCommand(raw, domain)
	return cmd
}

func parseIngressPort(value string) (uint16, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("Guest port must be in the range 1–65535")
	}
	return uint16(port), nil
}

func (c *client) changeRawIngress(cmd *cobra.Command, reference, value, method string, protocols []string) error {
	port, err := parseIngressPort(value)
	if err != nil {
		return err
	}
	m, err := c.machine(cmd.Context(), reference)
	if err != nil {
		return err
	}
	path := res("machines", m.ID) + "/ingress"
	expected := c.revision
	if expected == 0 {
		var state struct {
			Ports []struct {
				GuestPort uint16 `json:"guest_port"`
				Revision  int64  `json:"revision"`
			} `json:"raw_ports"`
		}
		if err := c.get(cmd.Context(), path, &state); err != nil {
			return err
		}
		for _, item := range state.Ports {
			if item.GuestPort == port {
				expected = item.Revision
				break
			}
		}
	}
	if expected == 0 && method == http.MethodDelete {
		return errors.New("raw Guest port was not found on the machine")
	}
	body := map[string]any{}
	if method == http.MethodPut {
		body["protocols"] = protocols
	}
	return c.mutation(cmd, method, path+"/raw/"+strconv.Itoa(int(port)), body, expected)
}
