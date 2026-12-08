package controller

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"vmlab/internal/config"
	"vmlab/internal/model"
)

func exists(path string) bool { _, err := os.Lstat(path); return !os.IsNotExist(err) }
func withinPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
func withinDataset(root, ds string) bool { return strings.HasPrefix(ds, root+"/") }
func firstFree(used map[uint16]bool) (uint16, error) {
	for i := uint16(0); i < 4096; i++ {
		if !used[i] {
			return i, nil
		}
	}
	return 0, fmt.Errorf("resource allocation exhausted")
}

// labAddress is vm's address in the current lab_cidr, derived from its tap
// unit as at creation, so a changed lab_cidr moves VMs instead of leaving
// them on the old subnet.
func (c *Controller) labAddress(vm model.VM) (string, error) {
	unit, ok := tapUnit(vm.Tap)
	if !ok {
		return "", fmt.Errorf("VM %s has no tap unit", vm.Name)
	}
	return addressFor(c.Config.LabCIDR, 10+unit)
}

func addressFor(cidr string, host uint16) (string, error) {
	p, err := config.CIDR(cidr)
	if err != nil {
		return "", err
	}
	capacity := (uint64(1) << uint(32-p.Bits())) - 1
	if uint64(host) >= capacity {
		return "", fmt.Errorf("lab subnet exhausted")
	}
	a := p.Addr().As4()
	n := binary.BigEndian.Uint32(a[:]) + uint32(host)
	binary.BigEndian.PutUint32(a[:], n)
	return netip.AddrFrom4(a).String(), nil
}
func readPID(path string) (uint32, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 31)
	if err != nil || n <= 1 {
		return 0, fmt.Errorf("invalid PID file %s", path)
	}
	return uint32(n), nil
}

// maxTail bounds how much of a log tail reads. Logs hold guest output, so
// they are read from the end, never whole.
const maxTail = 4 << 20

// tail returns the last count lines of a log, including its rotated path.1, from
// at most its last maxTail bytes.
func tail(path string, count uint64) ([]string, error) {
	var buf []byte
	cut := false
	for _, p := range []string{path + ".1", path} {
		end, truncated, err := readEnd(p, maxTail)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if truncated {
			buf, cut = nil, true
		}
		buf = append(buf, end...)
	}
	if len(buf) > maxTail {
		buf, cut = buf[len(buf)-maxTail:], true
	}
	if cut {
		// Drop the partial line the cut began in.
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	s := strings.TrimSuffix(string(buf), "\n")
	if s == "" {
		return []string{}, nil
	}
	all := strings.Split(s, "\n")
	if count >= uint64(len(all)) {
		return all, nil
	}
	return all[len(all)-int(count):], nil
}

// readEnd reads at most the last max bytes of a file, and reports whether
// it left out the start.
func readEnd(path string, limit int64) ([]byte, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	if err = checkRegular(f, path); err != nil {
		return nil, false, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	start := max(info.Size()-limit, 0)
	b, err := io.ReadAll(io.NewSectionReader(f, start, limit))
	return b, start > 0, err
}

// copyLog copies at most the last maxTail bytes of a log into artifacts.
func copyLog(from, to string) error {
	b, _, err := readEnd(from, maxTail)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(to), 0750); err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0640)
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	return joinClose(err, out.Close())
}

// logTail is ": LINE" for the last line of a helper's log, or "" when it is
// empty, so a failed start can say why.
func logTail(path string) string {
	lines, err := tail(path, 1)
	if err != nil || len(lines) == 0 {
		return ""
	}
	return ": " + lines[0]
}

const managedStart = "# BEGIN vmlab managed settings"
const managedEnd = "# END vmlab managed settings"

// Markers written by releases named bhyve-lab. They are recognized and
// replaced, never written, so images prepared earlier remain manageable.
const legacyManagedStart = "# BEGIN bhyve-lab managed settings"
const legacyManagedEnd = "# END bhyve-lab managed settings"

func managedBlock(existing, body string, first bool) string {
	lines := []string{}
	skipping := false
	for _, line := range strings.Split(strings.TrimSuffix(existing, "\n"), "\n") {
		if line == managedStart || line == legacyManagedStart {
			skipping = true
			continue
		}
		if skipping && (line == managedEnd || line == legacyManagedEnd) {
			skipping = false
			continue
		}
		if !skipping {
			lines = append(lines, line)
		}
	}
	rest := strings.TrimRight(strings.Join(lines, "\n"), "\n")
	block := managedStart + "\n" + body + "\n" + managedEnd + "\n"
	if rest == "" {
		return block
	}
	if first {
		return block + rest + "\n"
	}
	return rest + "\n\n" + block
}
func kernelRegistered(text string, aliases []string) bool {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && slices.Contains(aliases, f[len(f)-1]) {
			return true
		}
	}
	return false
}
func guestPartition(text, provider string) string {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		for i, v := range fields {
			if v != "freebsd-ufs" || i == 0 {
				continue
			}
			s, ok := strings.CutPrefix(fields[i-1], provider+"p")
			if !ok || s == "" {
				continue
			}
			digits := true
			for _, c := range s {
				digits = digits && c >= '0' && c <= '9'
			}
			if digits {
				return fields[i-1]
			}
		}
	}
	return ""
}
func identityMatches(text, program string) bool {
	for _, line := range strings.Split(text, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) >= 2 && (f[len(f)-1] == program || f[len(f)-1] == "-" && f[1] == filepath.Base(program)) {
			return true
		}
	}
	return false
}

// tapOwnerPrefix marks, in an interface description, the VM that owns a tap.
const tapOwnerPrefix = "vmlab:"

// legacyTapOwnerPrefix is the owner description written by bhyve-lab releases.
const legacyTapOwnerPrefix = "bhyve-lab:"

func interfaceDescription(status string) string {
	for _, line := range strings.Split(status, "\n") {
		if d, ok := strings.CutPrefix(strings.TrimSpace(line), "description:"); ok {
			return strings.TrimSpace(d)
		}
	}
	return ""
}

// tapUnits returns the units of the tapN interfaces in ifconfig -l output.
func tapUnits(list string) map[uint16]bool {
	out := map[uint16]bool{}
	for _, name := range strings.Fields(list) {
		unit, ok := strings.CutPrefix(name, "tap")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(unit, 10, 16)
		if err == nil && strconv.FormatUint(n, 10) == unit {
			out[uint16(n)] = true
		}
	}
	return out
}
func bridgeMember(text, iface string) bool {
	for _, line := range strings.Split(text, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "member:")
		f := strings.Fields(rest)
		if ok && len(f) > 0 && f[0] == iface {
			return true
		}
	}
	return false
}

// tapUnit is the unit number of a lab tap named tapN, and whether tap has
// one.
func tapUnit(tap string) (unit uint16, ok bool) {
	_, err := fmt.Sscanf(tap, "tap%d", &unit)
	return unit, err == nil
}

// uefiVars is the VM's UEFI variable store, which keeps boot entries across
// starts and is removed with the VM.
func (c *Controller) uefiVars(vm model.VM) string {
	return filepath.Join(c.Config.StateRoot, "nvram", vm.Name+".fd")
}

// uefiVarsTemplate is the variable store a VM's store starts from, or ""
// when it has none: an i386 guest booted by bhyveload, or bhyve firmware
// configured without firmware_vars.
func (c *Controller) uefiVarsTemplate(vm model.VM) string {
	if vm.Hypervisor() == config.QEMU {
		return (&qemuEngine{c}).machine(vm).vars
	}
	if loaderBoot(vm) {
		return ""
	}
	return c.Config.FirmwareVars
}

// ensureUEFIVars creates the VM's variable store from its template the
// first time it starts.
func (c *Controller) ensureUEFIVars(vm model.VM) error {
	template := c.uefiVarsTemplate(vm)
	if template == "" || exists(c.uefiVars(vm)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(c.uefiVars(vm)), 0700); err != nil {
		return err
	}
	in, err := os.Open(template)
	if err != nil {
		if c.Config.DryRun {
			return nil
		}
		return err
	}
	defer func() { _ = in.Close() }()
	_, _, err = copyFrom(in, c.uefiVars(vm))
	return err
}
