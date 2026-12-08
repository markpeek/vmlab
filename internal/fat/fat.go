// Package fat writes small, deterministic FAT32 images with long file names.
// Guests mount them as configuration (cloud-init NoCloud "CIDATA") and payload
// disks: Linux vfat, FreeBSD msdosfs and the FreeBSD loader all read FAT32, so
// any host can prepare any guest without mounting a guest file system.
package fat

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf16"
)

const (
	sectorSize      = 512
	reservedSectors = 32
	numFATs         = 2
	minClusters     = 65525 + 16 // FAT32 requires more than 65524 clusters
	entrySize       = 32
	endOfChain      = 0x0FFFFFFF
	attrReadOnly    = 0x01
	attrVolumeID    = 0x08
	attrDirectory   = 0x10
	attrArchive     = 0x20
	attrLFN         = 0x0F
	// 1980-01-01 00:00, the FAT epoch, keeps images byte-for-byte reproducible.
	fixedDate = 0x0021
)

// File is one regular file in the image. Exactly one of Data or Source is set.
type File struct {
	// Path is slash-separated and relative, such as "boot/kernel/kernel".
	Path string
	// Data is the file contents for small generated files.
	Data []byte
	// Source is a host file copied into the image.
	Source string
}

type node struct {
	name     string
	dir      bool
	children []*node
	file     File
	size     int64
	cluster  uint32
	clusters uint32
	short    [11]byte
}

// Write creates a new FAT32 image at dest with the given volume label.
func Write(dest, label string, files []File) error {
	if err := validLabel(label); err != nil {
		return err
	}
	root := &node{dir: true}
	for _, f := range files {
		if err := root.add(f); err != nil {
			return err
		}
	}
	if err := root.sizeFiles(); err != nil {
		return err
	}
	// Choose a cluster size: small images stay compact, large payloads keep
	// the FAT small.
	clusterSize := uint32(sectorSize)
	if root.bytesNeeded(clusterSize, true) > 64<<20 {
		clusterSize = 4096
	}
	needed := root.clustersNeeded(clusterSize, true)
	clusters := max(uint32(minClusters), needed+16)
	fatSectors := (uint64(clusters)+2)*4/sectorSize + 1
	spc := clusterSize / sectorSize
	totalSectors := uint64(reservedSectors) + numFATs*fatSectors + uint64(clusters)*uint64(spc)
	if totalSectors > 0xFFFFFFFF {
		return fmt.Errorf("image too large for FAT32")
	}
	fatTable := make([]uint32, clusters+2)
	fatTable[0], fatTable[1] = 0x0FFFFFF8, endOfChain
	next := uint32(2)
	// Allocate the root directory first so it starts at cluster 2.
	var allocate func(n *node)
	allocate = func(n *node) {
		if n.clusters > 0 {
			n.cluster = next
			for i := uint32(0); i < n.clusters; i++ {
				c := next + i
				if i == n.clusters-1 {
					fatTable[c] = endOfChain
				} else {
					fatTable[c] = c + 1
				}
			}
			next += n.clusters
		}
		for _, c := range n.children {
			allocate(c)
		}
	}
	root.assign(clusterSize, true)
	allocate(root)

	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Close()
			_ = os.Remove(dest)
		}
	}()
	if err = out.Truncate(int64(totalSectors * sectorSize)); err != nil {
		return err
	}
	serial := sha256.Sum256([]byte(label))
	boot := bootSector(label, spc, uint32(totalSectors), uint32(fatSectors), binary.LittleEndian.Uint32(serial[:4]))
	info := fsInfo(clusters - (next - 2))
	for _, s := range []struct {
		sector int64
		data   []byte
	}{{0, boot}, {1, info}, {6, boot}, {7, info}} {
		if _, err = out.WriteAt(s.data, s.sector*sectorSize); err != nil {
			return err
		}
	}
	fatBytes := make([]byte, fatSectors*sectorSize)
	for i, v := range fatTable {
		binary.LittleEndian.PutUint32(fatBytes[i*4:], v)
	}
	for i := uint64(0); i < numFATs; i++ {
		if _, err = out.WriteAt(fatBytes, int64((reservedSectors+i*fatSectors)*sectorSize)); err != nil {
			return err
		}
	}
	dataStart := int64((reservedSectors + numFATs*fatSectors) * sectorSize)
	offset := func(cluster uint32) int64 { return dataStart + int64(cluster-2)*int64(clusterSize) }
	var emit func(n, parent *node) error
	emit = func(n, parent *node) error {
		if n.dir {
			b := n.directory(parent, label)
			if _, err := out.WriteAt(b, offset(n.cluster)); err != nil {
				return err
			}
			for _, c := range n.children {
				if err := emit(c, n); err != nil {
					return err
				}
			}
			return nil
		}
		if n.size == 0 {
			return nil
		}
		if n.file.Source == "" {
			_, err := out.WriteAt(n.file.Data, offset(n.cluster))
			return err
		}
		in, err := os.Open(n.file.Source)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		w := io.NewOffsetWriter(out, offset(n.cluster))
		copied, err := io.Copy(w, io.LimitReader(in, n.size+1))
		if err != nil {
			return err
		}
		if copied != n.size {
			return fmt.Errorf("%s changed size while copying", n.file.Source)
		}
		return nil
	}
	if err = emit(root, nil); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func validLabel(label string) error {
	if label == "" || len(label) > 11 {
		return fmt.Errorf("volume label must be 1 to 11 characters")
	}
	for _, c := range label {
		if !shortChar(c) {
			return fmt.Errorf("volume label must use A-Z, 0-9, _ or -")
		}
	}
	return nil
}

// shortChar reports whether c may appear in a volume label or 8.3 name
// without a long file name.
func shortChar(c rune) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func (n *node) add(entry File) error {
	if entry.Data != nil && entry.Source != "" {
		return fmt.Errorf("%s: set only one of Data or Source", entry.Path)
	}
	clean := path.Clean(entry.Path)
	if entry.Path == "" || clean != entry.Path || path.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return fmt.Errorf("unsafe image path %q", entry.Path)
	}
	parts := strings.Split(clean, "/")
	cur := n
	for i, part := range parts {
		if len(part) > 255 || strings.ContainsAny(part, "\\:*?\"<>|\x00") || strings.TrimRight(part, ". ") != part {
			return fmt.Errorf("unsupported FAT file name %q", part)
		}
		var child *node
		for _, c := range cur.children {
			if strings.EqualFold(c.name, part) {
				child = c
			}
		}
		last := i == len(parts)-1
		if child == nil {
			child = &node{name: part, dir: !last}
			cur.children = append(cur.children, child)
		} else if last || !child.dir {
			return fmt.Errorf("duplicate image path %q", entry.Path)
		}
		if last {
			child.file = entry
		}
		cur = child
	}
	return nil
}

func (n *node) sizeFiles() error {
	slices.SortFunc(n.children, func(a, b *node) int { return strings.Compare(a.name, b.name) })
	for _, child := range n.children {
		if child.dir {
			if err := child.sizeFiles(); err != nil {
				return err
			}
			continue
		}
		if child.file.Source == "" {
			child.size = int64(len(child.file.Data))
			continue
		}
		info, err := os.Stat(child.file.Source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", child.file.Source)
		}
		if info.Size() > 0xFFFFFFFF {
			return fmt.Errorf("%s exceeds the FAT32 file size limit", child.file.Source)
		}
		child.size = info.Size()
	}
	return nil
}

// entries counts the directory entries n needs, including long names.
func (n *node) entries(root bool) int {
	count := 2 // . and ..
	if root {
		count = 1 // volume label
	}
	for _, c := range n.children {
		count += 1 + lfnCount(c.name)
	}
	return count
}

func (n *node) ownClusters(clusterSize uint32, root bool) uint32 {
	if n.dir {
		return max(1, uint32((n.entries(root)*entrySize+int(clusterSize)-1)/int(clusterSize)))
	}
	return uint32((n.size + int64(clusterSize) - 1) / int64(clusterSize))
}

func (n *node) clustersNeeded(clusterSize uint32, root bool) uint32 {
	total := n.ownClusters(clusterSize, root)
	for _, c := range n.children {
		total += c.clustersNeeded(clusterSize, false)
	}
	return total
}

func (n *node) bytesNeeded(clusterSize uint32, root bool) uint64 {
	return uint64(n.clustersNeeded(clusterSize, root)) * uint64(clusterSize)
}

func (n *node) assign(clusterSize uint32, root bool) {
	n.clusters = n.ownClusters(clusterSize, root)
	used := map[string]bool{}
	for i, c := range n.children {
		c.short = shortName(c.name, i, used)
		c.assign(clusterSize, false)
	}
}

func needsLFN(name string) bool {
	base, ext, _ := strings.Cut(name, ".")
	if strings.Contains(ext, ".") || len(base) == 0 || len(base) > 8 || len(ext) > 3 {
		return true
	}
	for _, c := range name {
		if !shortChar(c) && c != '.' {
			return true
		}
	}
	return false
}

func lfnCount(name string) int {
	if !needsLFN(name) {
		return 0
	}
	return (len(utf16.Encode([]rune(name))) + 12) / 13
}

func shortName(name string, index int, used map[string]bool) [11]byte {
	var short [11]byte
	for i := range short {
		short[i] = ' '
	}
	if !needsLFN(name) {
		base, ext, _ := strings.Cut(name, ".")
		copy(short[:], base)
		copy(short[8:], ext)
		used[string(short[:])] = true
		return short
	}
	sanitize := func(v string) string {
		var b strings.Builder
		for _, c := range strings.ToUpper(v) {
			if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
				b.WriteRune(c)
			}
		}
		return b.String()
	}
	base, ext := name, ""
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		base, ext = name[:i], name[i+1:]
	}
	cleanBase, cleanExt := sanitize(base), sanitize(ext)
	if len(cleanExt) > 3 {
		cleanExt = cleanExt[:3]
	}
	for n := index + 1; ; n++ {
		tail := fmt.Sprintf("~%d", n)
		head := cleanBase
		if len(head) > 8-len(tail) {
			head = head[:8-len(tail)]
		}
		for i := range short {
			short[i] = ' '
		}
		copy(short[:], head+tail)
		copy(short[8:], cleanExt)
		if !used[string(short[:])] {
			used[string(short[:])] = true
			return short
		}
	}
}

func checksum(short [11]byte) byte {
	var sum byte
	for _, c := range short {
		sum = (sum&1)<<7 + sum>>1 + c
	}
	return sum
}

func dirEntry(name [11]byte, attr byte, cluster uint32, size uint32) []byte {
	e := make([]byte, entrySize)
	copy(e, name[:])
	e[11] = attr
	binary.LittleEndian.PutUint16(e[16:], fixedDate)
	binary.LittleEndian.PutUint16(e[18:], fixedDate)
	binary.LittleEndian.PutUint16(e[20:], uint16(cluster>>16))
	binary.LittleEndian.PutUint16(e[24:], fixedDate)
	binary.LittleEndian.PutUint16(e[26:], uint16(cluster))
	binary.LittleEndian.PutUint32(e[28:], size)
	return e
}

func lfnEntries(name string, short [11]byte) []byte {
	units := utf16.Encode([]rune(name))
	count := (len(units) + 12) / 13
	padded := make([]uint16, count*13)
	for i := range padded {
		switch {
		case i < len(units):
			padded[i] = units[i]
		case i == len(units):
			padded[i] = 0
		default:
			padded[i] = 0xFFFF
		}
	}
	sum := checksum(short)
	out := []byte{}
	for seq := count; seq >= 1; seq-- {
		e := make([]byte, entrySize)
		e[0] = byte(seq)
		if seq == count {
			e[0] |= 0x40
		}
		e[11] = attrLFN
		e[13] = sum
		chunk := padded[(seq-1)*13 : seq*13]
		positions := []int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
		for i, p := range positions {
			binary.LittleEndian.PutUint16(e[p:], chunk[i])
		}
		out = append(out, e...)
	}
	return out
}

func (n *node) directory(parent *node, label string) []byte {
	buf := []byte{}
	if parent == nil {
		var l [11]byte
		for i := range l {
			l[i] = ' '
		}
		copy(l[:], label)
		buf = append(buf, dirEntry(l, attrVolumeID, 0, 0)...)
	} else {
		dot := [11]byte{'.', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' '}
		dotdot := [11]byte{'.', '.', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' '}
		buf = append(buf, dirEntry(dot, attrDirectory, n.cluster, 0)...)
		parentCluster := parent.cluster
		if parentCluster == 2 { // the root directory is cluster 0 in ".."
			parentCluster = 0
		}
		buf = append(buf, dirEntry(dotdot, attrDirectory, parentCluster, 0)...)
	}
	for _, c := range n.children {
		if needsLFN(c.name) {
			buf = append(buf, lfnEntries(c.name, c.short)...)
		}
		if c.dir {
			buf = append(buf, dirEntry(c.short, attrDirectory, c.cluster, 0)...)
		} else {
			cluster := c.cluster
			if c.size == 0 {
				cluster = 0
			}
			buf = append(buf, dirEntry(c.short, attrArchive|attrReadOnly, cluster, uint32(c.size))...)
		}
	}
	return buf
}

func bootSector(label string, spc, totalSectors, fatSectors, serial uint32) []byte {
	buf := make([]byte, sectorSize)
	copy(buf, []byte{0xEB, 0x58, 0x90})
	copy(buf[3:], "VMLAB   ")
	binary.LittleEndian.PutUint16(buf[11:], sectorSize)
	buf[13] = byte(spc)
	binary.LittleEndian.PutUint16(buf[14:], reservedSectors)
	buf[16] = numFATs
	buf[21] = 0xF8
	binary.LittleEndian.PutUint16(buf[24:], 63)
	binary.LittleEndian.PutUint16(buf[26:], 255)
	binary.LittleEndian.PutUint32(buf[32:], totalSectors)
	binary.LittleEndian.PutUint32(buf[36:], fatSectors)
	binary.LittleEndian.PutUint32(buf[44:], 2) // root cluster
	binary.LittleEndian.PutUint16(buf[48:], 1) // FSInfo sector
	binary.LittleEndian.PutUint16(buf[50:], 6) // backup boot sector
	buf[64] = 0x80
	buf[66] = 0x29
	binary.LittleEndian.PutUint32(buf[67:], serial)
	l := []byte("           ")
	copy(l, label)
	copy(buf[71:], l)
	copy(buf[82:], "FAT32   ")
	buf[510], buf[511] = 0x55, 0xAA
	return buf
}

func fsInfo(free uint32) []byte {
	b := make([]byte, sectorSize)
	binary.LittleEndian.PutUint32(b[0:], 0x41615252)
	binary.LittleEndian.PutUint32(b[484:], 0x61417272)
	binary.LittleEndian.PutUint32(b[488:], free)
	binary.LittleEndian.PutUint32(b[492:], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(b[508:], 0xAA550000)
	return b
}
