package controller

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io"
	"path"

	"vmlab/internal/model"
)

// GPT partition type GUIDs as stored on disk, where the first three fields
// are little-endian.
var (
	freebsdUFSType = gptType(0x516e7cb6, 0x6ecf, 0x11d6, [8]byte{0x8f, 0xf8, 0x00, 0x02, 0x2d, 0x09, 0x71, 0x2b})
	freebsdZFSType = gptType(0x516e7cba, 0x6ecf, 0x11d6, [8]byte{0x8f, 0xf8, 0x00, 0x02, 0x2d, 0x09, 0x71, 0x2b})
)

func gptType(a uint32, b, c uint16, d [8]byte) []byte {
	g := binary.LittleEndian.AppendUint32(nil, a)
	g = binary.LittleEndian.AppendUint16(g, b)
	g = binary.LittleEndian.AppendUint16(g, c)
	return append(g, d[:]...)
}

// maxGPTEntries bounds the partition array read; GPTs normally have 128.
const maxGPTEntries = 1024

// imageRootFS tells a FreeBSD image's root file system from the partition
// types in its primary GPT, with 512- or 4096-byte sectors: model.RootUFS
// when it has a freebsd-ufs partition, model.RootZFS when it has
// freebsd-zfs and no freebsd-ufs, and "" for anything else, including an
// image without a GPT. Only I/O failures are errors.
func imageRootFS(r io.ReaderAt, size int64) (string, error) {
	for _, sector := range []int64{512, 4096} {
		types, found, err := gptTypes(r, size, sector)
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		ufs, zfs := false, false
		for _, t := range types {
			ufs = ufs || bytes.Equal(t, freebsdUFSType)
			zfs = zfs || bytes.Equal(t, freebsdZFSType)
		}
		switch {
		case ufs:
			return model.RootUFS, nil
		case zfs:
			return model.RootZFS, nil
		}
		return "", nil
	}
	return "", nil
}

// gptTypes reads the partition type GUIDs of the GPT whose header is at
// LBA 1 for the given sector size. found is false when there is no valid
// header there.
func gptTypes(r io.ReaderAt, size, sector int64) (types [][]byte, found bool, err error) {
	if size < 2*sector {
		return nil, false, nil
	}
	header := make([]byte, 92)
	if _, err := r.ReadAt(header, sector); err != nil {
		return nil, false, ioError(err)
	}
	if string(header[:8]) != "EFI PART" {
		return nil, false, nil
	}
	lba := binary.LittleEndian.Uint64(header[72:])
	count := binary.LittleEndian.Uint32(header[80:])
	entrySize := binary.LittleEndian.Uint32(header[84:])
	if lba < 2 || lba > uint64(size/sector) || count == 0 || count > maxGPTEntries || entrySize < 128 || entrySize > 4096 || entrySize%8 != 0 {
		return nil, false, nil
	}
	start := int64(lba) * sector
	length := int64(count) * int64(entrySize)
	if start > size || length > size-start {
		return nil, false, nil
	}
	table := make([]byte, length)
	if _, err := r.ReadAt(table, start); err != nil {
		return nil, false, ioError(err)
	}
	empty := make([]byte, 16)
	for i := int64(0); i < int64(count); i++ {
		t := table[i*int64(entrySize) : i*int64(entrySize)+16]
		if !bytes.Equal(t, empty) {
			types = append(types, t)
		}
	}
	return types, true, nil
}

// ioError drops a short read, which only means the image is too small to
// hold what its header claims.
func ioError(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return nil
	}
	return err
}

// zfsModuleSymbol is the module metadata symbol of FreeBSD's zfs module. A
// kernel built with options ZFS has it in its own symbol table, as GENERIC
// has _mod_metadata_md_ufs for its built-in UFS.
const zfsModuleSymbol = "_mod_metadata_md_zfs"

// kernelHasZFS reports whether a FreeBSD kernel can mount a ZFS root: it
// ships zfs.ko, or has ZFS built in.
func (c *Controller) kernelHasZFS(kern model.Kernel) (bool, error) {
	kernel := ""
	for _, f := range kern.Files {
		if f.Role != "" {
			continue
		}
		// A build tree's modules keep their build paths, such as
		// modules/usr/src/sys/modules/zfs/zfs.ko; the payload installs
		// each in /boot/kernel by its base name.
		switch path.Base(f.Path) {
		case "kernel":
			kernel = c.blob(f.SHA256)
		case "zfs.ko":
			return true, nil
		}
	}
	if kernel == "" {
		return false, nil
	}
	f, err := elf.Open(kernel)
	if err != nil {
		return false, fmt.Errorf("kernel %s: reading its symbols: %w", kern.Name, err)
	}
	defer func() { _ = f.Close() }()
	symbols, err := f.Symbols()
	if err != nil {
		return false, fmt.Errorf("kernel %s: reading its symbols: %w", kern.Name, err)
	}
	for _, s := range symbols {
		if s.Name == zfsModuleSymbol {
			return true, nil
		}
	}
	return false, nil
}
