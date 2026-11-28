package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

const installedAutomationDependencies = "/opt/sandbox-automation/node_modules/@sandbox-platform/"

func (c *client) automationInit() *cobra.Command {
	var automationPackage, clientPackage string
	cmd := sub("init [DIRECTORY]", "Create a typed automation project", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		directory := "."
		if len(args) == 1 {
			directory = args[0]
		}
		name, err := filepath.Abs(directory)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(name, 0o755); err != nil {
			return err
		}
		manifest := map[string]any{"private": true, "type": "module",
			"scripts": map[string]string{"check": "tsc --noEmit"},
			"devDependencies": map[string]string{
				"@sandbox-platform/automation": automationPackage,
				"@sandbox-platform/client":     clientPackage,
				"@types/node":                  "22.15.3",
				"typescript":                   "5.7.3",
			}}
		encoded, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return err
		}
		created, retained := []string{}, []string{}
		for _, entry := range []struct{ name, data string }{
			{"package.json", string(encoded) + "\n"}, {"tsconfig.json", automationTSConfig}, {"heartbeat.run.ts", automationExample},
		} {
			target := filepath.Join(name, entry.name)
			file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if os.IsExist(err) {
				retained = append(retained, target)
				continue
			}
			if err != nil {
				return err
			}
			_, writeErr := file.WriteString(entry.data)
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				_ = os.Remove(target)
				if writeErr != nil {
					return writeErr
				}
				return closeErr
			}
			created = append(created, target)
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]any{"directory": name, "created": created, "retained": retained})
		}
		for _, files := range []struct {
			verb  string
			paths []string
		}{{"Created", created}, {"Kept", retained}} {
			if len(files.paths) > 0 {
				fmt.Fprintln(cmd.OutOrStdout(), files.verb, strings.Join(files.paths, ", "))
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Run npm install and npm run check in", name)
		return nil
	})
	cmd.Flags().StringVar(&automationPackage, "automation-package", "file:"+installedAutomationDependencies+"automation",
		"Automation package directory, tarball, or installed package spec")
	cmd.Flags().StringVar(&clientPackage, "client-package", "file:"+installedAutomationDependencies+"client",
		"Platform Client package directory, tarball, or installed package spec")
	return cmd
}

const automationTSConfig = `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "NodeNext",
    "moduleResolution": "NodeNext",
    "strict": true,
    "noEmit": true,
    "allowImportingTsExtensions": true,
    "verbatimModuleSyntax": true,
    "types": ["node"]
  },
  "include": ["**/*.ts"]
}
`

const automationExample = `import { every, object } from "@sandbox-platform/automation"

const state = object<{ count?: number }>("heartbeat")
every("15m", ({ scheduled_at }) => {
  state.count = (state.count ?? 0) + 1
  console.log("Heartbeat", state.count, scheduled_at)
})
`
