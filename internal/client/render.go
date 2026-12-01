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
func renderDoctor(w io.Writer, r protocol.Response) error {
	if len(r.Data) == 0 || string(r.Data) == "null" {
		_, e := fmt.Fprintln(w, printable(r.Message))
		return e
	}
	var d protocol.Doctor
	if e := json.Unmarshal(r.Data, &d); e != nil {
		return e
	}
	if _, e := fmt.Fprintf(w, "%-48s %-6s DETAIL\n", "CHECK", "STATUS"); e != nil {
		return e
	}
	for _, c := range d.Checks {
		status := "FAIL"
		if c.OK && c.Warn {
			status = "WARN"
		} else if c.OK {
			status = "PASS"
		}
		if _, e := fmt.Fprintf(w, "%-48s %-6s %s\n", c.Name, status, c.Detail); e != nil {
			return e
		}
	}
	caps := d.Capabilities
	if _, e := fmt.Fprintf(w, "Hypervisor: %s on %s, storage %s\nGuests: %v\nArchitectures: %v\nDump methods: %v\nAnalyzers: %v\n", caps.Hypervisor, caps.HostOS, caps.Storage, caps.GuestOS, architectures(caps.Architectures), caps.DumpMethods, caps.Analyzers); e != nil {
		return e
	}
	_, e := fmt.Fprintln(w, "Result:", r.Message)
	return e
}

// renderPath prints the message and the file or directory it produced.
func renderPath(w io.Writer, r protocol.Response) error {
	var path string
	if e := json.Unmarshal(r.Data, &path); e != nil {
		return e
	}
	_, e := fmt.Fprintf(w, "%s: %s\n", printable(r.Message), printable(path))
	return e
}

// renderVMChange prints one line for a request that changed a VM, with
// the details that change is about.
func renderVMChange(w io.Writer, operation protocol.Operation, r protocol.Response) error {
	var v model.VM
	if e := json.Unmarshal(r.Data, &v); e != nil {
		return e
	}
	details := []string{}
	switch operation {
	case protocol.RunStart, protocol.VMStart:
		if v.PID != nil {
			details = append(details, fmt.Sprintf("pid %d", *v.PID))
		}
		details = append(details, "address "+v.Address, "kernel "+kernelLabel(v))
	case protocol.VMCreate:
		details = append(details, guestLabel(v), resourcesLabel(v), "kernel "+kernelLabel(v), "address "+v.Address)
		switch n := len(v.DataDisks); n {
		case 0:
		case 1:
			details = append(details, "1 data disk")
		default:
			details = append(details, fmt.Sprintf("%d data disks", n))
		}
	case protocol.VMSet:
		details = append(details, resourcesLabel(v))
	case protocol.VMSetKernel:
		details = append(details, "kernel "+kernelLabel(v))
	}
	line := r.Message + ": " + v.Name
	if len(details) > 0 {
		line += " (" + strings.Join(details, ", ") + ")"
	}
	_, e := fmt.Fprintln(w, printable(line))
	return e
}

// guestLabel is the guest's system and architecture, and what runs it.
func guestLabel(v model.VM) string {
	s := v.GuestOS() + "/" + v.Arch() + " on " + v.Hypervisor()
	if v.Emulated {
		s += " (emulated)"
	}
	return s
}

func resourcesLabel(v model.VM) string {
	unit := "vCPUs"
	if v.CPUs == 1 {
		unit = "vCPU"
	}
	return fmt.Sprintf("%d %s, %s memory", v.CPUs, unit, v.Memory)
}

// dataDisksLabel lists v's data disk sizes, such as "50G, 50G".
func dataDisksLabel(v model.VM) string {
	if len(v.DataDisks) == 0 {
		return ""
	}
	sizes := []string{}
	for _, d := range v.DataDisks {
		sizes = append(sizes, d.Size)
	}
	return strings.Join(sizes, ", ")
}

// phaseLabel is the VM's phase with the guest state or, once it stopped,
// why.
func phaseLabel(v model.VM) string {
	phase := string(v.Phase)
	if v.GuestState != "" {
		return phase + " (" + v.GuestState + ")"
	}
	if label := exitLabel(v); (v.Phase == model.Stopped || v.Phase == model.Collected) && label != "" {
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
	var v model.VM
	if e := json.Unmarshal(data, &v); e != nil {
		return e
	}
	rows := [][2]string{
		{"name", v.Name},
		{"phase", phaseLabel(v)},
	}
	add := func(key, value string) {
		if value != "" {
			rows = append(rows, [2]string{key, value})
		}
	}
	if v.PID != nil {
		add("pid", strconv.FormatUint(uint64(*v.PID), 10))
	}
	if v.StartedAt != nil {
		add("started", timeLabel(*v.StartedAt))
	}
	if v.StoppedAt != nil && v.Phase != model.Running {
		add("stopped", timeLabel(*v.StoppedAt))
	}
	add("guest", guestLabel(v))
	add("template", v.Template)
	add("kernel", kernelLabel(v))
	add("resources", resourcesLabel(v))
	add("address", v.Address)
	add("tap", v.Tap)
	add("dump method", v.DumpMethod)
	add("data disks", dataDisksLabel(v))
	if v.GDBPort != nil {
		add("gdb port", strconv.FormatUint(uint64(*v.GDBPort), 10))
	}
	if v.Share9P {
		add("9p share", "yes")
	}
	if len(v.Passthrough) > 0 {
		add("passthrough", strings.Join(v.Passthrough, ", "))
	}
	add("tpm", tpmLabel(v))
	if v.Owner != nil {
		add("owner", v.Owner.User)
	}
	if v.Disposable {
		add("disposable", "yes")
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		if _, e := fmt.Fprintf(tw, "%s:\t%s\n", row[0], printable(row[1])); e != nil {
			return e
		}
	}
	return tw.Flush()
}

// tpmLabel describes the VM's TPM and its process, if it has one.
func tpmLabel(v model.VM) string {
	if v.TPM == "" {
		return ""
	}
	d := v.TPMDevice
	switch {
	case d == nil:
		return v.TPM
	case d.Exited:
		return v.TPM + " (exited)"
	case d.PID != nil:
		return fmt.Sprintf("%s (pid %d)", v.TPM, *d.PID)
	}
	return v.TPM
}

// renderTemplate prints the message and the imported template.
func renderTemplate(w io.Writer, r protocol.Response) error {
	var t model.Template
	if e := json.Unmarshal(r.Data, &t); e != nil {
		return e
	}
	_, e := fmt.Fprintf(w, "%s: %s (%s/%s, %s)\n", printable(r.Message), printable(t.Name), t.GuestOS(), t.Arch(), mib(t.Bytes))
	return e
}

// renderTemplates prints one line per template.
func renderTemplates(w io.Writer, data json.RawMessage) error {
	var list []model.Template
	if e := json.Unmarshal(data, &list); e != nil {
		return e
	}
	if len(list) == 0 {
		_, e := fmt.Fprintln(w, "no templates")
		return e
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, e := fmt.Fprintln(tw, "NAME\tGUEST\tARCH\tROOT\tSIZE\tTPM\tCREATED\tSOURCE"); e != nil {
		return e
	}
	for _, t := range list {
		tpm, root := t.TPM, t.RootFS
		if tpm == "" {
			tpm = "-"
		}
		if root == "" {
			root = "-"
		}
		if _, e := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", printable(t.Name), t.GuestOS(), t.Arch(), printable(root), mib(t.Bytes), tpm, timeLabel(t.CreatedAt), printable(t.Source)); e != nil {
			return e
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
	if e := json.Unmarshal(data, &logs); e != nil {
		return e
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
		if _, e := fmt.Fprintln(w, heading); e != nil {
			return e
		}
		if len(logs[name]) == 0 {
			if _, e := fmt.Fprintln(w, "(empty)"); e != nil {
				return e
			}
		}
		for _, line := range logs[name] {
			if _, e := fmt.Fprintln(w, printable(strings.ReplaceAll(strings.ReplaceAll(line, "\r", ""), "\t", "        "))); e != nil {
				return e
			}
		}
	}
	return nil
}

// renderStats prints the counters with a value on any vCPU, one column per
// vCPU.
func renderStats(w io.Writer, data json.RawMessage) error {
	var s stats.VMStats
	if e := json.Unmarshal(data, &s); e != nil {
		return e
	}
	if len(s.VCPUs) == 0 {
		_, e := fmt.Fprintln(w, "no vCPU statistics")
		return e
	}
	// Counters are matched by description, in the first vCPU's order.
	order := []string{}
	values := map[string][]uint64{}
	for i, cpu := range s.VCPUs {
		for _, c := range cpu.Counters {
			if _, ok := values[c.Description]; !ok {
				order = append(order, c.Description)
				values[c.Description] = make([]uint64, len(s.VCPUs))
			}
			values[c.Description][i] = c.Value
		}
	}
	// Names are left-aligned and values right-aligned under each vCPU.
	rows := [][]string{{"COUNTER"}}
	for _, cpu := range s.VCPUs {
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
		if _, e := fmt.Fprintln(w, line); e != nil {
			return e
		}
	}
	shown := len(rows) - 1
	if hidden := len(order) - shown; hidden > 0 {
		noun := "counters are"
		if hidden == 1 {
			noun = "counter is"
		}
		_, e := fmt.Fprintf(w, "%d more %s zero on every vCPU; --json lists them\n", hidden, noun)
		return e
	}
	return nil
}
