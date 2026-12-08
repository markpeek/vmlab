package controller

import (
	"fmt"
	"net"
	"net/netip"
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

// outboundTapOffset pairs lab tapN with outbound tap(N+16384): no
// allocation, no record, and no lab address used, since a VM's lab
// address follows its lab tap's unit. Lab units stay below 4096
// (firstFree), so outbound units stay within FreeBSD's IF_MAXUNIT, 32767.
const outboundTapOffset = 16384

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
	case c.Config.Outbound == config.OutboundSlirp && (vm.Hypervisor() != config.Bhyve || vm.Emulated):
		return fmt.Errorf("outbound network by slirp needs a guest on bhyve; emulated guests can't have it")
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

// outboundTap names vm's tap on outbound_bridge, derived from its lab tap.
func outboundTap(vm model.VM) string {
	unit, ok := tapUnit(vm.Tap)
	if !ok {
		return ""
	}
	return fmt.Sprintf("tap%d", uint32(unit)+outboundTapOffset)
}

// bridgedOutbound reports whether vm's outbound NIC is a tap on
// outbound_bridge: the host is in bridge mode and vm asked for outbound.
func (c *Controller) bridgedOutbound(vm model.VM) bool {
	return c.Config.Outbound == config.OutboundBridge && vm.Network == model.NetworkOutbound && outboundTap(vm) != ""
}

// missingBridge is the error for an outbound bridge that doesn't exist:
// vmlab never creates it, since a guest would get nothing without the
// administrator's DHCP and NAT.
func missingBridge(bridge string) error {
	return fmt.Errorf("outbound bridge %s doesn't exist; create it with your DHCP and NAT (user guide 12.6), or move the VM to the lab network with vm set --network lab", bridge)
}

// attachNetwork ensures vm's taps for a start: the lab tap, and in bridge
// mode the outbound tap. It releases an outbound tap vm no longer uses, as
// after a switch to slirp. It returns the taps it created, for the start
// to remove if it fails.
func (c *Controller) attachNetwork(vm model.VM) (created []string, err error) {
	createdTap, err := c.platform.network(vm, vm.Tap, c.Config.Bridge, true)
	if err != nil {
		return nil, err
	}
	if createdTap {
		created = append(created, vm.Tap)
	}
	// On failure, destroy the lab tap made here: the caller only cleans up
	// taps it was given.
	if !c.bridgedOutbound(vm) {
		err = c.releaseOutboundTap(vm)
	} else {
		tap := outboundTap(vm)
		if createdTap, err = c.platform.network(vm, tap, c.Config.OutboundBridge, false); err == nil && createdTap {
			created = append(created, tap)
		}
	}
	if err != nil {
		for _, t := range created {
			_ = c.platform.destroyTap(t)
		}
		return nil, err
	}
	return created, nil
}

// releaseOutboundTap destroys vm's outbound tap if it has one and owns it.
func (c *Controller) releaseOutboundTap(vm model.VM) error {
	tap := outboundTap(vm)
	if tap == "" {
		return nil
	}
	return c.platform.releaseTap(vm, tap, c.Config.OutboundBridge)
}

// releaseTaps destroys vm's lab and outbound taps where vm owns them.
func (c *Controller) releaseTaps(vm model.VM) error {
	if err := c.platform.releaseTap(vm, vm.Tap, c.Config.Bridge); err != nil {
		return err
	}
	return c.releaseOutboundTap(vm)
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
// may use it. Slirp fails without bhyve's slirp helper; bridge mode fails
// without its bridge, which only bridge mode checks. Both WARN until the
// administrator states the host is blocked (outbound_host_blocked), or when
// they have but pf isn't enabled.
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
	mode := c.Config.Outbound
	if mode == config.OutboundBridge {
		mode += " " + c.Config.OutboundBridge
	}
	check.Detail = fmt.Sprintf("%s for VMs created with --network outbound, allowed for %s", mode, who)
	var warnings []string
	if unknown := c.outboundAllow.Unresolved(); len(unknown) > 0 {
		warnings = append(warnings, fmt.Sprintf("outbound_allow names %s, which don't resolve and so allow nobody", strings.Join(unknown, ", ")))
	}
	switch c.Config.Outbound {
	case config.OutboundBridge:
		if c.Config.DryRun {
			break
		}
		problem, warning := c.outboundBridgeState()
		if problem != "" {
			check.OK, check.Detail = false, problem
			return check
		}
		warnings = append(warnings, warning...)
	case config.OutboundSlirp:
		if _, err := os.Stat(slirpHelper); err != nil && !c.Config.DryRun {
			check.OK, check.Detail = false, fmt.Sprintf("%s is missing; slirp needs FreeBSD 15.1 or later", slirpHelper)
			return check
		}
	}
	switch {
	case !c.Config.OutboundHostBlocked:
		warnings = append(warnings, "outbound guests can reach the host's own services, such as sshd: add the firewall rules from the user guide (12.6), then set outbound_host_blocked = true")
	case c.Config.DryRun || c.platform.name() != model.FreeBSD:
	default:
		if out, err := c.run("/sbin/pfctl", "-si"); err != nil || !strings.Contains(out, "Status: Enabled") {
			warnings = append(warnings, "outbound_host_blocked is set but pf isn't enabled")
		}
	}
	if len(warnings) > 0 {
		check.Warn = true
		check.Detail += "; " + strings.Join(warnings, "; ")
	}
	return check
}

// outboundBridgeState checks outbound_bridge: a problem when it is
// missing, and warnings when its subnet overlaps lab_cidr or the host
// doesn't forward IPv4, which the administrator's NAT needs. DHCP and NAT
// themselves can't be seen from here.
func (c *Controller) outboundBridgeState() (problem string, warnings []string) {
	bridge := c.Config.OutboundBridge
	iface, err := net.InterfaceByName(bridge)
	if err != nil {
		return fmt.Sprintf("outbound bridge %s doesn't exist; vmlab doesn't create it: set it up with DHCP and NAT (user guide 12.6)", bridge), nil
	}
	lab, labErr := netip.ParsePrefix(c.Config.LabCIDR)
	addrs, _ := iface.Addrs()
	subnets := []string{}
	for _, addr := range addrs {
		n, ok := addr.(*net.IPNet)
		if !ok || n.IP.To4() == nil {
			continue
		}
		prefix, err := netip.ParsePrefix(n.String())
		if err != nil {
			continue
		}
		subnets = append(subnets, prefix.Masked().String())
		if labErr == nil && prefix.Masked().Overlaps(lab) {
			warnings = append(warnings, fmt.Sprintf("%s's subnet %s overlaps lab_cidr %s", bridge, prefix.Masked(), lab))
		}
	}
	if len(subnets) == 0 {
		warnings = append(warnings, fmt.Sprintf("%s has no IPv4 address, so it can't be the guests' gateway", bridge))
	}
	if on, known := c.IPForwarding(); known && !on {
		warnings = append(warnings, "IPv4 forwarding is off, so NAT can't forward guests' traffic (net.inet.ip.forwarding or net.ipv4.ip_forward)")
	}
	return "", warnings
}
