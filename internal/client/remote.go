package client

import (
	"fmt"
	"net/netip"
	"strings"

	"bhyve-automation-go/internal/model"
)

func RemoteArgs(verb string, vm model.VM, identity string, recursive bool, operands []string) (string, []string, error) {
	if vm.Phase != model.Running {
		return "", nil, fmt.Errorf("VM is not running")
	}
	addr, e := netip.ParseAddr(vm.Address)
	if e != nil || !addr.Is4() {
		return "", nil, fmt.Errorf("invalid VM address")
	}
	args := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3"}
	if identity != "" {
		args = append(args, "-i", identity)
	}
	host := "root@" + vm.Address
	if verb == "ssh" {
		return "/usr/bin/ssh", append(append(args, "--", host), operands...), nil
	}
	if len(operands) != 2 {
		return "", nil, fmt.Errorf("copy requires source and destination")
	}
	if recursive {
		args = append(args, "-r")
	}
	args = append(args, "--")
	local := func(s string) string {
		if !strings.HasPrefix(s, "/") {
			return "./" + s
		}
		return s
	}
	switch verb {
	case "push":
		args = append(args, local(operands[0]), host+":"+operands[1])
	case "pull":
		args = append(args, host+":"+operands[0], local(operands[1]))
	default:
		return "", nil, fmt.Errorf("unknown remote action")
	}
	return "/usr/bin/scp", args, nil
}
