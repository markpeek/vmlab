package controller

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
)

// slirpHelper is the process bhyve's slirp backend runs, as user nobody,
// which a host pf rule can single out.
const slirpHelper = "/usr/libexec/bhyve-slirp-helper"

// outboundRequested turns a request's network into a VM's: "" or lab is
// the lab network alone, outbound adds the internet NIC.
func outboundRequested(network string) (bool, error) {
	switch network {
	case "", model.NetworkLab:
		return false, nil
	case model.NetworkOutbound:
		return true, nil
	}
	return false, fmt.Errorf("network must be %s or %s", model.NetworkLab, model.NetworkOutbound)
}

// userName names a user for messages, by name when the database has one.
func userName(uid uint32) string {
	if u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
		return u.Username
	}
	return "uid " + strconv.FormatUint(uint64(uid), 10)
}

// checkOutbound refuses outbound access for vm unless the host offers it,
// the VM can have it, and who is permitted by outbound_allow. who is the
// request's caller at create and vm set, and the VM's owner at start, so a
// VM keeps outbound access only while its owner may have it.
func (c *Controller) checkOutbound(vm model.VM, who peer.Identity) error {
	switch {
	case c.Config.Outbound == config.OutboundNone:
		return fmt.Errorf("outbound network is off on this host (outbound = \"none\")")
	case vm.Hypervisor() != config.Bhyve || vm.Emulated:
		return fmt.Errorf("outbound network needs a guest on bhyve; emulated guests can't have it")
	case !c.outboundAllow.Permits(who):
		return fmt.Errorf("outbound network is not allowed for user %s (outbound_allow)", userName(who.UID))
	}
	return nil
}

// callerIdentity is the request's peer credentials.
func (c *Controller) callerIdentity() (peer.Identity, error) {
	id, ok := peer.FromContext(c.ctx)
	if !ok {
		return id, fmt.Errorf("the caller's identity is unknown, so outbound network can't be checked")
	}
	return id, nil
}

// checkOwnerOutbound is the check at start: the VM's owner, looked up in the
// user database for their groups, must still be allowed.
func (c *Controller) checkOwnerOutbound(vm model.VM) error {
	if vm.Network != model.NetworkOutbound {
		return nil
	}
	if vm.Owner == nil {
		return fmt.Errorf("VM %s has outbound network but no recorded owner to check it for", vm.Name)
	}
	if err := c.checkOutbound(vm, peer.Identity{UID: vm.Owner.UID, Partial: true}); err != nil {
		return fmt.Errorf("VM %s: %w; to start it without outbound network, run vm set %s --network lab", vm.Name, err, vm.Name)
	}
	return nil
}

// outboundMAC is the outbound NIC's address: the lab MAC with 01 for 00 in
// its fourth octet, unique per tap like the lab MAC.
func outboundMAC(vm model.VM) string {
	parts := strings.Split(vm.MAC, ":")
	if len(parts) != 6 {
		return ""
	}
	parts[3] = "01"
	return strings.Join(parts, ":")
}

// networkCapabilities tells the caller what --network can ask for.
func (c *Controller) networkCapabilities() protocol.Network {
	n := protocol.Network{
		Modes: []string{model.NetworkLab},
		Outbound: protocol.OutboundNetwork{
			Mode:        c.Config.Outbound,
			HostBlocked: c.Config.OutboundHostBlocked,
		},
	}
	if c.Config.Outbound == config.OutboundNone {
		return n
	}
	n.Modes = append(n.Modes, model.NetworkOutbound)
	if id, err := c.callerIdentity(); err == nil {
		n.Outbound.Allowed = c.outboundAllow.Permits(id)
	}
	return n
}

// outboundCheck reports the outbound network for doctor: the mode and who
// may use it. It fails without bhyve's slirp helper, and WARNs until the
// administrator states the host is blocked (outbound_host_blocked), or
// when they have but pf isn't enabled.
func (c *Controller) outboundCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{
		Name: "outbound",
		OK:   true,
	}
	if c.Config.Outbound == config.OutboundNone {
		check.Detail = "off (outbound = \"none\")"
		return check
	}
	who := "root only"
	if !c.outboundAllow.Empty() {
		who = strings.Join(c.Config.OutboundAllow, ", ")
	}
	check.Detail = fmt.Sprintf("%s for VMs created with --network outbound, allowed for %s", c.Config.Outbound, who)
	if unknown := c.outboundAllow.Unresolved(); len(unknown) > 0 {
		check.Warn = true
		check.Detail += fmt.Sprintf("; outbound_allow names %s, which don't resolve and so allow nobody", strings.Join(unknown, ", "))
	}
	if _, err := os.Stat(slirpHelper); err != nil && !c.Config.DryRun {
		check.OK, check.Detail = false, fmt.Sprintf("%s is missing; slirp needs FreeBSD 15.1 or later", slirpHelper)
		return check
	}
	switch {
	case !c.Config.OutboundHostBlocked:
		check.Warn = true
		check.Detail += "; slirp guests can reach the host's own services, such as sshd: add the pf rule from the user guide (12.6), then set outbound_host_blocked = true"
	case c.Config.DryRun:
	default:
		if out, err := c.run("/sbin/pfctl", "-si"); err != nil || !strings.Contains(out, "Status: Enabled") {
			check.Warn = true
			check.Detail += "; outbound_host_blocked is set but pf isn't enabled"
		}
	}
	return check
}
