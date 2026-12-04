package composio

import (
	"errors"
	"fmt"
	"strings"
)

func (c Catalogue) AutomationTypeScript() string {
	return c.automationTypeScript(false)
}

// MachineToolTypeScript exposes tool methods for the machine's selected app.
// Event subscriptions continue to use the explicitly configured job toolkit.
func (c Catalogue) MachineToolTypeScript() string {
	c.Triggers = nil
	return c.automationTypeScript(true)
}

func (c Catalogue) automationTypeScript(machineScoped bool) string {
	var out strings.Builder
	out.WriteString("// Generated from the Sandbox Platform tool catalogue.\n")
	imports := "defineEvent, defineTool, defineToolkit"
	if machineScoped {
		imports = "defineTool, defineMachineToolkit as defineToolkit"
	}
	fmt.Fprintf(&out, "import { %s } from \"@sandbox-platform/automation\"\n\n", imports)
	fmt.Fprintf(&out, "export const catalogueVersion = %s as const\n\n", quote(c.Hash))

	names := map[string]bool{"events": true, "on": true, "scoped": true, "tool": true}
	toolNames := make([]string, len(c.Tools))
	for i, tool := range c.Tools {
		name := uniqueName(friendlyName(c.Toolkit, tool.Slug), names)
		toolNames[i] = name
		out.WriteString(tsSchema(name+"Input", tool.Input, true))
		out.WriteString(tsSchema(name+"Output", tool.Output, false))
	}
	eventNames := make([]string, len(c.Triggers))
	for i, trigger := range c.Triggers {
		name := uniqueName(friendlyName(c.Toolkit, trigger.Slug), names)
		eventNames[i] = name
		out.WriteString(tsSchema(name+"Config", trigger.Config, false))
		out.WriteString(tsSchema(name+"Payload", trigger.Payload, false))
	}

	binding := uniqueName(friendlyName("", c.Toolkit), map[string]bool{"catalogueVersion": true, "defineToolkit": true, "defineTool": true, "defineEvent": true})
	fmt.Fprintf(&out, "\nexport const %s = defineToolkit(%s, {\n", binding, quote(c.Toolkit))
	for i, tool := range c.Tools {
		name := toolNames[i]
		fmt.Fprintf(&out, "  %s: defineTool<%sInput, %sOutput>(%s, %s),\n", name, name, name, quote(tool.Slug), quote(tool.Hash))
	}
	if machineScoped {
		fmt.Fprintf(&out, "})\n\nexport default %s\n", binding)
		return out.String()
	}
	out.WriteString("}, {\n")
	for i, trigger := range c.Triggers {
		name := eventNames[i]
		required := len(trigger.Config) > 0 && errors.Is(validateSchema(trigger.Config, map[string]any{}), ErrInvalidToolInput)
		fmt.Fprintf(&out, "  %s: defineEvent<%sConfig, %sPayload, %t>(%s, %s, %t),\n", name, name, name, required,
			quote(trigger.Slug), quote(trigger.Hash), required)
	}
	fmt.Fprintf(&out, "})\n\nexport default %s\n", binding)
	return out.String()
}
