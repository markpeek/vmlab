package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
)

// The golden files record the host commands, hypervisor arguments, doctor
// checks and capabilities of both hosts, so a change to how they are built
// shows up in review. Regenerate with VMLAB_UPDATE_GOLDEN=1 go test.
func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if os.Getenv("VMLAB_UPDATE_GOLDEN") != "" {
		if e := os.MkdirAll("testdata", 0755); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(path, []byte(got), 0644); e != nil {
			t.Fatal(e)
		}
		return
	}
	want, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	if got != string(want) {
		g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for i := range max(len(g), len(w)) {
			var a, b string
			if i < len(g) {
				a = g[i]
			}
			if i < len(w) {
				b = w[i]
			}
			if a != b {
				t.Fatalf("%s line %d:\n got %s\nwant %s", path, i+1, a, b)
			}
		}
	}
}

func commandLines(commands []runner.Command) string {
	var b strings.Builder
	for _, c := range commands {
		fmt.Fprintf(&b, "%s %s\n", c.Program, strings.Join(c.Args, " "))
	}
	return b.String()
}

func TestGoldenLifecycles(t *testing.T) {
	port := uint16(2345)
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (string, *runner.Real, *Controller)
		seed  func(*testing.T, *Controller, string)
		vm    protocol.Request
	}{
		{"bhyve-zfs-freebsd", testController, seed, protocol.Request{
			Template:  "base",
			Kernel:    "debug",
			DataDisks: []string{"50G", "512M"},
			TPM:       model.TPMSwtpm,
			GDBPort:   &port,
		}},
		{"bhyve-zfs-freebsd-seed", testController, seedZFS, protocol.Request{
			Template:  "zbase",
			Kernel:    "zdebug",
			DataDisks: []string{"1G"},
		}},
		{"bhyve-file-freebsd", goldenFileController, seed, protocol.Request{
			Template:  "base",
			Kernel:    "debug",
			DataDisks: []string{"1G"},
		}},
		{"bhyve-zfs-linux", testController, seedLinux, protocol.Request{
			Template:  "debian",
			Kernel:    "linux-debug",
			DataDisks: []string{"8G"},
			Share9P:   true,
		}},
		{"qemu-zfs-linux", qemuZFS, seedLinux, protocol.Request{
			Template:  "debian",
			Kernel:    "linux-debug",
			DataDisks: []string{"8G", "8G"},
			TPM:       model.TPMSwtpm,
			Share9P:   true,
			GDBPort:   &port,
		}},
		{"qemu-file-linux-kdump", qemuFile, seedLinux, protocol.Request{
			Template:   "debian",
			Kernel:     "linux-debug",
			DumpMethod: model.DumpKdump,
			KernelArgs: "nokaslr",
		}},
		{"emulated-zfs-arm64", emulatedController, seedARM64, protocol.Request{
			Template: "arm",
			Kernel:   "arm-debug",
			GDBPort:  &port,
		}},
		{"qemu-zfs-freebsd", qemuZFS, seed, protocol.Request{Template: "base", Kernel: "debug"}},
		{"bhyve-zfs-i386", testController, seedI386, protocol.Request{Template: "x86", Kernel: "x86-debug"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, r, c := tc.setup(t)
			c.Config.Normalize()
			c.Clock = fakeClock{}
			var out strings.Builder
			tc.seed(t, c, dir)
			step := func(name string, data any, e error) {
				t.Helper()
				if e != nil {
					t.Fatal(name, e)
				}
				b, e := json.MarshalIndent(data, "", " ")
				if e != nil {
					t.Fatal(e)
				}
				fmt.Fprintf(&out, "== %s\n%s\n", name, b)
			}
			r0 := tc.vm
			r0.Name, r0.Disposable = "case", true
			v, e := c.create(r0)
			step("create", v, e)
			v, e = c.start("case")
			step("start", v, e)
			argv, e := os.ReadFile(filepath.Join(c.runtime("case"), "hypervisor-argv.json"))
			if e != nil {
				t.Fatal(e)
			}
			fmt.Fprintf(&out, "== argv\n%s\n", argv)
			for _, op := range []protocol.Operation{protocol.VMReset} {
				response := c.Handle(context.Background(), protocol.Request{
					Version:   protocol.Version,
					Operation: op,
					Name:      "case",
				})
				fmt.Fprintf(&out, "== %s %v %s\n", op, response.OK, response.Message)
			}
			v, e = c.stop("case", false)
			step("stop", v, e)
			if _, e = c.start("case"); e != nil {
				t.Fatal(e)
			}
			v, e = c.stop("case", true)
			step("force stop", v, e)
			if c.Config.StorageBackend != config.StorageFile {
				step("extract", nil, c.extractDump(v, filepath.Join(dir, "out"), ""))
				step("clear", nil, c.clearDump(v, v.DumpMethodName()))
			}
			step("destroy", nil, c.destroy("case", true))
			fmt.Fprintf(&out, "== commands\n%s", commandLines(r.Records()))
			checkGolden(t, "lifecycle-"+tc.name, strings.ReplaceAll(out.String(), dir, "$DIR"))
		})
	}
}

func goldenFileController(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	dir, r, c := testController(t)
	c.Config.StorageBackend = config.StorageFile
	c.Config.DumpSize = "4K" // dump images are allocated in full
	c.Config.StorageRoot = filepath.Join(c.Config.StateRoot, "storage")
	if e := c.initFileStorage(); e != nil {
		t.Fatal(e)
	}
	return dir, r, c
}

func qemuZFS(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	return qemuController(t, "zfs")
}

func qemuFile(t *testing.T) (string, *runner.Real, *Controller) {
	t.Helper()
	dir, r, c := qemuController(t, "file")
	c.Config.DumpSize = "4K" // dump images are allocated in full
	return dir, r, c
}

func TestGoldenDoctor(t *testing.T) {
	for name, setup := range map[string]func(*testing.T) (string, *runner.Real, *Controller){"bhyve-zfs": testController, "bhyve-file": goldenFileController, "qemu-zfs": qemuZFS, "qemu-file": qemuFile, "emulated": emulatedController} {
		t.Run(name, func(t *testing.T) {
			dir, _, c := setup(t)
			c.Config.Normalize()
			c.VMMMaxCPUs = func() (uint16, bool) { return 16, true }
			c.Config.AllowedPassthrough = []string{"0000:03:00.0"}
			names := []string{}
			for _, check := range c.doctor() {
				// host-os fails only on the other operating system.
				if check.Name != "host-os" {
					names = append(names, check.Name)
				}
			}
			slices.Sort(names)
			capabilities := c.dispatchCapabilities(t)
			checkGolden(t, "doctor-"+name, strings.ReplaceAll(strings.Join(names, "\n")+"\n"+capabilities+"\n", dir, "$DIR"))
		})
	}
}

func (c *Controller) dispatchCapabilities(t *testing.T) string {
	t.Helper()
	data, _, e := c.dispatch(protocol.Request{Operation: protocol.HostDoctor})
	if e != nil {
		t.Fatal(e)
	}
	capabilities := data.(protocol.Doctor).Capabilities
	// Installed programs differ between test machines.
	capabilities.Analyzers, capabilities.TPM = nil, nil
	b, e := json.Marshal(capabilities)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}

// scriptRunner answers commands by their joined text and records them.
type scriptRunner struct {
	answers map[string]string
	out     strings.Builder
}

func (r *scriptRunner) Run(_ context.Context, p string, args []string, _ []byte) (runner.Output, error) {
	line := p + " " + strings.Join(args, " ")
	r.out.WriteString(line + "\n")
	answer, ok := r.answers[line]
	if !ok && (strings.HasPrefix(line, "/sbin/ifconfig bridge99") || strings.HasPrefix(line, "/sbin/ifconfig tap0")) && len(args) == 1 {
		return runner.Output{}, errors.New("no such interface")
	}
	return runner.Output{Stdout: []byte(answer)}, nil
}

// osCalls are the host operating system operations of a controller.
func osCalls(c *Controller) platform { return c.platform }

func TestGoldenOSCalls(t *testing.T) {
	const bridgeUp = "bridge99: flags=8843<UP>\n\tmember: tap0 flags=143<LEARNING>\n"
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T) (string, *runner.Real, *Controller)
		answers map[string]map[string]string
	}{
		{"bhyve", testController, map[string]map[string]string{
			"fresh":   {"/sbin/mdconfig -l -v": "md3\tvnode\t 4.0M\t/s/a.raw\t\nmd4\tvnode\t 4.0M\t/s/b.raw\t\n", "/sbin/mdconfig -a -t vnode -o readonly -f /s/a.raw": "md5\n", "/sbin/ifconfig -l": "em0 tap0 tap7", "/sbin/mount -p": "/dev/md3p2 /mnt/a ufs rw 1 1\n"},
			"owned":   {"/sbin/ifconfig bridge99": bridgeUp, "/sbin/ifconfig tap0": "tap0: flags=1\n\tdescription: vmlab:case\n"},
			"foreign": {"/sbin/ifconfig bridge99": "bridge99:\n", "/sbin/ifconfig tap0": "tap0: flags=1\n\tdescription: other\n"},
		}},
		{"qemu", qemuZFS, map[string]map[string]string{
			"fresh":   {"/usr/sbin/losetup --list --json --output NAME,BACK-FILE": `{"loopdevices":[{"name":"/dev/loop3","back-file":"/s/a.raw"}]}`, "/usr/sbin/losetup --find --show --partscan --read-only /s/a.raw": "/dev/loop7\n", "/usr/sbin/ip -j link show": `[{"ifname":"tap7"}]`, "/usr/bin/findmnt --raw --noheadings --output SOURCE,TARGET": "/dev/loop3p1 /mnt/a\n"},
			"owned":   {"/usr/sbin/ip -j -d link show dev bridge99": `[{"ifname":"bridge99"}]`, "/usr/sbin/ip -j -d link show dev tap0": `[{"ifname":"tap0","ifalias":"vmlab:case","master":"bridge99"}]`},
			"foreign": {"/usr/sbin/ip -j -d link show dev bridge99": `[{"ifname":"bridge99"}]`, "/usr/sbin/ip -j -d link show dev tap0": `[{"ifname":"tap0","ifalias":"other"}]`},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, c := tc.setup(t)
			c.Config.DryRun = false
			var out strings.Builder
			for _, state := range []string{"fresh", "owned", "foreign"} {
				r := &scriptRunner{answers: tc.answers[state]}
				c.Runner = r
				h := osCalls(c)
				v := model.VM{Name: "case", Tap: "tap0"}
				record := func(name string, value any, e error) {
					fmt.Fprintf(&r.out, "-> %s %v %v\n", name, value, e)
				}
				created, e := h.network(v)
				record("network", created, e)
				record("releaseTap", nil, h.releaseTap(v))
				if state == "fresh" {
					taps, e := h.hostTaps()
					record("hostTaps", taps, e)
					record("destroyTap", nil, h.destroyTap("tap0"))
					images, e := h.attachedImages("/s/a.raw")
					record("attachedImages", images, e)
					mounts, e := h.mounts()
					record("mounts", mounts, e)
					device, e := h.attachImage("/s/a.raw", true)
					record("attachImage", device, e)
					_, e = h.attachImage("/s/a.raw", false)
					record("attachImage rw", nil, e)
					record("detachImage", nil, h.detachImage("/dev/md5"))
					for _, fs := range []string{"ufs", "ext4", "msdos"} {
						record("mount "+fs, h.fsType(fs), h.mount(h.fsType(fs), "/dev/x", "/mnt", true))
						record("mount rw "+fs, nil, h.mount(h.fsType(fs), "/dev/x", "/mnt", false))
					}
					record("unmount", nil, h.unmount("/mnt"))
				}
				fmt.Fprintf(&out, "== %s\n%s", state, r.out.String())
			}
			fmt.Fprintf(&out, "== processes %T\n", c.Processes)
			checkGolden(t, "os-"+tc.name, strings.ReplaceAll(out.String(), dir, "$DIR"))
		})
	}
}

// Guest decisions for every host and guest, including records another host
// wrote.
func TestGoldenGuestDecisions(t *testing.T) {
	var out strings.Builder
	for _, hypervisor := range []string{"bhyve", "qemu"} {
		for _, guest := range []string{model.FreeBSD, model.Linux} {
			fmt.Fprintf(&out, "%s %s provisioning=%s dumps=%v\n", hypervisor, guest, defaultProvisioning(map[string]string{"bhyve": model.FreeBSD, "qemu": model.Linux}[hypervisor], guest), dumpMethods(hypervisor, guest))
			for _, mode := range []string{"", model.ProvisionMount, model.ProvisionSeed} {
				for _, dump := range []string{"", model.DumpDisk, model.DumpGuestMemory, model.DumpKdump} {
					e := validateGuest(model.VM{
						GuestOSName:    guest,
						HypervisorName: hypervisor,
						ProvisionMode:  mode,
						DumpMethod:     dump,
					})
					fmt.Fprintf(&out, " mode=%s dump=%s: %v\n", mode, dump, e)
				}
			}
		}
	}
	checkGolden(t, "guest-decisions", out.String())
}
