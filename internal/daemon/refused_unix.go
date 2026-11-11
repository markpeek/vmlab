package daemon

import (
	"errors"
	"syscall"
)

func isRefused(e error) bool { return errors.Is(e, syscall.ECONNREFUSED) }
