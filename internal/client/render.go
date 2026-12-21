package client

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/stats"
)

// renderDoctor prints the readiness checks and the host's capabilities.
func renderDoctor(w io.Writer, response protocol.Response) error {
	if len(response.Data) == 0 || string(response.Data) == "null" {
		_, err := fmt.Fprintln(w, printable(response.Message))
		return err
	}
	var doctor protocol.Doctor
	if err := json.Unmarshal(response.Data, &doctor); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%-48s %-6s DETAIL\n", "CHECK", "STATUS"); err != nil {
		return err
	}
	for _, c := range doctor.Checks {
		status := "FAIL"
		if c.OK && c.Warn {
			status = "WARN"
		} else if c.OK {
			status = "PASS"
		}
		if _, err := fmt.Fprintf(w, "%-48s %-6s %s\n", c.Name, status, c.Detail); err != nil {
			return err
		}
	}
	caps := doctor.Capabilities
	if _, err := fmt.Fprintf(w, "Hypervisor: %s on %s, storage %s\nGuests: %v\nArchitectures: %v\nDump methods: %v\nAnalyzers: %v\n", caps.Hypervisor, caps.HostOS, caps.Storage, caps.GuestOS, architectures(caps.Architectures, caps.Hypervisors), caps.DumpMethods, caps.Analyzers); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w, "Result:", response.Message)
	return err
}

// renderPath prints the message and the file or directory it produced.
func renderPath(w io.Writer, r protocol.Response) error {
	var path string
	if err := json.Unmarshal(r.Data, &path); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s: %s\n", printable(r.Message), printable(path))
	return err
}

// renderVMChange prints one line for a request that changed a VM, with
// the details that change is about.
func renderVMChange(w io.Writer, operation protocol.Operation, response protocol.Response) error {
	var vm model.VM
	if err := json.Unmarshal(response.Data, &vm); err != nil {
		return err
	}
	details := []string{}
	switch operation {
	case protocol.RunStart, protocol.VMStart:
		if vm.PID != nil {
			details = append(details, fmt.Sprintf("pid %d", *vm.PID))
		}
		details = append(details, "address "+vm.Address, "kernel "+kernelLabel(vm))
	case protocol.VMCreate:
		details = append(details, guestLabel(vm), resourcesLabel(vm), "kernel "+kernelLabel(vm), "address "+vm.Address)
		if vm.Network == model.NetworkOutbound {
			details = append(details, "outbound network")
		}
		switch n := len(vm.DataDisks); n {
		case 0:
		case 1:
			details = append(details, "1 data disk")
		default:
			details = append(details, fmt.Sprintf("%d data disks", n))
		}
	case protocol.VMSet:
		details = append(details, resourcesLabel(vm), "network "+networkName(vm))
	case protocol.VMSetKernel:
		details = append(details, "kernel "+kernelLabel(vm))
	}
	line := response.Message + ": " + vm.Name
	if len(details) > 0 {
		line += " (" + strings.Join(details, ", ") + ")"
	}
	_, err := fmt.Fprintln(w, printable(line))
	return err
}

// guestLabel is the guest's system and architecture, and what runs it.
func guestLabel(vm model.VM) string {
	s := vm.GuestOS() + "/" + vm.Arch() + " on " + vm.Hypervisor()
	if vm.Emulated {
		s += " (emulated)"
	}
	return s
}

func resourcesLabel(vm model.VM) string {
	unit := "vCPUs"
	if vm.CPUs == 1 {
		unit = "vCPU"
	}
	return fmt.Sprintf("%d %s, %s memory", vm.CPUs, unit, vm.Memory)
}

// networkLabel names a VM's network and whether its package managers use
// the proxy.
func networkLabel(vm model.VM) string {
	label := model.NetworkLab
	if vm.Network == model.NetworkOutbound {
		label = model.NetworkOutbound
	}
	if vm.PackageProxy != "" {
		label += " (packages via proxy)"
	}
	return label
}

// dataDisksLabel lists vm's data disk sizes, such as "50G, 50G".
func dataDisksLabel(vm model.VM) string {
	if len(vm.DataDisks) == 0 {
		return ""
	}
	sizes := []string{}
	for _, d := range vm.DataDisks {
		sizes = append(sizes, d.Size)
	}
	return strings.Join(sizes, ", ")
}

// phaseLabel is the VM's phase with the guest state or, once it stopped,
// why.
func phaseLabel(vm model.VM) string {
	phase := string(vm.Phase)
	if vm.GuestState != "" {
		return phase + " (" + vm.GuestState + ")"
	}
	if label := exitLabel(vm); (vm.Phase == model.Stopped || vm.Phase == model.Collected) && label != "" {
		return phase + " (" + label + ")"
	}
	return phase
}

func timeLabel(t uint64) string {
	return time.Unix(int64(t), 0).Format(time.DateTime)
}

// renderStatus prints one VM's state, one field per line; --json gives the
// complete record.
func renderStatus(w io.Writer, data json.RawMessage) error {
	var vm model.VM
	if err := json.Unmarshal(data, &vm); err != nil {
		return err
	}
	rows := [][2]string{
		{"name", vm.Name},
		{"phase", phaseLabel(vm)},
	}
	add := func(key, value string) {
		if value != "" {
			rows = append(rows, [2]string{key, value})
		}
	}
	if vm.PID != nil {
		add("pid", strconv.FormatUint(uint64(*vm.PID), 10))
	}
	if vm.StartedAt != nil {
		add("started", timeLabel(*vm.StartedAt))
	}
	if vm.StoppedAt != nil && vm.Phase != model.Running {
		add("stopped", timeLabel(*vm.StoppedAt))
	}
	add("guest", guestLabel(vm))
	add("template", vm.Template)
	add("kernel", kernelLabel(vm))
	add("resources", resourcesLabel(vm))
	add("address", vm.Address)
	add("network", networkLabel(vm))
	add("tap", vm.Tap)
	add("dump method", vm.DumpMethod)
	add("data disks", dataDisksLabel(vm))
	if vm.GDBPort != nil {
		add("gdb port", strconv.FormatUint(uint64(*vm.GDBPort), 10))
	}
	if vm.Share9P {
		add("9p share", "yes")
	}
	if len(vm.Passthrough) > 0 {
		add("passthrough", strings.Join(vm.Passthrough, ", "))
	}
	add("tpm", tpmLabel(vm))
	if vm.Owner != nil {
		add("owner", vm.Owner.User)
	}
	if vm.Disposable {
		add("disposable", "yes")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		if _, err := fmt.Fprintf(tw, "%s:\t%s\n", row[0], printable(row[1])); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// tpmLabel describes the VM's TPM and its process, if it has one.
func tpmLabel(vm model.VM) string {
	if vm.TPM == "" {
		return ""
	}
	d := vm.TPMDevice
	switch {
	case d == nil:
		return vm.TPM
	case d.Exited:
		return vm.TPM + " (exited)"
	case d.PID != nil:
		return fmt.Sprintf("%s (pid %d)", vm.TPM, *d.PID)
	}
	return vm.TPM
}

// renderTemplate prints the message and the imported template.
func renderTemplate(w io.Writer, r protocol.Response) error {
	var tmpl model.Template
	if err := json.Unmarshal(r.Data, &tmpl); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s: %s (%s/%s, %s)\n", printable(r.Message), printable(tmpl.Name), tmpl.GuestOS(), tmpl.Arch(), mib(tmpl.Bytes))
	return err
}

// renderTemplates prints one line per template.
func renderTemplates(w io.Writer, data json.RawMessage) error {
	var list []model.Template
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		_, err := fmt.Fprintln(w, "no templates")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "NAME\tGUEST\tARCH\tROOT\tSIZE\tTPM\tCREATED\tSOURCE"); err != nil {
		return err
	}
	for _, tmpl := range list {
		tpm, root := tmpl.TPM, tmpl.RootFS
		if tpm == "" {
			tpm = "-"
		}
		if root == "" {
			root = "-"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", printable(tmpl.Name), tmpl.GuestOS(), tmpl.Arch(), printable(root), mib(tmpl.Bytes), tpm, timeLabel(tmpl.CreatedAt), printable(tmpl.Source)); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// logOrder puts the guest's own output first. Logs not listed follow in
// name order.
var logOrder = []string{"serial", "console", "hypervisor", "fsck", "tpm"}

// renderLogs prints each log under a heading, as tail(1) does for several
// files.
func renderLogs(w io.Writer, data json.RawMessage) error {
	var logs map[string][]string
	if err := json.Unmarshal(data, &logs); err != nil {
		return err
	}
	names := []string{}
	for _, name := range logOrder {
		if _, ok := logs[name]; ok {
			names = append(names, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(logs)) {
		if !slices.Contains(logOrder, name) {
			names = append(names, name)
		}
	}
	for i, name := range names {
		heading := "==> " + printable(name) + " <=="
		if i > 0 {
			heading = "\n" + heading
		}
		if _, err := fmt.Fprintln(w, heading); err != nil {
			return err
		}
		if len(logs[name]) == 0 {
			if _, err := fmt.Fprintln(w, "(empty)"); err != nil {
				return err
			}
		}
		for _, line := range logs[name] {
			if _, err := fmt.Fprintln(w, printable(strings.ReplaceAll(strings.ReplaceAll(line, "\r", ""), "\t", "        "))); err != nil {
				return err
			}
		}
	}
	return nil
}

// renderStats prints the counters with a value on any vCPU, one column per
// vCPU.
func renderStats(w io.Writer, data json.RawMessage) error {
	var vmStats stats.VMStats
	if err := json.Unmarshal(data, &vmStats); err != nil {
		return err
	}
	if len(vmStats.VCPUs) == 0 {
		_, err := fmt.Fprintln(w, "no vCPU statistics")
		return err
	}
	// Counters are matched by description, in the first vCPU's order.
	order := []string{}
	values := map[string][]uint64{}
	for i, cpu := range vmStats.VCPUs {
		for _, c := range cpu.Counters {
			if _, ok := values[c.Description]; !ok {
				order = append(order, c.Description)
				values[c.Description] = make([]uint64, len(vmStats.VCPUs))
			}
			values[c.Description][i] = c.Value
		}
	}
	// Names are left-aligned and values right-aligned under each vCPU.
	rows := [][]string{{"COUNTER"}}
	for _, cpu := range vmStats.VCPUs {
		rows[0] = append(rows[0], fmt.Sprintf("VCPU%d", cpu.ID))
	}
	for _, name := range order {
		if !slices.ContainsFunc(values[name], func(n uint64) bool { return n != 0 }) {
			continue
		}
		row := []string{printable(name)}
		for _, n := range values[name] {
			row = append(row, strconv.FormatUint(n, 10))
		}
		rows = append(rows, row)
	}
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], len(cell))
		}
	}
	for _, row := range rows {
		line := fmt.Sprintf("%-*s", widths[0], row[0])
		for i, cell := range row[1:] {
			line += fmt.Sprintf("  %*s", widths[i+1], cell)
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	shown := len(rows) - 1
	if hidden := len(order) - shown; hidden > 0 {
		noun := "counters are"
		if hidden == 1 {
			noun = "counter is"
		}
		_, err := fmt.Fprintf(w, "%d more %s zero on every vCPU; --json lists them\n", hidden, noun)
		return err
	}
	return nil
}

// networkName is a VM's network for vm list.
func networkName(vm model.VM) string {
	if vm.Network == model.NetworkOutbound {
		return model.NetworkOutbound
	}
	return model.NetworkLab
}
