package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

func validResourceID(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00\r\n")
}

// name: explicitly addresses a display name that looks like a generated ID.
var safeMachineID = regexp.MustCompile(`^m_[A-Za-z0-9_-]+$`)

type machineNameNotFound string

func (name machineNameNotFound) Error() string {
	return fmt.Sprintf("machine name %q was not found", string(name))
}

type inventoryMachine struct {
	ID           string          `json:"machine_id"`
	Name         string          `json:"name"`
	BootMode     string          `json:"boot_mode"`
	Capabilities sshCapabilities `json:"capabilities"`
}

func (c *client) machineInventory(ctx context.Context, ref string) iter.Seq2[inventoryMachine, error] {
	return func(yield func(inventoryMachine, error) bool) {
		seen := map[string]bool{}
		for cursor := ""; ; {
			var page resourcePage[inventoryMachine]
			query := url.Values{"cursor": {cursor}, "limit": {"100"}}
			if ref != "" {
				query.Set("view", "identity")
				query.Set("ref", ref)
			}
			if err := c.get(ctx, "machines?"+query.Encode(), &page); err != nil {
				yield(inventoryMachine{}, err)
				return
			}
			for _, item := range page.Items {
				if !yield(item, nil) {
					return
				}
			}
			if page.Next == "" {
				return
			}
			if seen[page.Next] {
				yield(inventoryMachine{}, errors.New("platform repeated a machine inventory cursor"))
				return
			}
			cursor = page.Next
			seen[cursor] = true
		}
	}
}

func (c *client) machineID(ctx context.Context, ref string) (string, error) {
	return c.resolveMachineID(ctx, ref, false)
}

func (c *client) resolveMachineID(ctx context.Context, ref string, specGuard bool) (string, error) {
	name, named := strings.CutPrefix(ref, "name:")
	if !named && safeMachineID.MatchString(ref) {
		return ref, nil
	}
	if specGuard || c.key != "" || c.epoch != "" || c.revision != 0 || c.generation != 0 {
		// Preserve opaque IDs used by existing clients. A guarded operation may
		// address only its original ID, even if a name is later reassigned.
		if !named && validResourceID(ref) {
			var m machine
			err := c.get(ctx, res("machines", ref)+"?view=identity", &m)
			if err == nil && m.ID == ref {
				return ref, nil
			}
			var api *apiError
			if err != nil && !(errors.As(err, &api) && api.Status == http.StatusNotFound) {
				return "", err
			}
		}
		return "", errors.New("use the original machine ID when supplying mutation or revision guards")
	}
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("missing or invalid machine display name")
	}
	var match, originalID string
	for item, err := range c.machineInventory(ctx, name) {
		if err != nil {
			return "", err
		}
		if !named && item.ID == ref && validResourceID(ref) {
			originalID = ref
		}
		if item.Name != name {
			continue
		}
		if !validResourceID(item.ID) {
			return "", errors.New("platform returned an invalid machine ID")
		}
		if match != "" && match != item.ID {
			return "", fmt.Errorf("machine name %q is ambiguous (matches %q and %q); use a machine ID", name, match, item.ID)
		}
		match = item.ID
	}

	if match == "" && originalID != "" {
		return originalID, nil
	}
	if match == "" {
		return "", machineNameNotFound(name)
	}
	return match, nil
}

func (c *client) machinePath(ctx context.Context, ref, suffix string) (string, error) {
	id, err := c.machineID(ctx, ref)
	if err != nil {
		return "", err
	}
	return res("machines", id) + suffix, nil
}

func (c *client) showMachine(cmd *cobra.Command, ref, suffix string) error {
	path, err := c.machinePath(cmd.Context(), ref, suffix)
	if err != nil {
		return err
	}
	return c.show(cmd, path)
}
