//go:build lab && amd64 && (linux || (freebsd && cgo))

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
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
	case "zfs":
		if !strings.HasSuffix(dataset, "/vmlab-test") {
			t.Fatal("dataset must end in /vmlab-test")
		}
	case "file":
		if !filepath.IsAbs(storageRoot) || filepath.Clean(storageRoot) != storageRoot || !strings.HasSuffix(storageRoot, "/vmlab-test") {
			t.Fatal("storage root must be an absolute path ending in /vmlab-test")
		}
		if _, e := os.Lstat(storageRoot); !os.IsNotExist(e) {
			t.Fatal("file acceptance requires a new storage directory")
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
	hypervisor := config.DefaultHypervisor()
	// Independent controllers cannot coordinate global tap/nmdm allocation.
	// Require the documented dedicated host instead of touching an existing VM.
	if entries, e := os.ReadDir("/dev/vmm"); runtime.GOOS == "freebsd" && e == nil && len(entries) > 0 {
		t.Fatal("native acceptance requires a host without existing VMs")
	}
	image := os.Getenv("VMLAB_TEST_IMAGE")
	symbols := os.Getenv("VMLAB_TEST_SYMBOLS")
	identity := os.Getenv("VMLAB_TEST_IDENTITY")
	pub := os.Getenv("VMLAB_TEST_PUBLIC_KEY")
	for _, p := range []string{image, symbols, identity, pub} {
		if !filepath.IsAbs(p) {
			t.Fatal("fixture paths must be absolute")
		}
		if _, e := os.Stat(p); e != nil {
			t.Fatal(e)
		}
	}
	dir, e := os.MkdirTemp("/tmp", "vmlab-native-")
	if e != nil {
		t.Fatal(e)
	}
	group, e := user.LookupGroup("vmlab")
	if e != nil {
		t.Fatal(e)
	}
	gid, e := strconv.Atoi(group.Gid)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Chown(dir, -1, gid); e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(dir, os.ModeSetgid|0770); e != nil {
		t.Fatal(e)
	}
	t.Log("preserved acceptance evidence:", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Minute)
	defer cancel()
	root, e := filepath.Abs("..")
	if e != nil {
		t.Fatal(e)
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
	cfg.SSHAuthorizedKey = pub
	cfg.AllowedImportRoots = []string{filepath.Dir(image), symbols}
	b, e := toml.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	configPath := filepath.Join(dir, "config.toml")
	if e = os.WriteFile(configPath, b, 0600); e != nil {
		t.Fatal(e)
	}
	log, e := os.Create(filepath.Join(dir, "daemon.log"))
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = log.Close() }()
	daemon := exec.CommandContext(ctx, daemonBin, "--config", configPath)
	daemon.Stdout = log
	daemon.Stderr = log
	if e = daemon.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = daemon.Process.Signal(os.Interrupt); _ = daemon.Wait() }()
	ready := false
	for i := 0; i < 200; i++ {
		conn, e := net.DialTimeout("unix", cfg.SocketPath, 20*time.Millisecond)
		if e == nil {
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
		b, e := cmd.CombinedOutput()
		var r protocol.Response
		if parse := json.Unmarshal(b, &r); parse != nil {
			return r, fmt.Errorf("%v: %s: %w", args, b, parse)
		}
		if e != nil || !r.OK {
			return r, fmt.Errorf("%v: %s", args, r.Message)
		}
		return r, nil
	}
	must := func(args ...string) protocol.Response {
		t.Helper()
		r, e := cli(args...)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	// Bootstrap only the configured namespace, then require doctor to pass.
	must("host", "init", "--confirm")
	must("host", "doctor")
	t.Log("host doctor passed; importing template and symbols")
	importArgs := []string{"template", "import", "acceptance-base", image, "--guest-os", guestOS}
	if rootDevice != "" {
		importArgs = append(importArgs, "--root-device", rootDevice)
	}
	must(importArgs...)
	must("symbols", "register", "acceptance-debug", symbols, "--kind", "host-build", "--guest-os", guestOS)
	name := "go-acceptance"
	must("vm", "create", name, "--template", "acceptance-base", "--symbols", "acceptance-debug", "--disposable", "--share-9p")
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
			if _, e := remote("/usr/bin/true"); e == nil {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatal("guest SSH did not become ready; evidence retained")
	}
	waitSSH()
	r := must("vm", "stats", name)
	if !bytes.Contains(r.Data, []byte(`"counters"`)) {
		t.Fatal("statistics missing")
	}
	local := filepath.Join(dir, "transfer.txt")
	if e = os.WriteFile(local, []byte("go acceptance transfer\n"), 0600); e != nil {
		t.Fatal(e)
	}
	for _, args := range [][]string{{"vm", "push", name, local, "/tmp/go-transfer.txt", "-i", identity}, {"vm", "pull", name, "/tmp/go-transfer.txt", local + ".returned", "-i", identity}} {
		cmd := exec.CommandContext(ctx, clientBin, append([]string{"--socket", cfg.SocketPath}, args...)...)
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("transfer: %s %v", b, e)
		}
	}
	returned, e := os.ReadFile(local + ".returned")
	if e != nil || string(returned) != "go acceptance transfer\n" {
		t.Fatal("transfer mismatch", e)
	}
	mount9p := "'kldload p9fs 2>/dev/null || true; kldload virtio_p9fs 2>/dev/null || true; mkdir -p /mnt/labshare; mount -t p9fs labshare /mnt/labshare; echo shared > /mnt/labshare/go-test'"
	if guestOS == model.Linux {
		mount9p = "'modprobe 9pnet_virtio 2>/dev/null || true; mkdir -p /mnt/labshare; mount -t 9p -o trans=virtio,version=9p2000.L labshare /mnt/labshare; echo shared > /mnt/labshare/go-test'"
	}
	if b, e := remote("/bin/sh", "-c", mount9p); e != nil {
		t.Fatalf("9P: %s %v", b, e)
	}
	shared, e := os.ReadFile(filepath.Join(cfg.StateRoot, "shares", name, "go-test"))
	if e != nil || strings.TrimSpace(string(shared)) != "shared" {
		t.Fatal("9P share did not reach host", e)
	}
	// Exercise interactive forwarding while confirming serial logging continues.
	conn, e := net.Dial("unix", filepath.Join(cfg.RuntimeRoot(), "vms", name, "console.sock"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = conn.Write([]byte("\r")); e != nil {
		t.Fatal(e)
	}
	_ = conn.Close()
	must("vm", "logs", name, "--lines", "20")
	t.Log("SSH/SCP, counters, 9P and console passed; exercising reset")
	must("vm", "reset", name)
	resetStopped := hypervisor == config.QEMU
	// A QEMU reset restarts the guest in place; a bhyve reset ends the VM.
	if hypervisor == config.QEMU {
		waitSSH()
		must("vm", "stop", name)
	}
	for i := 0; i < 100 && !resetStopped; i++ {
		status := must("vm", "status", name)
		var vm model.VM
		if e = json.Unmarshal(status.Data, &vm); e != nil {
			t.Fatal(e)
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
			if b, e := remote("/sbin/sysctl", "debug.debugger_on_panic=0"); e != nil {
				t.Fatalf("panic policy: %s %v", b, e)
			}
			_, _ = remote("/bin/sync")
			_, _ = remote("/sbin/sysctl", "debug.kdb.panic=1")
		}
		dumped := false
		for i := 0; i < 180; i++ {
			logs := must("vm", "logs", name, "--lines", "1000")
			status := must("run", "status", name)
			var vm model.VM
			if e = json.Unmarshal(status.Data, &vm); e != nil {
				t.Fatal(e)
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
		r := must("run", "analyze", name)
		var report string
		if e = json.Unmarshal(r.Data, &report); e != nil {
			t.Fatal(e)
		}
		b, e := os.ReadFile(report)
		if e != nil || !bytes.Contains(bytes.ToLower(b), []byte("panic")) {
			t.Fatal("analysis did not report panic", e)
		}
	} else {
		must("vm", "stop", name)
	}
	must("run", "clean", name)
	must("template", "remove", "acceptance-base", "--confirm")
	t.Log("native acceptance passed; logs and artifacts retained at", dir)
}
