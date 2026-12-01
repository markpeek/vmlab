package controller

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strings"

	"vmlab/internal/protocol"
)

// testedRanges are subnets FreeBSD's network tests configure in guests,
// and slirp's: a lab subnet overlapping one gives a guest running those
// tests conflicting routes.
var testedRanges = []struct {
	prefix netip.Prefix
	user   string
}{
	{netip.MustParsePrefix("10.0.0.0/23"), "FreeBSD's network tests"},
	{netip.MustParsePrefix("10.0.2.0/24"), "slirp (outbound networking)"},
	{netip.MustParsePrefix("192.0.2.0/24"), "FreeBSD's network tests (TEST-NET-1)"},
	{netip.MustParsePrefix("198.18.0.0/15"), "FreeBSD's network tests"},
	{netip.MustParsePrefix("198.51.100.0/24"), "FreeBSD's network tests (TEST-NET-2)"},
	{netip.MustParsePrefix("203.0.113.0/24"), "FreeBSD's network tests (TEST-NET-3)"},
}

// labCIDRCheck warns when lab_cidr overlaps a subnet guests' tests or
// slirp use.
func (c *Controller) labCIDRCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{
		Name:   "lab-cidr",
		OK:     true,
		Detail: c.Config.LabCIDR,
	}
	lab, err := netip.ParsePrefix(c.Config.LabCIDR)
	if err != nil {
		check.OK, check.Detail = false, err.Error()
		return check
	}
	var overlaps []string
	for _, r := range testedRanges {
		if lab.Overlaps(r.prefix) {
			overlaps = append(overlaps, fmt.Sprintf("%s, which %s use", r.prefix, r.user))
		}
	}
	if len(overlaps) > 0 {
		check.Warn = true
		check.Detail = fmt.Sprintf("%s overlaps %s; guests using those addresses get conflicting routes. Move it, for example to the default 10.231.0.0/24 (user guide: Changing lab_cidr)", c.Config.LabCIDR, strings.Join(overlaps, "; "))
	}
	return check
}

// labBridgeCheck warns when the lab bridge exists without the gateway
// address of lab_cidr: vmlab assigns it only to a bridge it creates, so a
// bridge made at boot keeps an old address after lab_cidr changes.
func (c *Controller) labBridgeCheck() protocol.DoctorCheck {
	check := protocol.DoctorCheck{
		Name: "lab-bridge",
		OK:   true,
	}
	gateway, err := c.Config.Gateway()
	if err != nil {
		check.OK, check.Detail = false, err.Error()
		return check
	}
	_, bits, _ := strings.Cut(c.Config.LabCIDR, "/")
	want := gateway.String() + "/" + bits
	iface, err := net.InterfaceByName(c.Config.Bridge)
	if err != nil {
		check.Detail = fmt.Sprintf("%s doesn't exist yet; the first start creates it with %s", c.Config.Bridge, want)
		return check
	}
	addrs, err := iface.Addrs()
	if err != nil {
		check.OK, check.Detail = false, err.Error()
		return check
	}
	have := []string{}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.To4() != nil {
			if n.IP.String() == gateway.String() {
				check.Detail = fmt.Sprintf("%s has %s", c.Config.Bridge, want)
				return check
			}
			have = append(have, n.String())
		}
	}
	check.Warn = true
	hint := fmt.Sprintf(`ifconfig_%s="inet %s" in rc.conf`, c.Config.Bridge, want)
	if runtime.GOOS == "linux" {
		hint = "Address=" + want + " in the bridge's systemd-networkd .network file"
	}
	check.Detail = fmt.Sprintf("%s has %v, not %s, so guests can't reach the host; set %s and apply it", c.Config.Bridge, have, want, hint)
	return check
}
