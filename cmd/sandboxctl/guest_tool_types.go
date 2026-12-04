package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"

	"github.com/spf13/cobra"
)

var guestToolkitModuleName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func (c *client) guestToolTypes() *cobra.Command {
	return sub("types [DIRECTORY]", "Refresh a shared TypeScript package for authorized apps", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		directory, err := os.UserHomeDir()
		if len(args) == 1 {
			directory, err = filepath.Abs(args[0])
		}
		if err != nil {
			return err
		}
		toolkits, err := c.guestToolkits(cmd.Context())
		if err != nil {
			return err
		}
		sources := make(map[string][]byte, len(toolkits))
		for _, toolkit := range toolkits {
			if !guestToolkitModuleName.MatchString(toolkit) {
				return fmt.Errorf("invalid toolkit module name %q", toolkit)
			}
			params := url.Values{"toolkit": {toolkit}, "format": {"automation-typescript"}}
			response, err := c.request(cmd.Context(), http.MethodGet, guestToolsAPI+"/catalogue?"+params.Encode(), nil, nil)
			if err != nil {
				return err
			}
			source, err := io.ReadAll(io.LimitReader(response.Body, 8<<20+1))
			response.Body.Close()
			if err != nil {
				return err
			}
			if len(source) > 8<<20 {
				return fmt.Errorf("type definitions for %s exceed 8 MiB", toolkit)
			}
			sources[toolkit] = source
		}
		packages := filepath.Join(directory, "node_modules", "@sandbox-platform")
		if err := publishGuestToolkitTypes(packages, sources); err != nil {
			return err
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]any{"toolkits": toolkits, "directory": packages})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Refreshed %d app modules in %s\n", len(toolkits), filepath.Join(packages, "tools"))
		return nil
	})
}

func publishGuestToolkitTypes(packages string, sources map[string][]byte) error {
	tools := filepath.Join(packages, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		return err
	}
	for _, packageName := range []string{"automation", "client"} {
		source := filepath.Join(installedAutomationDependencies, packageName)
		if err := os.Symlink(source, filepath.Join(packages, packageName)); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	exports := make(map[string]string, len(sources))
	for toolkit, source := range sources {
		name := toolkit + ".ts"
		if err := replaceGuestToolkitFile(tools, name, source); err != nil {
			return err
		}
		exports["./"+toolkit] = "./" + name
	}
	manifest, err := json.MarshalIndent(map[string]any{
		"name": "@sandbox-platform/tools", "private": true, "type": "module", "exports": exports,
	}, "", "  ")
	if err != nil {
		return err
	}
	return replaceGuestToolkitFile(tools, "package.json", append(manifest, '\n'))
}

func replaceGuestToolkitFile(directory, name string, data []byte) error {
	file, err := os.CreateTemp(directory, ".toolkit-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(directory, name))
}
