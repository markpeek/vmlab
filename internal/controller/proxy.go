package controller

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

// Guest package access goes through guest_proxy, an HTTP proxy the
// administrator runs on the bridge address. Lab-only guests have no route off
// the lab network and no DNS, so everything here only tells guest programs
// where the proxy is; outbound guests get no proxy settings in SSH sessions. Every setting is rewritten at each start and removed when
// guest_proxy is unset.

// packageProxy is the proxy URL vm's package managers use, or "" when
// there is none: no guest_proxy, or an outbound VM with
// outbound_package_proxy off.
func (c *Controller) packageProxy(vm model.VM) string {
	if vm.Network == model.NetworkOutbound && !c.Config.OutboundPackageProxy {
		return ""
	}
	return c.Config.ProxyURL()
}

// sessionProxy reports whether vm's SSH sessions get the proxy variables.
// Outbound VMs reach the internet directly, and the variables would send
// tests' own connections through the proxy.
func (c *Controller) sessionProxy(vm model.VM) bool {
	return vm.Network != model.NetworkOutbound && c.Config.ProxyURL() != ""
}

// proxySetEnv is the sshd SetEnv line that gives every SSH session, including
// non-interactive `vm ssh` commands, the proxy variables. It is empty when
// vm's sessions get none.
func (c *Controller) proxySetEnv(vm model.VM) string {
	if !c.sessionProxy(vm) {
		return ""
	}
	proxy := c.Config.ProxyURL()
	noProxy := c.Config.NoProxy()
	return fmt.Sprintf("SetEnv http_proxy=%[1]s https_proxy=%[1]s HTTP_PROXY=%[1]s HTTPS_PROXY=%[1]s no_proxy=%[2]s NO_PROXY=%[2]s", proxy, noProxy)
}

// sshdManagedSettings is the managed sshd_config block for FreeBSD guests.
func (c *Controller) sshdManagedSettings(vm model.VM) string {
	if env := c.proxySetEnv(vm); env != "" {
		return sshdSettings + "\n" + env
	}
	return sshdSettings
}

// pkgProxyFile is the pkg repository override written into FreeBSD guests.
const pkgProxyFile = "usr/local/etc/pkg/repos/vmlab-proxy.conf"

var (
	pkgNameRE = regexp.MustCompile(`([A-Za-z0-9_.-]+)\s*[:=]?\s*$`)
	pkgURLRE  = regexp.MustCompile(`(?:^|[\s,{])url\s*[:=]\s*"([^"]*)"`)
	// Repository URLs are copied into the override; refuse anything that
	// could break out of its quotes.
	pkgSafeURLRE = regexp.MustCompile(`^pkg\+https?://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9_${}.:/-]*)?$`)
)

// pkgProxyOverrides returns the override for the repositories defined in
// files, which are given in pkg's load order. pkg looks up "pkg+" URLs as
// SRV records, which needs DNS that lab guests lack, and refuses a "pkg+"
// URL without SRV. Each such repository is therefore pointed at the same URL
// without "pkg+" and with mirror_type "none"; its branch (latest, quarterly)
// and every other setting stay as the guest has them. The result is empty
// when no repository uses SRV.
func pkgProxyOverrides(files []string) string {
	urls := map[string]string{}
	for _, text := range files {
		for name, body := range pkgRepoBlocks(text) {
			if u := pkgURLRE.FindStringSubmatch(body); u != nil {
				urls[name] = u[1]
			}
		}
	}
	names := []string{}
	for name, u := range urls {
		if pkgSafeURLRE.MatchString(u) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# Written by vmlab because guest_proxy is set: pkg can't look up SRV\n# mirrors without DNS. vmlab removes this file when guest_proxy is unset.\n")
	for _, name := range names {
		fmt.Fprintf(&b, "%s: { url: %q, mirror_type: \"none\" }\n", name, strings.TrimPrefix(urls[name], "pkg+"))
	}
	return b.String()
}

// pkgRepoBlocks returns each top-level "NAME: { ... }" block of a pkg
// repository file. Braces inside quoted strings, such as "${ABI}" in URLs,
// and comment lines are skipped.
func pkgRepoBlocks(text string) map[string]string {
	lines := []string{}
	for _, line := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(line); !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "//") {
			lines = append(lines, line)
		}
	}
	text = strings.Join(lines, "\n")
	blocks := map[string]string{}
	depth, start, name, quoted := 0, 0, "", false
	for i := 0; i < len(text); i++ {
		switch ch := text[i]; {
		case ch == '"' && (i == 0 || text[i-1] != '\\'):
			quoted = !quoted
		case quoted:
		case ch == '{':
			if depth == 0 {
				name, start = "", i+1
				if m := pkgNameRE.FindStringSubmatch(text[:i]); m != nil {
					name = m[1]
				}
			}
			depth++
		case ch == '}' && depth > 0:
			depth--
			if depth == 0 && name != "" {
				blocks[name] = text[start:i]
			}
		}
	}
	return blocks
}

// linuxProxyScript is the part of the Linux guest script that configures
// package managers and SSH sessions for guest_proxy, or removes that
// configuration. root prefixes every path; it is empty in guests and a
// temporary directory in tests. The script uses only POSIX sh and awk.
func (c *Controller) linuxProxyScript(vm model.VM, root string) string {
	return c.linuxProxyPrelude(vm, root) + `if [ -d "$R/etc/apt/apt.conf.d" ]; then
	if [ -n "$proxy" ]; then
		printf 'Acquire::http::Proxy "%s";\nAcquire::https::Proxy "%s";\n' "$proxy" "$proxy" | vmlab_put "$R/etc/apt/apt.conf.d/90vmlab-proxy" || :
	else
		rm -f "$R/etc/apt/apt.conf.d/90vmlab-proxy"
	fi
fi
if [ -f "$R/etc/dnf/dnf.conf" ]; then
	awk -v proxy="$proxy" '
		$0 == "# BEGIN vmlab proxy" { skip = 1; next }
		skip && $0 == "# END vmlab proxy" { skip = 0; next }
		skip { next }
		{ print }
		$0 == "[main]" && proxy != "" { print "# BEGIN vmlab proxy"; print "proxy=" proxy; print "# END vmlab proxy" }
	' "$R/etc/dnf/dnf.conf" | vmlab_put "$R/etc/dnf/dnf.conf" || :
fi
if [ -d "$R/etc/ssh/sshd_config.d" ]; then
	sshd_changed=false
	if [ -n "$setenv" ]; then
		printf '%s\n' "$setenv" | vmlab_put "$R/etc/ssh/sshd_config.d/51-vmlab-proxy.conf" && sshd_changed=true
	elif [ -e "$R/etc/ssh/sshd_config.d/51-vmlab-proxy.conf" ]; then
		rm -f "$R/etc/ssh/sshd_config.d/51-vmlab-proxy.conf"
		sshd_changed=true
	fi
	# sshd may already be running; --no-block avoids waiting on boot jobs.
	if $sshd_changed && [ -z "$R" ]; then
		systemctl --no-block try-reload-or-restart ssh.service sshd.service >/dev/null 2>&1 || true
	fi
fi
` + linuxAptHTTP
}

// linuxAptHTTPScript repeats only the switch to plain-HTTP Debian archives.
// cloud-init runs it at the end of an instance's first boot: Debian's cloud
// images regenerate /etc/apt/mirrors with https:// URLs after the boot-time
// guest script has run.
func (c *Controller) linuxAptHTTPScript(vm model.VM, root string) string {
	return "#!/bin/sh\n# Generated by vmlab. Run by cloud-init after its apt configuration.\nset -u\n" + c.linuxProxyPrelude(vm, root) + linuxAptHTTP
}

// linuxProxyPrelude sets the proxy script's variables and helper.
func (c *Controller) linuxProxyPrelude(vm model.VM, root string) string {
	return fmt.Sprintf(`# Package proxy (guest_proxy). Rewritten or removed at every boot.
R=%[1]q
proxy=%[2]q
setenv=%[3]q
apt_http=%[4]t
# vmlab_put FILE: replace FILE with stdin when they differ; false if unchanged.
vmlab_put() {
	vmlab_new=$(cat; echo x)
	vmlab_new=${vmlab_new%%x}
	vmlab_old=$(cat "$1" 2>/dev/null; echo x)
	vmlab_old=${vmlab_old%%x}
	[ "$vmlab_new" = "$vmlab_old" ] && return 1
	printf '%%s' "$vmlab_new" > "$1.vmlab-new" && mv "$1.vmlab-new" "$1"
}
`, root, c.packageProxy(vm), c.proxySetEnv(vm), c.aptHTTP(vm))
}

// linuxAptHTTP switches Debian archives to plain HTTP for guest_proxy_apt_http.
const linuxAptHTTP = `# Plain-HTTP Debian archives let the proxy cache packages; apt still checks
# the archive signatures. This is not undone when the setting is turned off.
if $apt_http && [ -n "$proxy" ]; then
	for f in "$R"/etc/apt/sources.list "$R"/etc/apt/sources.list.d/* "$R"/etc/apt/mirrors/*; do
		[ -f "$f" ] || continue
		awk '{ gsub("https://deb\\.debian\\.org", "http://deb.debian.org"); gsub("https://security\\.debian\\.org", "http://security.debian.org"); print }' "$f" | vmlab_put "$f" || :
	done
fi
`

// probeProxy sends a HEAD request for target through proxy and returns the
// HTTP status. It speaks just enough HTTP/1.1 over TCP for one status line,
// so the daemon needs no HTTP client.
func probeProxy(ctx context.Context, proxy, target string) (int, error) {
	proxyURL, err := url.Parse(proxy)
	if err != nil {
		return 0, err
	}
	targetURL, err := url.Parse(target)
	if err != nil || targetURL.Scheme != "http" || targetURL.Host == "" {
		return 0, fmt.Errorf("probe URL must be http")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyURL.Host)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err = fmt.Fprintf(conn, "HEAD %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: vmlab-doctor\r\nConnection: close\r\n\r\n", targetURL.String(), targetURL.Host); err != nil {
		return 0, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 4096)).ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("no HTTP response: %w", err)
	}
	var version string
	var status int
	if _, err = fmt.Sscanf(line, "%s %d", &version, &status); err != nil || !strings.HasPrefix(version, "HTTP/") {
		return 0, fmt.Errorf("not an HTTP response: %q", strings.TrimSpace(line))
	}
	return status, nil
}

// proxyCheck is the host doctor check for guest_proxy. A proxy that answers
// but refuses or can't reach the probe URL fails, with squid's status.
func (c *Controller) proxyCheck() protocol.DoctorCheck {
	proxy, target := c.Config.ProxyURL(), c.Config.ProbeURL()
	check := protocol.DoctorCheck{Name: "guest-proxy"}
	status, err := c.ProxyProbe(c.ctx, proxy, target)
	switch {
	case err != nil:
		check.Detail = fmt.Sprintf("%s: %v", proxy, err)
		if gateway, ge := c.Config.Gateway(); ge == nil && !localAddress(gateway.String()) {
			check.Detail += fmt.Sprintf("; no interface has %s yet, so the proxy can't listen there: create %s with that address at boot", gateway, c.Config.Bridge)
		}
	case status >= 200 && status < 400:
		check.OK = true
		check.Detail = fmt.Sprintf("%s fetched %s: HTTP %d", proxy, target, status)
	default:
		check.Detail = fmt.Sprintf("%s refused or failed %s: HTTP %d; check the proxy's allowlist and its access log", proxy, target, status)
	}
	return check
}

// localAddress reports whether an interface of this host has address a.
func localAddress(a string) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.String() == a {
			return true
		}
	}
	return false
}

// aptHTTP reports whether vm's Debian archives switch to plain HTTP, so the
// proxy can cache them: guest_proxy_apt_http, while its packages go
// through the proxy.
func (c *Controller) aptHTTP(vm model.VM) bool {
	return c.Config.GuestProxyAptHTTP && c.packageProxy(vm) != ""
}
