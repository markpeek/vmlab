package client

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"vmlab/internal/model"
)

// Remote is how the client connects to a guest.
type Remote struct {
	Identity  string
	Recursive bool
	// Options are KEY=VALUE ssh options from sshOptions.
	Options []string
}

// sshOptions are the ssh options a user may set. They only tune waiting and
// verbosity; none can run a command or change whom ssh trusts.
var sshOptions = []string{"ConnectTimeout", "ConnectionAttempts", "LogLevel", "ServerAliveCountMax", "ServerAliveInterval"}

var sshValueRE = regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)

// guestIsolation keeps a guest, which may be hostile, from reaching the
// user's machine through settings in ~/.ssh/config: no agent or X11
// forwarding, no port forwards, no shared master connection, no proxy and
// no local or remote commands from the config. Command-line options take
// precedence over the config file.
var guestIsolation = []string{
	"ForwardAgent=no", "ForwardX11=no", "ClearAllForwardings=yes",
	"ControlMaster=no", "ControlPath=none", "ProxyCommand=none", "ProxyJump=none",
	"PermitLocalCommand=no", "RemoteCommand=none",
}

func validateSSHOption(option string) error {
	key, value, ok := strings.Cut(option, "=")
	if !ok || !slices.Contains(sshOptions, key) {
		return fmt.Errorf("--ssh-option must be KEY=VALUE with KEY one of %s", strings.Join(sshOptions, ", "))
	}
	if !sshValueRE.MatchString(value) {
		return fmt.Errorf("invalid value for ssh option %s", key)
	}
	return nil
}

func RemoteArgs(verb string, vm model.VM, remote Remote, operands []string) (string, []string, error) {
	if vm.Phase != model.Running {
		return "", nil, fmt.Errorf("VM is not running")
	}
	addr, err := netip.ParseAddr(vm.Address)
	if err != nil || !addr.Is4() {
		return "", nil, fmt.Errorf("invalid VM address")
	}
	args := []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null"}
	for _, option := range guestIsolation {
		args = append(args, "-o", option)
	}
	// ssh uses the first value it sees for an option.
	for _, option := range remote.Options {
		if err := validateSSHOption(option); err != nil {
			return "", nil, err
		}
		args = append(args, "-o", option)
	}
	args = append(args, "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=3")
	if remote.Identity != "" {
		args = append(args, "-i", remote.Identity)
	}
	host := "root@" + vm.Address
	if verb == "ssh" {
		return "/usr/bin/ssh", append(append(args, "--", host), operands...), nil
	}
	if len(operands) != 2 {
		return "", nil, fmt.Errorf("copy requires source and destination")
	}
	if remote.Recursive {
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
	case "pull":
		args = append(args, host+":"+operands[0], local(operands[1]))
	case "push":
		args = append(args, local(operands[0]), host+":"+operands[1])
	default:
		return "", nil, fmt.Errorf("unknown remote action")
	}
	return "/usr/bin/scp", args, nil
}
