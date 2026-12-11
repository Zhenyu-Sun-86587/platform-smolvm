package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	composioapi "sandbox-platform/internal/composio/api"

	"github.com/spf13/cobra"
)

func (c *client) automationCatalogue(mode string) *cobra.Command {
	var toolkit, connection string
	var typescript bool
	var cmd *cobra.Command
	switch mode {
	case "toolkit":
		cmd = sub("toolkit TOOLKIT CONNECTION", "Show tool and trigger schemas for an account", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			params := url.Values{"toolkit": {args[0]}, "connection": {args[1]}}
			if !typescript {
				return c.show(cmd, composioAPI+"/catalogue?"+params.Encode())
			}
			params.Set("format", "automation-typescript")
			resp, err := c.request(cmd.Context(), http.MethodGet, composioAPI+"/catalogue?"+params.Encode(), nil, nil)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			_, err = io.Copy(cmd.OutOrStdout(), resp.Body)
			return err
		})
		cmd.Flags().BoolVar(&typescript, "typescript", false, "Emit a typed automation module")
	case "list", "search":
		use, count, short := "list", 0, "List tools available to active toolkit accounts"
		if mode == "search" {
			use, count, short = "search QUERY", 1, "Find tools by toolkit, slug, or name"
		}
		cmd = sub(use, short, cobra.ExactArgs(count), func(cmd *cobra.Command, args []string) error {
			query := ""
			if len(args) == 1 {
				query = strings.ToLower(args[0])
			}
			return c.automationToolsList(cmd, toolkit, connection, query)
		})
		cmd.Flags().StringVar(&toolkit, "toolkit", "", "Filter to a specific toolkit")
		cmd.Flags().StringVar(&connection, "connection", "", "Select a connection, with --toolkit")
	}
	return cmd
}

type automationToolConnection struct {
	ID      string `json:"id"`
	Toolkit string `json:"toolkit"`
	Status  string `json:"status"`
}

type automationToolCatalogue struct {
	Tools []composioapi.ToolSchema `json:"tools"`
}

func (c *client) automationToolsList(cmd *cobra.Command, toolkit, connection, query string) error {
	if connection != "" && toolkit == "" {
		return errors.New("--connection also requires --toolkit")
	}
	var connections []automationToolConnection
	if connection != "" {
		connections = []automationToolConnection{{ID: connection, Toolkit: toolkit}}
	} else {
		var list struct {
			Items []automationToolConnection `json:"items"`
		}
		if err := c.get(cmd.Context(), composioAPI+"/connections", &list); err != nil {
			return err
		}
		connections = list.Items
		connections = slices.DeleteFunc(connections, func(item automationToolConnection) bool {
			return item.Status != "active" || (toolkit != "" && item.Toolkit != toolkit)
		})
	}
	items := []composioapi.ToolSchema{}
	seen := map[string]bool{}
	for _, account := range connections {
		if seen[account.Toolkit] {
			continue
		}
		seen[account.Toolkit] = true
		var catalogue automationToolCatalogue
		params := url.Values{"toolkit": {account.Toolkit}, "connection": {account.ID}}
		if err := c.get(cmd.Context(), composioAPI+"/catalogue?"+params.Encode(), &catalogue); err != nil {
			return err
		}
		for _, item := range catalogue.Tools {
			if strings.Contains(strings.ToLower(item.Toolkit+" "+item.Name+" "+item.Slug), query) {
				items = append(items, item)
			}
		}
	}
	if c.jsonOutput {
		return c.print(cmd, map[string]any{"items": items})
	}
	for _, item := range items {
		fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", item.Toolkit, item.Slug, item.Name)
	}
	return nil
}

func (c *client) automationTool(guest bool) *cobra.Command {
	use, positionCount := "tool TOOLKIT CONNECTION SLUG [--FIELD VALUE...]", 3
	if guest {
		use, positionCount = "tool TOOLKIT SLUG [--FIELD VALUE...]", 2
	}
	cmd := sub(use, "Inspect or invoke a tool using its generated schema flags", nil, func(cmd *cobra.Command, args []string) error {
		positionals, flags, help, err := c.automationExtractToolFlags(cmd, args, positionCount)
		if err != nil {
			return err
		}
		if len(positionals) == 0 && (help || len(args) == 0) {
			return cmd.Help()
		}
		if len(positionals) != positionCount {
			return fmt.Errorf("usage: %s. Append --help for schema and arguments", use)
		}
		toolkit, slug := positionals[0], positionals[positionCount-1]
		connection, base, receipt := "", guestToolsAPI, "guest-execution"
		if guest {
			connection, _ = cmd.InheritedFlags().GetString("connection")
		} else {
			connection, base, receipt = positionals[1], composioAPI, "execution"
		}
		params := url.Values{"toolkit": {toolkit}}
		if connection != "" {
			params.Set("connection", connection)
		}
		var catalogue automationToolCatalogue
		if err := c.get(cmd.Context(), base+"/catalogue?"+params.Encode(), &catalogue); err != nil {
			return err
		}
		i := slices.IndexFunc(catalogue.Tools, func(tool composioapi.ToolSchema) bool { return strings.EqualFold(tool.Slug, slug) })
		if i < 0 {
			return fmt.Errorf("tool %q is absent from the %s catalogue", slug, toolkit)
		}
		tool := catalogue.Tools[i]
		fields, err := automationSchemaFlags(tool)
		if err != nil {
			return err
		}
		if help {
			if c.jsonOutput {
				return c.print(cmd, tool)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s\n", tool.Slug, tool.Name)
			fmt.Fprintln(cmd.OutOrStdout(), "Use --arguments JSON for an input object or supply the following fields.")
			for _, field := range fields {
				fmt.Fprintf(cmd.OutOrStdout(), "  --%-23s %s\n", field.flag, field.help())
			}
			return nil
		}
		values, err := automationParseToolFlags(flags, fields, tool)
		if err != nil {
			return err
		}
		arguments, err := json.Marshal(values)
		if err != nil {
			return err
		}
		call := composioapi.ToolCall{Toolkit: toolkit, Connection: connection, SchemaHash: tool.Hash, Arguments: arguments}
		var execution composioapi.ToolExecution
		tools := base
		if !guest {
			tools += "/tools"
		}
		raw, err := c.composioMutation(cmd, providerAccountPath(tools, tool.Slug, "execute"), call, &execution, receipt)
		if err != nil {
			return err
		}
		if execution.State == "completed" && execution.Code == "" && len(execution.Data) > 0 {
			if c.jsonOutput {
				return c.print(cmd, raw)
			}
			return c.print(cmd, execution.Data)
		}
		if err := c.print(cmd, raw); err != nil {
			return err
		}
		return fmt.Errorf("tool execution %s is %s (%s). Query it with %s %s",
			execution.ID, execution.State, execution.Code, composioReceiptCommand(receipt), execution.ID)
	})
	// These flags are driven by the fetched catalogue, so Cobra does not parse them ahead of RunE.
	cmd.DisableFlagParsing = true
	cmd.Long = "Inspect or invoke a tool using catalogue-generated fields. Put connection and Platform options such as --url or --token before TOOLKIT. After SLUG, use schema flags, --arguments, --help or --json."
	return cmd
}

func (c *client) automationExtractToolFlags(cmd *cobra.Command, args []string, positionCount int) (positionals, tool []string, help bool, err error) {
	global := cmd.InheritedFlags()
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if name == "--help" || name == "-h" {
			help = true
			continue
		}
		beforeFields := len(positionals) < positionCount
		if beforeFields && !strings.HasPrefix(name, "-") {
			positionals = append(positionals, args[i])
			continue
		}
		key := strings.TrimPrefix(name, "--")
		flag := global.Lookup(key)
		// After the slug only these output/recovery flags are reserved.
		// For example, --token and --url are then schema fields.
		reserved := key == "json" || key == "idempotency-key" || key == "control-epoch"
		if !strings.HasPrefix(name, "--") || flag == nil || (!beforeFields && !reserved) {
			if beforeFields {
				return nil, nil, false, fmt.Errorf("unexpected option before tool slug: %q", name)
			}
			tool = append(tool, args[i])
			continue
		}
		if !hasValue {
			if flag.NoOptDefVal != "" {
				value = flag.NoOptDefVal
			} else if i+1 < len(args) {
				i++
				value = args[i]
			} else {
				return nil, nil, false, fmt.Errorf("flag %s requires a value", name)
			}
		}
		if err := global.Set(flag.Name, value); err != nil {
			return nil, nil, false, err
		}
	}
	c.explicitOrigin = c.explicitOrigin || global.Changed("url")
	c.explicitProfile = c.explicitProfile || global.Changed("profile")
	return positionals, tool, help, nil
}

type automationSchemaFlag struct {
	flag        string
	name        string
	kind        string
	description string
	enum        []json.RawMessage
	required    bool
}

func (field automationSchemaFlag) help() string {
	kind := field.kind
	if kind != "string" && kind != "boolean" {
		kind = "JSON " + kind
	}
	if field.required {
		kind += ", required"
	}
	if len(field.enum) > 0 {
		choices, _ := json.Marshal(field.enum)
		kind += ", choices " + string(choices)
	}
	if field.description != "" {
		kind += ". " + field.description
	}
	return kind
}

var (
	automationFlagAcronym = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	automationFlagCamel   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	automationFlagWords   = regexp.MustCompile(`[A-Za-z0-9]+`)
)

func automationSchemaFlags(tool composioapi.ToolSchema) ([]automationSchemaFlag, error) {
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type        json.RawMessage   `json:"type"`
			Description string            `json:"description"`
			Enum        []json.RawMessage `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Input, &schema); err != nil {
		return nil, err
	}
	fields := []automationSchemaFlag{}
	for name, property := range schema.Properties {
		split := automationFlagAcronym.ReplaceAllString(name, "$1-$2")
		split = automationFlagCamel.ReplaceAllString(split, "$1-$2")
		words := automationFlagWords.FindAllString(split, -1)
		flag := strings.ToLower(strings.Join(words, "-"))
		if flag == "" {
			continue
		}
		kind := "value"
		_ = json.Unmarshal(property.Type, &kind)
		fields = append(fields, automationSchemaFlag{flag, name, kind, property.Description, property.Enum, slices.Contains(schema.Required, name)})
	}
	slices.SortFunc(fields, func(a, b automationSchemaFlag) int { return strings.Compare(a.flag, b.flag) })
	return fields, nil
}

func automationParseToolFlags(args []string, fields []automationSchemaFlag, tool composioapi.ToolSchema) (map[string]any, error) {
	byFlag := make(map[string]automationSchemaFlag, len(fields))
	collisions := map[string]bool{}
	for _, field := range fields {
		if _, exists := byFlag[field.flag]; exists {
			collisions[field.flag] = true
		}
		byFlag[field.flag] = field
	}
	values, explicit := map[string]any{}, map[string]any{}
	hasObject := false
	for i := 0; i < len(args); i++ {
		name, raw, supplied := strings.Cut(args[i], "=")
		if !strings.HasPrefix(name, "--") {
			return nil, fmt.Errorf("expected a named tool argument, got %q", name)
		}
		name = strings.TrimPrefix(name, "--")
		field, exists := byFlag[name]
		if name != "arguments" && (!exists || collisions[name]) {
			return nil, fmt.Errorf("no unambiguous --%s in this tool schema. Run with --help or use --arguments", name)
		}
		if !supplied {
			if field.kind == "boolean" && (i+1 == len(args) || strings.HasPrefix(args[i+1], "--")) {
				raw = "true"
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				raw = args[i]
			} else {
				return nil, fmt.Errorf("--%s requires a value", name)
			}
		}
		if name == "arguments" {
			if hasObject || json.Unmarshal([]byte(raw), &values) != nil || values == nil {
				return nil, errors.New("provide exactly one JSON object as --arguments")
			}
			hasObject = true
			continue
		}
		var value any = raw
		if field.kind != "string" && json.Unmarshal([]byte(raw), &value) != nil {
			return nil, fmt.Errorf("--%s requires a valid JSON %s", name, field.kind)
		}
		if _, ok := explicit[field.name]; ok {
			return nil, fmt.Errorf("--%s was provided twice", name)
		}
		explicit[field.name] = value
	}
	for name, value := range explicit {
		if _, ok := values[name]; ok {
			return nil, fmt.Errorf("argument %q was provided twice", name)
		}
		values[name] = value
	}
	if err := tool.ValidateArguments(values); err != nil {
		return nil, err
	}
	return values, nil
}
