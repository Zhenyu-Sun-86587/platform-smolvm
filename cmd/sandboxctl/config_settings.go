package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

const (
	configAPIURL     = "api.url"
	configSSHSync    = "daemon.ssh-sync"
	configDeviceName = "device.name"
)

func (c *client) applyConfiguredOrigin() error {
	if c.explicitOrigin {
		return nil
	}
	settings, err := c.readDaemonSettings()
	if err == nil {
		c.origin = cmp.Or(settings.APIURL, c.origin)
	}
	return err
}

func (c *client) localConfigValues() (map[string]any, error) {
	settings, err := c.readDaemonSettings()
	if err != nil {
		return nil, err
	}
	profile, err := c.readProfile()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	origin := cmp.Or(settings.APIURL, c.origin)
	if c.explicitOrigin {
		origin = c.origin
	} else if c.token == "" && profile.Origin != "" {
		origin = profile.Origin
	}
	base, err := platformOrigin(origin)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		configAPIURL:     base.String(),
		configSSHSync:    settings.SSHSync,
		configDeviceName: cmp.Or(settings.DeviceName, deviceLabel()),
	}, nil
}

func (c *client) addConfigSettings(group *cobra.Command) {
	group.AddCommand(
		sub("list", "List the selected profile's local settings", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			values, err := c.localConfigValues()
			if err != nil {
				return err
			}
			if c.jsonOutput {
				return c.print(cmd, values)
			}
			w := columns(cmd.OutOrStdout())
			for _, key := range []string{configAPIURL, configSSHSync, configDeviceName} {
				fmt.Fprintf(w, "%s\t%v\n", key, values[key])
			}
			return w.Flush()
		}),
		sub("get KEY", "Read one local setting", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			values, err := c.localConfigValues()
			if err != nil {
				return err
			}
			value, found := values[args[0]]
			if !found {
				return fmt.Errorf("unknown setting %q; run sandboxctl config list", args[0])
			}
			if c.jsonOutput {
				return c.print(cmd, value)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), value)
			return err
		}),
		sub("set KEY VALUE", "Save one local setting", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			key, value := args[0], args[1]
			return c.editDaemonSettings(cmd.Context(), func(settings *daemonSettings) error {
				switch key {
				case configAPIURL:
					base, err := platformOrigin(value)
					if err != nil {
						return err
					}
					profile, err := c.readProfile()
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					if profile.Origin != "" && profile.Origin != base.String() {
						return errors.New("this profile is bound to a different origin; choose a new profile name")
					}
					settings.APIURL = base.String()
				case configSSHSync:
					if value != "true" && value != "false" {
						return fmt.Errorf("%s takes true or false", key)
					}
					settings.SSHSync = value == "true"
				case configDeviceName:
					value = strings.TrimSpace(value)
					if value == "" || len(value) > 120 || strings.ContainsFunc(value, unicode.IsControl) {
						return errors.New("device name must be 1–120 bytes without control characters")
					}
					settings.DeviceName = value
				default:
					return fmt.Errorf("unknown setting %q; run sandboxctl config list", key)
				}
				return nil
			})
		}),
	)
}
