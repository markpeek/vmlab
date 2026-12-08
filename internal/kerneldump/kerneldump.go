// Package kerneldump reads and clears FreeBSD kernel dumps on a raw dump
// device, as savecore(8) does, so a host without FreeBSD tools can collect a
// FreeBSD guest's crash dump.
//
// A dump occupies the end of the device: a leading header, an optional
// encryption key, the dump data, and a trailing copy of the header in the
// last sector. Header fields are big-endian. The parser accepts a dump only
// when the header magic, version and parity are valid and the leading and
// trailing headers are identical, which also proves the computed offsets.
package kerneldump

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	HeaderSize   = 512
	MagicDump    = "FreeBSD Kernel Dump"
	MagicText    = "FreeBSD Text Dump"
	MagicCleared = "Cleared Kernel Dump"
	Version      = 4
	maxBlockSize = 1 << 20
	compressNone = 0
	compressGzip = 1
	compressZstd = 2
	// Offsets in struct kerneldumpheader from <sys/kerneldump.h>.
	magicLength   = 20
	offArch       = 20
	offVersion    = 32
	offArchVer    = 36
	offLength     = 40
	offTime       = 48
	offKeySize    = 56
	offBlockSize  = 60
	offHostname   = 64
	offVersionStr = 128
	offPanic      = 320
	offCompress   = 495
	offExtent     = 496
	offParity     = 508
)

// Header is a decoded struct kerneldumpheader (version 4).
type Header struct {
	Magic         string
	Architecture  string
	Version       uint32
	ArchVersion   uint32
	DumpLength    uint64
	DumpExtent    uint64
	DumpTime      uint64
	KeySize       uint32
	BlockSize     uint32
	Compression   uint8
	Hostname      string
	VersionString string
	PanicString   string
	Parity        uint32
}

func cstring(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// Parity is the XOR of the header's 32-bit words; a valid header XORs to 0.
func Parity(b []byte) uint32 {
	var p uint32
	for i := 0; i+4 <= len(b); i += 4 {
		p ^= binary.BigEndian.Uint32(b[i:])
	}
	return p
}

// Parse decodes one 512-byte header without judging whether it is valid.
func Parse(data []byte) (Header, error) {
	if len(data) != HeaderSize {
		return Header{}, fmt.Errorf("kernel dump header must be %d bytes", HeaderSize)
	}
	be := binary.BigEndian
	return Header{
		Magic:         cstring(data[:magicLength]),
		Architecture:  cstring(data[offArch:offVersion]),
		Version:       be.Uint32(data[offVersion:]),
		ArchVersion:   be.Uint32(data[offArchVer:]),
		DumpLength:    be.Uint64(data[offLength:]),
		DumpExtent:    be.Uint64(data[offExtent:]),
		DumpTime:      be.Uint64(data[offTime:]),
		KeySize:       be.Uint32(data[offKeySize:]),
		BlockSize:     be.Uint32(data[offBlockSize:]),
		Compression:   data[offCompress],
		Hostname:      cstring(data[offHostname:offVersionStr]),
		VersionString: cstring(data[offVersionStr:offPanic]),
		PanicString:   cstring(data[offPanic:offCompress]),
		Parity:        be.Uint32(data[offParity:]),
	}, nil
}

// Dump locates a verified dump on a device.
type Dump struct {
	Header Header
	// Trailer is the offset of the trailing header; Data and Extent locate
	// the dump bytes.
	Trailer int64
	Data    int64
	Extent  int64
}

// ErrNoDump reports a device without an uncleared kernel dump.
var ErrNoDump = fmt.Errorf("no kernel dump on device")

// Locate finds and verifies the dump at the end of a device of the given size.
func Locate(r io.ReaderAt, size int64) (Dump, error) {
	last := ErrNoDump
	// The trailer is in the device's last sector; try common sector sizes.
	for _, sector := range []int64{512, 4096} {
		if size < 2*sector {
			continue
		}
		d, err := locateSector(r, size, sector)
		if err == nil {
			return d, nil
		}
		if err != ErrNoDump {
			last = err
		}
	}
	return Dump{}, last
}

func locateSector(r io.ReaderAt, size, sector int64) (Dump, error) {
	trailer := size - sector
	raw := make([]byte, HeaderSize)
	if _, err := r.ReadAt(raw, trailer); err != nil {
		return Dump{}, err
	}
	parsed, err := Parse(raw)
	if err != nil {
		return Dump{}, err
	}
	if parsed.Magic != MagicDump && parsed.Magic != MagicText {
		return Dump{}, ErrNoDump
	}
	if Parity(raw) != 0 {
		return Dump{}, fmt.Errorf("kernel dump trailer parity mismatch")
	}
	if parsed.Version != Version {
		return Dump{}, fmt.Errorf("unsupported kernel dump version %d", parsed.Version)
	}
	if int64(parsed.BlockSize) != sector || parsed.BlockSize&(parsed.BlockSize-1) != 0 || parsed.BlockSize > maxBlockSize {
		return Dump{}, fmt.Errorf("kernel dump block size %d does not match sector %d", parsed.BlockSize, sector)
	}
	if parsed.KeySize != 0 {
		return Dump{}, fmt.Errorf("encrypted kernel dumps are not supported")
	}
	extent := parsed.DumpExtent
	if extent == 0 {
		extent = parsed.DumpLength
	}
	if extent == 0 || extent > uint64(size) {
		return Dump{}, fmt.Errorf("kernel dump extent %d exceeds device", extent)
	}
	leader := trailer - int64(extent) - int64(parsed.KeySize) - sector
	if leader < 0 {
		return Dump{}, fmt.Errorf("kernel dump extends before device start")
	}
	lb := make([]byte, HeaderSize)
	if _, err = r.ReadAt(lb, leader); err != nil {
		return Dump{}, err
	}
	if !bytes.Equal(lb, raw) {
		return Dump{}, fmt.Errorf("kernel dump leading and trailing headers differ")
	}
	return Dump{
		Header:  parsed,
		Trailer: trailer,
		Data:    leader + sector + int64(parsed.KeySize),
		Extent:  int64(extent),
	}, nil
}

func deviceSize(f *os.File) (int64, error) {
	n, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return n, err
}

func nextIndex(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		for _, p := range []string{"vmcore.", "info.", "textdump.tar."} {
			rest, ok := strings.CutPrefix(e.Name(), p)
			if !ok {
				continue
			}
			digits, _, _ := strings.Cut(rest, ".")
			if i, err := strconv.Atoi(digits); err == nil && i >= n {
				n = i + 1
			}
		}
	}
	return n, nil
}

// Extract copies a verified dump from device into dir as vmcore.N (or
// textdump.tar.N) with a savecore-style info.N, leaving the device unchanged.
func Extract(device, dir string) (core, info string, err error) {
	f, err := os.Open(device)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()
	size, err := deviceSize(f)
	if err != nil {
		return "", "", err
	}
	d, err := Locate(f, size)
	if err != nil {
		return "", "", err
	}
	index, err := nextIndex(dir)
	if err != nil {
		return "", "", err
	}
	name := fmt.Sprintf("vmcore.%d", index)
	if d.Header.Magic == MagicText {
		name = fmt.Sprintf("textdump.tar.%d", index)
	}
	switch d.Header.Compression {
	case compressGzip:
		name += ".gz"
	case compressNone:
	case compressZstd:
		name += ".zst"
	default:
		return "", "", fmt.Errorf("unknown kernel dump compression %d", d.Header.Compression)
	}
	core = filepath.Join(dir, name)
	info = filepath.Join(dir, fmt.Sprintf("info.%d", index))
	out, err := os.OpenFile(core, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return "", "", err
	}
	_, copyErr := io.Copy(out, io.NewSectionReader(f, d.Data, d.Extent))
	if copyErr == nil {
		copyErr = out.Sync()
	}
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(core)
		return "", "", copyErr
	}
	if err = os.WriteFile(info, []byte(d.Info(device)), 0640); err != nil {
		_ = os.Remove(core)
		return "", "", err
	}
	return core, info, nil
}

// Info renders the header like savecore's info file. The guest wrote every
// string in the header, so each is filtered: it can't drive a terminal, and
// can't add a line that passes for one of the real ones, such as a second
// "Dump Status".
func (d Dump) Info(device string) string {
	h := d.Header
	compression := map[uint8]string{compressNone: "none", compressGzip: "gzip", compressZstd: "zstd"}[h.Compression]
	return fmt.Sprintf("Dump header from device %s\n  Architecture: %s\n  Architecture Version: %d\n  Dump Length: %d\n  Blocksize: %d\n  Compression: %s\n  Dumptime: %s\n  Hostname: %s\n  Magic: %s\n  Version String: %s  Panic String: %s\n  Dump Parity: %d\n  Bounds: 0\n  Dump Status: good\n",
		device, printable(h.Architecture), h.ArchVersion, h.DumpLength, h.BlockSize, compression,
		time.Unix(int64(h.DumpTime), 0).UTC().Format(time.RFC1123), printable(h.Hostname), printable(h.Magic),
		versionText(h.VersionString), printable(h.PanicString), h.Parity)
}

// printable replaces anything but printable UTF-8 with '?', newlines
// included.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || r != ' ' && !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}

// versionText keeps the version string's lines, as savecore does, but indents
// every line after the first by four spaces, as the kernel's own second line
// is, so none can pass for a field of the info file. It ends with a newline.
func versionText(s string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, line := range lines {
		line = printable(line)
		if i > 0 && !strings.HasPrefix(line, "    ") {
			line = "    " + line
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n") + "\n"
}

// Clear marks the dump on device as collected, as savecore -c does, by
// replacing the trailing header's magic.
func Clear(device string) error {
	f, err := os.OpenFile(device, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	size, err := deviceSize(f)
	if err != nil {
		return err
	}
	d, err := Locate(f, size)
	if err != nil {
		return err
	}
	magic := make([]byte, magicLength)
	copy(magic, MagicCleared)
	if _, err = f.WriteAt(magic, d.Trailer); err != nil {
		return err
	}
	return f.Sync()
}
