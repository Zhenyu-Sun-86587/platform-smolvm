package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	rt "sandbox-platform/internal/runtime"
)

func display(value string) string {
	return cmp.Or(terminalText(value), "—")
}

func (t machineTemplate) sourceLabel() string {
	name := strings.TrimSpace(t.Name)
	if name == "" {
		if t.Spec.BootMode == "system" {
			name = "System template"
		} else {
			name = "OCI template"
		}
	}
	if t.Version > 0 {
		return fmt.Sprintf("%s · v%d", name, t.Version)
	}
	return name
}

func computeSize(cpu, memoryMiB int) string {
	var parts []string
	if cpu > 0 {
		parts = append(parts, fmt.Sprintf("%d vCPU", cpu))
	}
	if memoryMiB > 0 {
		parts = append(parts, fmt.Sprintf("%g GiB", float64(memoryMiB)/1024))
	}
	return display(strings.Join(parts, " · "))
}

func diskSize(bytes uint64) string {
	if bytes == 0 {
		return "—"
	}
	size := float64(bytes)
	for _, unit := range []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		if size < 1024 {
			return fmt.Sprintf("%g %s", math.Round(size*100)/100, unit)
		}
		size /= 1024
	}
	return "—"
}

type machineDetails struct {
	shellWorkspace
	MemoryProfile string `json:"memory_fork_profile"`
	RootDiskBytes uint64 `json:"root_disk_bytes"`
	TemplateID    string `json:"template_id"`
	RuntimeName   string `json:"runtime_name"`
	Binding       struct {
		RuntimeInstance string `json:"runtime_instance_id"`
	} `json:"binding"`
	Resources struct {
		CPU        int     `json:"cpu_count"`
		MemoryMiB  int     `json:"memory_mib"`
		StorageGiB float64 `json:"storage_gib"`
	} `json:"resources"`
}

func (m machineDetails) size() string {
	return computeSize(m.Resources.CPU, m.Resources.MemoryMiB)
}

func (m machineDetails) memoryMode() string {
	switch m.MemoryProfile {
	case rt.KernelCowProfile:
		return "CoW"
	case "":
		return "—"
	default:
		return "Native"
	}
}

func (m machineDetails) row() []string {
	return []string{m.Name, m.Power, m.size(), m.memoryMode(), m.ID}
}

func (c *client) showMachineDetails(cmd *cobra.Command, ref string) error {
	path, err := c.machinePath(cmd.Context(), ref, "")
	if err != nil {
		return err
	}
	if c.jsonOutput {
		return c.show(cmd, path)
	}
	var m machineDetails
	if err := c.get(cmd.Context(), path, &m); err != nil {
		return err
	}
	disk := diskSize(m.RootDiskBytes)
	if m.RootDiskBytes == 0 && m.Resources.StorageGiB > 0 {
		disk = fmt.Sprintf("%g GiB", m.Resources.StorageGiB)
	}
	w := columns(cmd.OutOrStdout())
	fmt.Fprintf(w, "Name:\t%s\nID:\t%s\nState:\t%s\nSize:\t%s\nRoot Disk:\t%s\nMemory Mode:\t%s\nTemplate:\t%s\nRuntime:\t%s\n",
		display(m.Name), display(m.ID), display(m.Power), m.size(), disk, m.memoryMode(), display(m.TemplateID), display(cmp.Or(m.Binding.RuntimeInstance, m.RuntimeName)))
	return w.Flush()
}

type snapshotDetails struct {
	shellSnapshot
	Version struct {
		Name string `json:"name"`
	} `json:"snapshot_version"`
	MachineID string `json:"source_machine_id"`
	Created   string `json:"created_at"`
}

func (s snapshotDetails) row() []string {
	return []string{cmp.Or(s.Version.Name, s.Label), s.MachineID, s.State, s.Created, s.ID}
}

type diskDetails struct {
	ID          string `json:"volume_id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	Capacity    uint64 `json:"capacity_bytes"`
	Attachments []struct {
		MachineID  string `json:"machine_id"`
		InstanceID string `json:"instance_id"`
		State      string `json:"state"`
	} `json:"attachments"`
}

func (d diskDetails) row() []string {
	var attached []string
	for _, a := range d.Attachments {
		target := cmp.Or(a.MachineID, a.InstanceID)
		if target != "" && a.State != "detached" {
			attached = append(attached, target)
		}
	}
	return []string{d.Name, diskSize(d.Capacity), strings.Join(attached, ", "), d.State, d.ID}
}

func columns(out io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
}

func showTable[T interface{ row() []string }](cmd *cobra.Command, c *client, path, header, empty string) error {
	var page resourcePage[T]
	if err := c.get(cmd.Context(), path, &page); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if len(page.Items) == 0 {
		if _, err := fmt.Fprintln(out, empty); err != nil {
			return err
		}
	} else {
		w := columns(out)
		fmt.Fprintln(w, header)
		for _, item := range page.Items {
			fields := item.row()
			for i := range fields {
				fields[i] = display(fields[i])
			}
			fmt.Fprintln(w, strings.Join(fields, "\t"))
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if page.Next != "" {
		_, err := fmt.Fprintf(out, "Next page: --cursor %s\n", shellWord(terminalText(page.Next)))
		return err
	}
	return nil
}

func (c *client) showList(cmd *cobra.Command, resource, path string) error {
	if !c.jsonOutput {
		switch resource {
		case "machines":
			return showTable[machineDetails](cmd, c, path, "NAME\tSTATE\tSIZE\tMEMORY\tID", "No machines yet. Create one with: sandboxctl new")
		case "snapshots":
			return showTable[snapshotDetails](cmd, c, path, "NAME\tMACHINE\tSTATE\tCREATED\tID", "No snapshots yet.")
		case "volumes":
			return showTable[diskDetails](cmd, c, path, "NAME\tSIZE\tATTACHED TO\tSTATE\tID", "No disks yet.")
		}
	}
	return c.show(cmd, path)
}

func connectCommand(name, id string) string {
	ref := name
	if terminalText(ref) != ref && safeMachineID.MatchString(id) {
		ref = id
	} else if safeMachineID.MatchString(ref) || strings.HasPrefix(ref, "name:") || strings.HasPrefix(ref, "-") {
		ref = "name:" + ref
	}
	return "sandboxctl connect " + shellWord(terminalText(ref))
}

func printNewMachine(cmd *cobra.Command, title, detail, id, name string) error {
	if detail != "" {
		title += " (" + display(detail) + ")"
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n  ID: %s\n  Connect: %s\n",
		title, display(id), connectCommand(name, id))
	return err
}

// These fields are only decoded for human output. JSON callers receive the
// original receipt, including fields unknown to this CLI.
type machineReceipt struct {
	ID        string                         `json:"operation_id"`
	MachineID string                         `json:"machine_id"`
	Error     struct{ Code, Message string } `json:"error"`
	Result    struct {
		MachineID  string `json:"machine_id"`
		ChildID    string `json:"child_machine_id"`
		PowerState string `json:"power_state"`
		LaunchPath string `json:"launch_path"`
		Backend    string `json:"selected_memory_fork_backend"`
		Profile    string `json:"memory_fork_profile"`
	} `json:"result"`
	Children []struct {
		Ordinal   int    `json:"ordinal"`
		MachineID string `json:"machine_id"`
	} `json:"children"`
}

type operationSummary func(machineReceipt) error

func (summary operationSummary) print(cmd *cobra.Command, raw json.RawMessage, op operation) error {
	var receipt machineReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return fmt.Errorf("could not read details of %s operation %s: %w", display(op.State), display(op.ID), err)
	}
	if op.State == "succeeded" && op.Effect != "partial" && op.Effect != "unknown" {
		return summary(receipt)
	}
	message := fmt.Sprintf("Operation %s %s", display(op.ID), display(op.State))
	if op.Effect != "" {
		message += " (effect: " + display(op.Effect) + ")"
	}
	if receipt.Error.Code != "" {
		message += ": " + display(receipt.Error.Code)
	}
	if receipt.Error.Message != "" {
		message += ": " + display(receipt.Error.Message)
	}
	_, err := fmt.Fprintln(cmd.ErrOrStderr(), message)
	return err
}

func powerSummary(cmd *cobra.Command, action, name string) operationSummary {
	formats := map[string]string{
		"start": "Started %s", "stop": "Stopped %s", "pause": "Paused %s", "resume": "Resumed %s",
		"standby": "Put %s in standby", "wake": "Woke %s", "hibernate": "Hibernated %s", "delete": "Deleted %s",
	}
	return func(op machineReceipt) error {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "✓ %s (%s)\n", fmt.Sprintf(formats[action], display(name)), display(op.ID))
		return err
	}
}

func forkSummary(cmd *cobra.Command, source machine, sourceRef, target string, count int) operationSummary {
	return func(op machineReceipt) error {
		backend := op.Result.LaunchPath
		if backend == "" {
			switch {
			case op.Result.Backend == "kernel_cow":
				backend = "CoW"
			case op.Result.Backend == "native":
				backend = "Native"
			case op.Result.Profile == rt.KernelCowProfile:
				backend = "CoW"
			}
		}
		sourceName := display(source.displayName(sourceRef))
		if count > 1 {
			ids := make([]string, count)
			for _, child := range op.Children {
				if child.Ordinal >= 0 && child.Ordinal < count {
					ids[child.Ordinal] = child.MachineID
				}
			}
			for i, id := range ids {
				name := fmt.Sprintf("%s-%d", target, i+1)
				if err := printNewMachine(cmd, "Forked "+display(name)+" from "+sourceName, backend, id, name); err != nil {
					return err
				}
			}
			return nil
		}
		id := op.Result.ChildID
		if id == "" && len(op.Children) == 1 {
			id = op.Children[0].MachineID
		}
		// Compatibility forks put the child in machine_id. Native forks put
		// the source there and report the child separately.
		if id == "" {
			id = cmp.Or(op.Result.MachineID, op.MachineID)
		}
		if id == source.ID {
			id = ""
		}
		return printNewMachine(cmd, "Forked "+display(target)+" from "+sourceName, backend, id, target)
	}
}
