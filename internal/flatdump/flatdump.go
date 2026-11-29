// Package flatdump reassembles makedumpfile's flattened format, which QEMU
// before 8.2 writes for kdump-compressed guest memory dumps, into the
// seekable kdump file that crash(8) reads, as "makedumpfile -R" does.
package flatdump

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const (
	signature  = "makedumpfile"
	headerSize = 4096
	maxRecord  = 1 << 30
)

// Is reports whether the file starts with the flattened-format signature.
func Is(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, len(signature))
	if _, err = io.ReadFull(f, b); err != nil {
		return false, nil
	}
	return string(b) == signature, nil
}

// Reassemble writes the flattened dump in src as a regular file at dest. Each
// record chooses its own offset, so the output may not extend past limit:
// otherwise a few scattered records could claim a huge sparse file, or
// allocate a block on disk for every byte of input.
func Reassemble(src, dest string, limit int64) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	header := make([]byte, headerSize)
	if _, err = io.ReadFull(in, header); err != nil {
		return fmt.Errorf("flattened dump header: %w", err)
	}
	if !bytes.HasPrefix(header, []byte(signature)) || binary.BigEndian.Uint64(header[16:]) != 1 {
		return fmt.Errorf("%s is not a flattened kdump", src)
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(dest)
		}
	}()
	record := make([]byte, 16)
	for {
		if _, err = io.ReadFull(in, record); err != nil {
			return fmt.Errorf("truncated flattened dump: %w", err)
		}
		offset := int64(binary.BigEndian.Uint64(record))
		size := int64(binary.BigEndian.Uint64(record[8:]))
		if offset == -1 && size == -1 {
			return out.Sync()
		}
		if offset < 0 || size < 0 || size > maxRecord {
			return fmt.Errorf("invalid flattened dump record at offset %d size %d", offset, size)
		}
		if offset > limit-size {
			return fmt.Errorf("flattened dump record at offset %d size %d ends past the %d-byte limit", offset, size, limit)
		}
		if _, err = io.Copy(io.NewOffsetWriter(out, offset), io.LimitReader(in, size)); err != nil {
			return err
		}
	}
}
