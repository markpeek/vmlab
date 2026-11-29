package console

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// MaxLog bounds serial.log. A guest that prints in a loop would otherwise
// fill the runtime directory, which on Linux is tmpfs in host memory. When
// the log reaches MaxLog it moves to serial.log.1, replacing the previous
// one, so a VM's serial output takes at most twice MaxLog.
const MaxLog = 16 << 20

// rotatingLog appends to a file and rotates it at max bytes.
type rotatingLog struct {
	path string
	max  int64
	f    *os.File
	size int64
}

func openRotatingLog(path string, max int64) (*rotatingLog, error) {
	l := &rotatingLog{path: path, max: max}
	if e := l.open(); e != nil {
		return nil, e
	}
	return l, nil
}

func (l *rotatingLog) open() error {
	f, e := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|unix.O_NOFOLLOW, 0640)
	if e != nil {
		return e
	}
	info, e := f.Stat()
	if e != nil {
		_ = f.Close()
		return e
	}
	l.f, l.size = f, info.Size()
	return nil
}

// Write keeps each write whole in one file, rotating first if it would not
// fit; a single write larger than max is cut to its last max bytes.
func (l *rotatingLog) Write(p []byte) (int, error) {
	n := len(p)
	if int64(len(p)) > l.max {
		p = p[int64(len(p))-l.max:]
	}
	if l.size > 0 && l.size+int64(len(p)) > l.max {
		if e := l.rotate(); e != nil {
			return 0, e
		}
	}
	written, e := l.f.Write(p)
	l.size += int64(written)
	if e != nil {
		return written, e
	}
	return n, nil
}

func (l *rotatingLog) rotate() error {
	if e := l.f.Close(); e != nil {
		return e
	}
	if e := os.Rename(l.path, l.path+".1"); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	return l.open()
}

func (l *rotatingLog) Close() error { return l.f.Close() }
