package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

// freebsdPkgConf is /etc/pkg/FreeBSD.conf from a FreeBSD 15 guest.
const freebsdPkgConf = `#
# To disable a repository, instead of modifying or removing this file,
# create a /usr/local/etc/pkg/repos/FreeBSD.conf file, e.g.:
#
#   echo "FreeBSD-ports: { enabled: no }" > /usr/local/etc/pkg/repos/FreeBSD.conf
#

FreeBSD-ports: {
  url: "pkg+https://pkg.FreeBSD.org/${ABI}/latest",
  mirror_type: "srv",
  signature_type: "fingerprints",
  fingerprints: "/usr/share/keys/pkg",
  enabled: yes
}
FreeBSD-ports-kmods: {
  url: "pkg+https://pkg.FreeBSD.org/${ABI}/kmods_latest",
  mirror_type: "srv",
  enabled: yes
}
FreeBSD-base: {
  url: "pkg+https://pkg.FreeBSD.org/${ABI}/base_latest",
  mirror_type: "srv",
  enabled: no
}
`

func TestPkgProxyOverridesKeepEachRepositoryBranch(t *testing.T) {
	got := pkgProxyOverrides([]string{
		freebsdPkgConf,
		// A later file switches ports to quarterly in one line, enables
		// base, and adds repositories that need no override.
		`FreeBSD-ports: { url: "pkg+https://pkg.FreeBSD.org/${ABI}/quarterly" }
FreeBSD-base: { enabled: yes }
local: { url: "file:///var/repo", enabled: yes }
mirror: { url: "https://pkg.example.org/${ABI}/latest", mirror_type: "none" }
evil: { url: "pkg+https://x.org/\"}; y: {" }
`,
	})
	want := `# Written by vmlab because guest_proxy is set: pkg can't look up SRV
# mirrors without DNS. vmlab removes this file when guest_proxy is unset.
FreeBSD-base: { url: "https://pkg.FreeBSD.org/${ABI}/base_latest", mirror_type: "none" }
FreeBSD-ports: { url: "https://pkg.FreeBSD.org/${ABI}/quarterly", mirror_type: "none" }
FreeBSD-ports-kmods: { url: "https://pkg.FreeBSD.org/${ABI}/kmods_latest", mirror_type: "none" }
`
	if got != want {
		t.Fatalf("got\n%s", got)
	}
	if got = pkgProxyOverrides([]string{`local: { url: "file:///var/repo" }`}); got != "" {
		t.Fatal(got)
	}
}

func TestProxySettingsForSSHSessions(t *testing.T) {
	_, _, c := testController(t)
	if c.proxySetEnv(model.VM{}) != "" || c.sshdManagedSettings(model.VM{}) != sshdSettings {
		t.Fatal(c.sshdManagedSettings(model.VM{}))
	}
	c.Config.GuestProxy = "http://10.231.0.1:3128/"
	want := "SetEnv http_proxy=http://10.231.0.1:3128 https_proxy=http://10.231.0.1:3128 HTTP_PROXY=http://10.231.0.1:3128 HTTPS_PROXY=http://10.231.0.1:3128 no_proxy=localhost,127.0.0.1,::1,10.231.0.0/24 NO_PROXY=localhost,127.0.0.1,::1,10.231.0.0/24"
	if c.proxySetEnv(model.VM{}) != want || c.sshdManagedSettings(model.VM{}) != sshdSettings+"\n"+want {
		t.Fatal(c.sshdManagedSettings(model.VM{}))
	}
}

func TestMountedFreeBSDGuestProxySettingsFollowConfig(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm := createTest(t, c, "proxied", false, true)
	symbols, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "guest")
	for _, p := range []string{"etc/pkg", "boot", "etc/ssh"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(root, "etc/ssh/sshd_config"), "PermitRootLogin no\n")
	writeTest(t, filepath.Join(root, "etc/pkg/FreeBSD.conf"), freebsdPkgConf)
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	c.Config.GuestProxy = "http://10.231.0.1:3128"
	if err := c.configureGuest(vm, symbols, root); err != nil {
		t.Fatal(err)
	}
	if ssh := read("etc/ssh/sshd_config"); !strings.HasPrefix(ssh, managedStart) || !strings.Contains(ssh, "SetEnv http_proxy=http://10.231.0.1:3128 ") || !strings.HasSuffix(ssh, "PermitRootLogin no\n") {
		t.Fatal(ssh)
	}
	if pkg := read(pkgProxyFile); !strings.Contains(pkg, `FreeBSD-ports: { url: "https://pkg.FreeBSD.org/${ABI}/latest", mirror_type: "none" }`) {
		t.Fatal(pkg)
	}
	// Unsetting the proxy removes both on the next start.
	c.Config.GuestProxy = ""
	if err := c.configureGuest(vm, symbols, root); err != nil {
		t.Fatal(err)
	}
	if ssh := read("etc/ssh/sshd_config"); strings.Contains(ssh, "SetEnv") || !strings.Contains(ssh, "PermitRootLogin no") {
		t.Fatal(ssh)
	}
	if pkg := read(pkgProxyFile); pkg != "" {
		t.Fatal(pkg)
	}
}

func TestLinuxProxyScriptConfiguresAndRemoves(t *testing.T) {
	_, _, c := testController(t)
	root := t.TempDir()
	for _, p := range []string{"etc/apt/apt.conf.d", "etc/apt/mirrors", "etc/ssh/sshd_config.d", "etc/dnf"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeTest(t, filepath.Join(root, "etc/apt/mirrors/debian.list"), "https://deb.debian.org/debian\n")
	writeTest(t, filepath.Join(root, "etc/apt/mirrors/debian-security.list"), "https://security.debian.org/debian-security\n")
	writeTest(t, filepath.Join(root, "etc/dnf/dnf.conf"), "[main]\ngpgcheck=1\n")
	run := func() {
		t.Helper()
		script := filepath.Join(t.TempDir(), "proxy.sh")
		writeTest(t, script, "set -u\n"+c.linuxProxyScript(model.VM{}, root))
		if out, err := exec.Command("/bin/sh", script).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	c.Config.GuestProxy = "http://10.231.0.1:3128"
	c.Config.GuestProxyAptHTTP = true
	run()
	run() // a second boot changes nothing
	if got := read("etc/apt/apt.conf.d/90vmlab-proxy"); got != "Acquire::http::Proxy \"http://10.231.0.1:3128\";\nAcquire::https::Proxy \"http://10.231.0.1:3128\";\n" {
		t.Fatal(got)
	}
	if got := read("etc/ssh/sshd_config.d/51-vmlab-proxy.conf"); got != c.proxySetEnv(model.VM{})+"\n" {
		t.Fatal(got)
	}
	if got := read("etc/dnf/dnf.conf"); got != "[main]\n# BEGIN vmlab proxy\nproxy=http://10.231.0.1:3128\n# END vmlab proxy\ngpgcheck=1\n" {
		t.Fatal(got)
	}
	if got := read("etc/apt/mirrors/debian.list") + read("etc/apt/mirrors/debian-security.list"); got != "http://deb.debian.org/debian\nhttp://security.debian.org/debian-security\n" {
		t.Fatal(got)
	}
	c.Config.GuestProxy = ""
	c.Config.GuestProxyAptHTTP = false
	run()
	for _, p := range []string{"etc/apt/apt.conf.d/90vmlab-proxy", "etc/ssh/sshd_config.d/51-vmlab-proxy.conf"} {
		if got := read(p); got != "" {
			t.Fatal(p, got)
		}
	}
	if got := read("etc/dnf/dnf.conf"); got != "[main]\ngpgcheck=1\n" {
		t.Fatal(got)
	}
}

// The FreeBSD rc.d hook computes the same override in the guest with awk.
func TestFreeBSDHookPkgOverrideMatchesController(t *testing.T) {
	hook, err := os.ReadFile("../../guest/freebsd/vmlab")
	if err != nil {
		t.Fatal(err)
	}
	text := string(hook)
	start, end := strings.Index(text, "pkg_proxy_file="), strings.Index(text, "vmlab_start()")
	if start < 0 || end < start {
		t.Fatal("pkg_proxy_override not found in hook")
	}
	dir := t.TempDir()
	etc, local := filepath.Join(dir, "etc/pkg"), filepath.Join(dir, "repos")
	later := `FreeBSD-ports: { url: "pkg+https://pkg.FreeBSD.org/${ABI}/quarterly" }` + "\n"
	writeTest(t, filepath.Join(etc, "FreeBSD.conf"), freebsdPkgConf)
	writeTest(t, filepath.Join(local, "FreeBSD.conf"), later)
	fn := strings.NewReplacer("/etc/pkg/*.conf", etc+"/*.conf", "/usr/local/etc/pkg/repos/*.conf", local+"/*.conf").Replace(text[start:end])
	script := filepath.Join(dir, "hook.sh")
	writeTest(t, script, fn+"pkg_proxy_override\n")
	out, err := exec.Command("/bin/sh", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := pkgProxyOverrides([]string{freebsdPkgConf, later}); string(out) != want || want == "" {
		t.Fatalf("hook:\n%s\ncontroller:\n%s", out, want)
	}
}

func TestHostDoctorChecksGuestProxy(t *testing.T) {
	_, _, c := testController(t)
	find := func() *protocol.DoctorCheck {
		for _, check := range c.doctor() {
			if check.Name == "guest-proxy" {
				return &check
			}
		}
		return nil
	}
	if find() != nil {
		t.Fatal("checked an unset proxy")
	}
	c.Config.GuestProxy = "http://10.231.0.1:3128"
	for _, tc := range []struct {
		status int
		err    error
		ok     bool
		detail string
	}{
		{200, nil, true, "fetched http://deb.debian.org/debian/: HTTP 200"},
		{403, nil, false, "HTTP 403; check the proxy's allowlist"},
		{0, errors.New("connection refused"), false, "connection refused"},
	} {
		c.ProxyProbe = func(_ context.Context, proxy, target string) (int, error) {
			if proxy != "http://10.231.0.1:3128" || target != config.DefaultProxyProbe {
				t.Fatal(proxy, target)
			}
			return tc.status, tc.err
		}
		check := find()
		if check == nil || check.OK != tc.ok || !strings.Contains(check.Detail, tc.detail) {
			t.Fatal(tc, check)
		}
	}
}

func TestProbeProxySendsAbsoluteRequestToProxy(t *testing.T) {
	seen := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.URL.String()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	status, err := probeProxy(context.Background(), proxy.URL, "http://deb.debian.org/debian/")
	if err != nil || status != http.StatusForbidden {
		t.Fatal(status, err)
	}
	if got := <-seen; got != "HEAD http://deb.debian.org/debian/" {
		t.Fatal(got)
	}
}
