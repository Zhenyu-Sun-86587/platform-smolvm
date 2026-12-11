package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"sandbox-platform/internal/machinename"
)

func (c *client) promptMachineName(ctx context.Context, editor *lineEditor) (string, error) {
	suggestion := c.interactiveNameSuggestion(ctx)
	answer, err := editor.read("Name your machine [" + suggestion + "]: ")
	if errors.Is(err, io.EOF) {
		return "", errors.New("machine creation cancelled")
	}
	return cmp.Or(strings.TrimSpace(answer), suggestion), err
}

func (c *client) interactiveNameSuggestion(ctx context.Context) string {
	seed := sha256.Sum256([]byte(c.key))
	base := machineNamePair(seed, 0)
	// Only fetch a full inventory on a collision. Name suggestions are still
	// available when this credential cannot list machines.
	for m, err := range c.machineInventory(ctx, base) {
		if err != nil {
			return base
		}
		if m.Name != base {
			continue
		}
		items, err := listAll[shellWorkspace](ctx, c, "machines")
		if err != nil {
			return machineNamePair(seed, 1)
		}
		used := make(map[string]bool, len(items))
		for _, item := range items {
			used[item.Name] = true
		}
		for i := range machinename.Count {
			if name := machineNamePair(seed, i); !used[name] {
				return name
			}
		}
		for n := 2; ; n++ {
			if name := fmt.Sprintf("%s-%d", base, n); !used[name] {
				return name
			}
		}
	}
	return base
}

func promptConnect(editor *lineEditor, name string) (bool, error) {
	for {
		answer, err := editor.read("Connect to " + display(name) + " now? [Y/n] ")
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(editor.output)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
}

func (c *client) printInteractiveCreate(w io.Writer, result createResult) error {
	name := display(result.name)
	if _, plain := os.LookupEnv("NO_COLOR"); !plain && os.Getenv("TERM") != "dumb" {
		name = "\x1b[35m" + name + "\x1b[0m"
	}
	var block strings.Builder
	fmt.Fprintf(&block, "    name: %s\n      id: %s\n    size: %s\n  source: %s\n    boot: %dms\n\nConnect:\n",
		name, display(result.id), display(result.size), display(result.source), result.elapsed.Milliseconds())
	if alias := c.installedMachineAlias(result.name, result.id); alias != "" {
		fmt.Fprintf(&block, "  ssh      ssh %s\n", alias)
	}
	fmt.Fprintf(&block, "  cli      %s\n", connectCommand(result.name, result.id))
	if validResourceID(result.id) {
		fmt.Fprintf(&block, "  browser  %s/#/machines/%s\n", c.origin, url.PathEscape(result.id))
	}
	_, err := io.WriteString(w, block.String())
	return err
}
