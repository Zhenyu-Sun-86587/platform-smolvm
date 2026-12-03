package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type completionResource struct {
	path, idField string
}

var completionResources = map[string]completionResource{
	"MACHINE":   {"machines", "machine_id"},
	"OPERATION": {"operations", "operation_id"},
	"VOLUME":    {"volumes", "volume_id"},
	"WORKER":    {"workers", "worker_id"},
	"TEMPLATE":  {"templates", "template_id"},
	"NETWORK":   {"networks", "network_id"},
}

type completionItem struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type completionCache struct {
	Scope string           `json:"scope"`
	At    time.Time        `json:"at"`
	Items []completionItem `json:"items"`
}

func (c *client) registerClientCompletion(root *cobra.Command) {
	// Cobra lists primary command names automatically, but omits their aliases.
	for _, cmd := range root.Commands() {
		if cmd.IsAvailableCommand() {
			root.ValidArgs = append(root.ValidArgs, cmd.Aliases...)
		}
	}
	_ = root.RegisterFlagCompletionFunc("profile", func(_ *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
		names := make([]string, 0)
		dir, err := c.localDirectory()
		if err == nil {
			entries, _ := os.ReadDir(filepath.Join(dir, "profiles"))
			for _, entry := range entries {
				name := entry.Name()
				if entry.IsDir() && profileNamePattern.MatchString(name) && strings.HasPrefix(name, prefix) {
					if info, err := os.Lstat(filepath.Join(dir, "profiles", name, "profile.json")); err == nil && info.Mode().IsRegular() {
						names = append(names, name)
					}
				}
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	})
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		use := strings.Fields(cmd.Use)
		if len(use) > 1 && cmd.ValidArgsFunction == nil && len(cmd.ValidArgs) == 0 {
			target := strings.Trim(use[1], "[]")
			if resource, ok := completionResources[target]; ok {
				cmd.ValidArgsFunction = func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
					if len(args) != 0 {
						return nil, cobra.ShellCompDirectiveDefault
					}
					return c.completeClientResource(cmd, resource, prefix), cobra.ShellCompDirectiveNoFileComp
				}
			}
		}
		for _, child := range cmd.Commands() {
			if !child.Hidden {
				visit(child)
			}
		}
	}
	visit(root)
}

func (c *client) completeClientResource(cmd *cobra.Command, resource completionResource, prefix string) []string {
	api := &client{
		origin: c.origin, caFile: c.caFile, certSHA256: c.certSHA256, token: c.token, profileName: c.profileName, configDir: c.configDir,
		useProfiles: c.useProfiles, explicitOrigin: c.explicitOrigin || cmd.Flags().Changed("url"),
		explicitProfile: c.explicitProfile || cmd.Flags().Changed("profile"),
	}
	if err := api.setup(); err != nil {
		return nil
	}
	defer api.http.CloseIdleConnections()
	key := sha256.Sum256([]byte(api.origin + "\x00" + api.certSHA256 + "\x00" + api.token))
	scope := fmt.Sprintf("%x", key[:])
	var cache completionCache
	var cachePath string
	if dir, err := c.profileDirectory(); err == nil {
		info, err := os.Lstat(dir)
		if err == nil && info.IsDir() && ownsSSHConfig(info) && info.Mode().Perm()&0o077 == 0 {
			cachePath = filepath.Join(dir, "completion-"+resource.path+".json")
			if raw, err := readPrivate(cachePath, 128<<10); err == nil {
				_ = json.Unmarshal(raw, &cache)
			}
		}
	}
	cacheAge := time.Since(cache.At)
	if cache.Scope != scope || cacheAge < 0 || cacheAge > 15*time.Minute {
		cache = completionCache{}
	}
	if cache.At.IsZero() || cacheAge > 15*time.Second {
		ctx, cancel := context.WithTimeout(cmd.Context(), 350*time.Millisecond)
		var page struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		err := api.get(ctx, resource.path+"?limit=100", &page)
		cancel()
		var rejection *apiError
		if errors.As(err, &rejection) && (rejection.Status == http.StatusUnauthorized || rejection.Status == http.StatusForbidden) {
			return nil
		}
		if err == nil {
			cache = completionCache{Scope: scope, At: time.Now()}
			for _, row := range page.Items {
				var item completionItem
				_ = json.Unmarshal(row[resource.idField], &item.ID)
				_ = json.Unmarshal(row["name"], &item.Name)
				if resource.path == "snapshots" {
					var version struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(row["snapshot_version"], &version)
					item.Name = version.Name
				}
				if validResourceID(item.ID) && !strings.ContainsAny(item.ID, " \t") {
					cache.Items = append(cache.Items, item)
				}
			}
			if raw, err := json.Marshal(cache); err == nil && cachePath != "" && len(raw) <= 128<<10 {
				_ = writePrivate(cachePath, raw)
			}
		}
	}
	results := make([]string, 0, len(cache.Items))
	for _, item := range cache.Items {
		if (resource.path == "snapshots" || resource.path == "machines") && item.Name != "" {
			selector := item.Name
			if (resource.path == "snapshots" && strings.HasPrefix(selector, "snap_")) ||
				(resource.path == "machines" && (safeMachineID.MatchString(selector) || strings.HasPrefix(selector, "name:"))) {
				selector = "name:" + selector
			}
			if validResourceID(selector) && !strings.ContainsAny(selector, " \t") && strings.HasPrefix(selector, prefix) {
				results = append(results, selector)
			}
		}
		if !strings.HasPrefix(item.ID, prefix) {
			continue
		}
		name := strings.Join(strings.Fields(item.Name), " ")
		if name == "" || name == item.ID {
			results = append(results, item.ID)
		} else {
			results = append(results, item.ID+"\t"+name)
		}
	}
	sort.Strings(results)
	return slices.Compact(results)
}

var snapshotCompletion = completionResource{"snapshots", "snapshot_id"}

func (c *client) registerSnapshotFlagCompletion(cmd *cobra.Command) {
	_ = cmd.RegisterFlagCompletionFunc("from-snapshot", func(cmd *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
		return c.completeClientResource(cmd, snapshotCompletion, prefix), cobra.ShellCompDirectiveNoFileComp
	})
}
