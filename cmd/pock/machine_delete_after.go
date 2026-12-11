package main

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/machinespec"
)

const deleteAfterHelp = "Delete after a duration (30m, 2h, 7d), at the next UTC cron match, or off"

func parseDeleteAfter(value string) (machinespec.DeleteAfter, error) {
	value = strings.TrimSpace(value)
	rule := machinespec.DeleteAfter{}
	switch {
	case value == "off":
		rule.Seconds = new(int64)
	case strings.ContainsAny(value, " 	") || strings.HasPrefix(value, "@"):
		rule.Cron = value
		if alias, ok := map[string]string{
			"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@weekly": "0 0 * * 0",
			"@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *",
		}[value]; ok {
			rule.Cron = alias
		}
	default:
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			if days, ok := strings.CutSuffix(value, "d"); ok {
				days, parseErr := strconv.ParseInt(days, 10, 32)
				if parseErr != nil || days < 0 || days > 36525 {
					return rule, errors.New("delete-after requires a duration, UTC cron, or off")
				}
				seconds = days * 86400
			} else {
				duration, parseErr := time.ParseDuration(value)
				if parseErr != nil || duration < 0 || duration%time.Second != 0 {
					return rule, errors.New("delete-after requires a duration in whole seconds, UTC cron, or off")
				}
				seconds = int64(duration / time.Second)
			}
		}
		rule.Seconds = &seconds
	}
	_, err := rule.Deadline(time.Now())
	return rule, err
}

func (c *client) machineDeleteAfter() *cobra.Command {
	return sub("delete-after MACHINE RULE", "Set or clear a machine's deletion timer", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		rule, err := parseDeleteAfter(args[1])
		if err != nil {
			return err
		}
		id, err := c.resolveMachineID(cmd.Context(), args[0], false)
		if err != nil {
			return err
		}
		path := res("machines", id) + "/spec"
		var current struct{ Revision int64 }
		if err := c.get(cmd.Context(), path, &current); err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPatch, path, map[string]any{
			"expected_revision": current.Revision, "patch": map[string]any{"delete_after": rule},
		}, 0)
	})
}
