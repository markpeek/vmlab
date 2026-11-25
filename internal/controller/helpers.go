package controller

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"vmlab/internal/config"
)

func exists(path string) bool { _, e := os.Lstat(path); return !os.IsNotExist(e) }
func withinPath(root, path string) bool {
	rel, e := filepath.Rel(root, path)
	return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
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
func addressFor(cidr string, host uint16) (string, error) {
	p, e := config.CIDR(cidr)
	if e != nil {
		return "", e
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
	b, e := os.ReadFile(path)
	if e != nil {
		return 0, e
	}
	n, e := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 31)
	if e != nil || n <= 1 {
		return 0, fmt.Errorf("invalid PID file %s", path)
	}
	return uint32(n), nil
}
func tail(path string, n uint64) ([]string, error) {
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		return []string{}, nil
	}
	if e != nil {
		return nil, e
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return []string{}, nil
	}
	all := strings.Split(s, "\n")
	if n >= uint64(len(all)) {
		return all, nil
	}
	return all[len(all)-int(n):], nil
}

// logTail is ": LINE" for the last line of a helper's log, or "" when it is
// empty, so a failed start can say why.
func logTail(path string) string {
	lines, e := tail(path, 1)
	if e != nil || len(lines) == 0 {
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
		f := strings.Fields(line)
		for i, v := range f {
			if v != "freebsd-ufs" || i == 0 {
				continue
			}
			s, ok := strings.CutPrefix(f[i-1], provider+"p")
			if !ok || s == "" {
				continue
			}
			digits := true
			for _, c := range s {
				digits = digits && c >= '0' && c <= '9'
			}
			if digits {
				return f[i-1]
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
		n, e := strconv.ParseUint(unit, 10, 16)
		if e == nil && strconv.FormatUint(n, 10) == unit {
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
