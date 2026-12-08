//go:build lab && amd64 && (linux || (freebsd && cgo))

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/model"
	"vmlab/internal/protocol"

	"github.com/pelletier/go-toml/v2"
)

// Native tests are deliberately excluded from ordinary go test and make ci.
// Inputs and a dedicated storage location must be selected by an administrator.
func TestNativeLab(t *testing.T) {
	if os.Getenv("VMLAB_ENABLE") != "1" {
		t.Skip("explicit native acceptance opt-in required")
	}
	if os.Geteuid() != 0 {
		t.Fatal("root required for native daemon")
	}
	dataset := os.Getenv("VMLAB_TEST_ZFS_ROOT")
	storageBackend := os.Getenv("VMLAB_TEST_STORAGE_BACKEND")
	if storageBackend == "" {
		storageBackend = "zfs"
	}
	storageRoot := os.Getenv("VMLAB_TEST_STORAGE_ROOT")
	switch storageBackend {
	case "file":
		if !filepath.IsAbs(storageRoot) || filepath.Clean(storageRoot) != storageRoot || !strings.HasSuffix(storageRoot, "/vmlab-test") {
			t.Fatal("storage root must be an absolute path ending in /vmlab-test")
		}
		if _, err := os.Lstat(storageRoot); !os.IsNotExist(err) {
			t.Fatal("file acceptance requires a new storage directory")
		}
	case "zfs":
		if !strings.HasSuffix(dataset, "/vmlab-test") {
			t.Fatal("dataset must end in /vmlab-test")
		}
	default:
		t.Fatal("storage backend must be zfs or file")
	}
	guestOS := os.Getenv("VMLAB_TEST_GUEST_OS")
	if guestOS == "" {
		guestOS = model.FreeBSD
	}
	rootDevice := os.Getenv("VMLAB_TEST_ROOT_DEVICE")
	switch {
	case guestOS == model.Linux && rootDevice == "":
		t.Fatal("Linux guests need VMLAB_TEST_ROOT_DEVICE, such as /dev/vda1")
	case guestOS != model.Linux && guestOS != model.FreeBSD:
		t.Fatal("guest OS must be freebsd or linux")
	}
	// Independent controllers cannot coordinate global tap/nmdm allocation.
	// Require the documented dedicated host instead of touching an existing VM.
	if entries, err := os.ReadDir("/dev/vmm"); runtime.GOOS == "freebsd" && err == nil && len(entries) > 0 {
		t.Fatal("native acceptance requires a host without existing VMs")
	}
	image := os.Getenv("VMLAB_TEST_IMAGE")
	symbols := os.Getenv("VMLAB_TEST_KERNEL")
	identity := os.Getenv("VMLAB_TEST_IDENTITY")
	pub := os.Getenv("VMLAB_TEST_PUBLIC_KEY")
	for _, p := range []string{image, symbols, identity, pub} {
		if !filepath.IsAbs(p) {
			t.Fatal("fixture paths must be absolute")
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp("/tmp", "vmlab-native-")
	if err != nil {
		t.Fatal(err)
	}
	group, err := user.LookupGroup("vmlab")
	if err != nil {
		t.Fatal(err)
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chown(dir, -1, gid); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, os.ModeSetgid|0770); err != nil {
		t.Fatal(err)
	}
	t.Log("preserved acceptance evidence:", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	clientBin := filepath.Join(bin, "vmlab")
	daemonBin := filepath.Join(bin, "vmlabd")
	helperRoot := bin
	if os.Getenv("VMLAB_TEST_INSTALLED") == "1" {
		clientBin = "/usr/local/bin/vmlab"
		daemonBin = "/usr/local/sbin/vmlabd"
		helperRoot = "/usr/local/libexec"
	}

	cfg := config.Default()
	cfg.SocketPath = filepath.Join(dir, "run/s")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.ArtifactRoot = filepath.Join(dir, "artifacts")
	cfg.ZFSRoot = dataset
	cfg.StorageBackend = storageBackend
	cfg.StorageRoot = storageRoot
	cfg.HelperRoot = helperRoot
	cfg.Bridge = "bridge98"
	cfg.LabCIDR = "192.0.3.0/24"
	cfg.SSHAuthorizedKeys = pub
	cfg.AllowedImportRoots = []string{filepath.Dir(image), symbols}
	data, err := toml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.toml")
	if err = os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	daemon := exec.CommandContext(ctx, daemonBin, "--config", configPath)
	daemon.Stdout = log
	daemon.Stderr = log
	if err = daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = daemon.Process.Signal(os.Interrupt); _ = daemon.Wait() }()
	ready := false
	for i := 0; i < 200; i++ {
		conn, err := net.DialTimeout("unix", cfg.SocketPath, 20*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("native daemon did not become ready")
	}
	cli := func(args ...string) (protocol.Response, error) {
		cmd := exec.CommandContext(ctx, clientBin, append([]string{"--socket", cfg.SocketPath, "--json"}, args...)...)
		// Only stdout is JSON; the client prints warnings on stderr.
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		b, err := cmd.Output()
		var r protocol.Response
		if parse := json.Unmarshal(b, &r); parse != nil {
			return r, fmt.Errorf("%v: %s%s: %w", args, stderr.Bytes(), b, parse)
		}
		if err != nil || !r.OK {
			return r, fmt.Errorf("%v: %s", args, r.Message)
		}
		return r, nil
	}
	must := func(args ...string) protocol.Response {
		t.Helper()
		r, err := cli(args...)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Bootstrap only the configured namespace, then require doctor to pass.
	must("host", "init", "--confirm")
	doctor := must("host", "doctor")
	var health protocol.Doctor
	if err = json.Unmarshal(doctor.Data, &health); err != nil {
		t.Fatal(err)
	}
	analyzer := map[string]string{model.FreeBSD: "kgdb", model.Linux: "crash"}[guestOS]
	canAnalyze := slices.Contains(health.Capabilities.Analyzers, analyzer)
	t.Log("host doctor passed; importing template and kernel")
	importArgs := []string{"template", "import", "acceptance-base", image, "--guest-os", guestOS}
	if rootDevice != "" {
		importArgs = append(importArgs, "--root-device", rootDevice)
	}
	must(importArgs...)
	kind := os.Getenv("VMLAB_TEST_KERNEL_KIND")
	if kind == "" {
		kind = "build"
	}
	must("kernel", "register", "acceptance-debug", symbols, "--kind", kind, "--guest-os", guestOS)
	name := "go-acceptance"
	must("vm", "create", name, "--template", "acceptance-base", "--kernel", "acceptance-debug", "--disposable", "--share-9p", "--disk", "64M", "--public-key", pub)
	must("vm", "start", name)
	t.Log("guest started; waiting for SSH")
	remote := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, clientBin, append([]string{"--socket", cfg.SocketPath, "vm", "ssh", name, "-i", identity, "--"}, args...)...)
		return cmd.CombinedOutput()
	}
	waitSSH := func() {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if _, err := remote("/usr/bin/true"); err == nil {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatal("guest SSH did not become ready; evidence retained")
	}
	waitSSH()
	response := must("vm", "stats", name)
	if !bytes.Contains(response.Data, []byte(`"counters"`)) {
		t.Fatal("statistics missing")
	}
	local := filepath.Join(dir, "transfer.txt")
	if err = os.WriteFile(local, []byte("go acceptance transfer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"vm", "push", name, local, "/tmp/go-transfer.txt", "-i", identity}, {"vm", "pull", name, "/tmp/go-transfer.txt", local + ".returned", "-i", identity}} {
		cmd := exec.CommandContext(ctx, clientBin, append([]string{"--socket", cfg.SocketPath}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("transfer: %s %v", b, err)
		}
	}
	returned, err := os.ReadFile(local + ".returned")
	if err != nil || string(returned) != "go acceptance transfer\n" {
		t.Fatal("transfer mismatch", err)
	}
	mount9p := "'kldload p9fs 2>/dev/null || true; kldload virtio_p9fs 2>/dev/null || true; mkdir -p /mnt/labshare; mount -t p9fs labshare /mnt/labshare; echo shared > /mnt/labshare/go-test'"
	if guestOS == model.Linux {
		// Exit 3 when the guest kernel has no 9p support, such as Debian's
		// cloud kernel; that is a property of the guest, not of the lab.
		mount9p = "'modprobe 9p 2>/dev/null; modprobe 9pnet_virtio 2>/dev/null; grep -qw 9p /proc/filesystems || exit 3; mkdir -p /mnt/labshare && mount -t 9p -o trans=virtio,version=9p2000.L labshare /mnt/labshare && echo shared > /mnt/labshare/go-test'"
	}
	b9p, err := remote("/bin/sh", "-c", mount9p)
	var exit *exec.ExitError
	switch {
	case guestOS == model.Linux && errors.As(err, &exit) && exit.ExitCode() == 3:
		t.Log("guest kernel has no 9p support; skipping the share check")
	case err != nil:
		t.Fatalf("9P: %s %v", b9p, err)
	default:
		shared, err := os.ReadFile(filepath.Join(cfg.StateRoot, "shares", name, "go-test"))
		if err != nil || strings.TrimSpace(string(shared)) != "shared" {
			t.Fatal("9P share did not reach host", err)
		}
	}
	// The data disk is found by its serial, at its full size.
	size := "'for d in $(sysctl -n kern.disks); do if [ \"$(diskinfo -s $d)\" = vmlab-data0 ]; then diskinfo $d | cut -f3; fi; done'"
	if guestOS == model.Linux {
		size = "'blockdev --getsize64 /dev/disk/by-id/virtio-vmlab-data0'"
	}
	if b, err := remote("/bin/sh", "-c", size); err != nil || strings.TrimSpace(string(b)) != "67108864" {
		t.Fatalf("data disk: %s %v", b, err)
	}
	// Exercise interactive forwarding while confirming serial logging continues.
	conn, err := net.Dial("unix", filepath.Join(cfg.RuntimeRoot(), "vms", name, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	must("vm", "logs", name, "--lines", "20")
	t.Log("SSH/SCP, counters, 9P, data disk and console passed; exercising reset")
	// A reset is a hard power cycle; flush files written since boot, such as
	// host keys a guest generates on first boot.
	_, _ = remote("/bin/sync")
	must("vm", "reset", name)
	// A reset ends the VM with a reboot exit on both hypervisors.
	resetStopped := false
	for i := 0; i < 100 && !resetStopped; i++ {
		status := must("vm", "status", name)
		var vm model.VM
		if err = json.Unmarshal(status.Data, &vm); err != nil {
			t.Fatal(err)
		}
		if vm.Phase == model.Stopped {
			if vm.ExitStatus == nil || *vm.ExitStatus != 0 {
				t.Fatalf("reset exit was not reboot: %+v", vm)
			}
			resetStopped = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !resetStopped {
		t.Fatal("reset did not produce its expected reboot exit")
	}
	must("vm", "start", name)
	waitSSH()
	must("vm", "stop", name)
	must("vm", "start", name)
	waitSSH()
	t.Log("reset and stop/start passed")
	if os.Getenv("VMLAB_PANIC") == "1" {
		t.Log("triggering explicitly enabled panic and waiting for completed dump")
		if guestOS == model.Linux {
			_, _ = remote("/bin/sync")
			_, _ = remote("/bin/sh", "-c", "'echo 1 > /proc/sys/kernel/sysrq; echo c > /proc/sysrq-trigger'")
		} else {
			if b, err := remote("/sbin/sysctl", "debug.debugger_on_panic=0"); err != nil {
				t.Fatalf("panic policy: %s %v", b, err)
			}
			_, _ = remote("/bin/sync")
			_, _ = remote("/sbin/sysctl", "debug.kdb.panic=1")
		}
		dumped := false
		for i := 0; i < 180; i++ {
			logs := must("vm", "logs", name, "--lines", "1000")
			status := must("run", "status", name)
			var vm model.VM
			if err = json.Unmarshal(status.Data, &vm); err != nil {
				t.Fatal(err)
			}
			// Guest memory is collected from the paused guest; the other
			// methods wait for the guest to finish its dump and stop.
			if vm.DumpMethodName() == model.DumpGuestMemory && vm.GuestState == "guest-panicked" {
				dumped = true
				break
			}
			finished := bytes.Contains(logs.Data, []byte("Dump complete")) || guestOS == model.Linux
			if finished && vm.Phase == model.Stopped {
				dumped = true
				break
			}
			time.Sleep(time.Second)
		}
		if !dumped {
			t.Fatal("panic dump did not complete; evidence retained")
		}
		t.Log("dump completed and VM stopped; collecting and analyzing")
		must("run", "collect", name)
		if !canAnalyze {
			// The host has no analyzer for this guest, such as crash on FreeBSD.
			r, err := cli("run", "analyze", name)
			if err == nil || !strings.Contains(r.Message, "offline analysis") {
				t.Fatal("analysis without", analyzer, "did not report offline analysis:", r.Message, err)
			}
			t.Log(analyzer, "unavailable; collected run left for offline analysis")
			must("run", "clean", name)
			must("template", "remove", "acceptance-base", "--confirm")
			return
		}
		r := must("run", "analyze", name)
		var report string
		if err = json.Unmarshal(r.Data, &report); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(report)
		if err != nil || !bytes.Contains(bytes.ToLower(b), []byte("panic")) {
			t.Fatal("analysis did not report panic", err)
		}
	} else {
		must("vm", "stop", name)
	}
	must("run", "clean", name)
	must("template", "remove", "acceptance-base", "--confirm")
	t.Log("native acceptance passed; logs and artifacts retained at", dir)
}
