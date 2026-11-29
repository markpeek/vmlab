// Package tests exercises installed command boundaries using real subprocesses.
package tests

import (
	"bytes"
	"context"
	"encoding/json"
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
	"vmlab/internal/store"
	"vmlab/internal/supervisor"

	"github.com/pelletier/go-toml/v2"
)

func TestDaemonCLIAndSupervisor(t *testing.T) {
	for _, hypervisor := range []string{config.Bhyve, config.QEMU} {
		for _, backend := range []string{"zfs", "file"} {
			t.Run(hypervisor+"-"+backend, func(t *testing.T) { testDaemonCLIAndSupervisor(t, hypervisor, backend) })
		}
	}
}

func testDaemonCLIAndSupervisor(t *testing.T, hypervisor, backend string) {
	dir, e := os.MkdirTemp("/tmp", "vmlab-integration-")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bin := filepath.Join(dir, "bin")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin+"/", "./cmd/...")
	build.Dir = ".."
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("build: %s %v", b, e)
	}
	cfg := config.Default()
	cfg.Hypervisor = hypervisor
	cfg.StorageBackend = backend
	cfg.DumpSize = "4K"
	cfg.SocketPath = filepath.Join(dir, "run/s")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.ArtifactRoot = filepath.Join(dir, "artifacts")
	cfg.Firmware = filepath.Join(dir, "firmware")
	cfg.AllowedImportRoots = []string{dir}
	cfg.DryRun = true
	gids, e := os.Getgroups()
	if e != nil {
		t.Fatal(e)
	}
	gids = append([]int{os.Getgid()}, gids...)
	for _, gid := range gids {
		g, e := user.LookupGroupId(strconv.Itoa(gid))
		if e == nil {
			cfg.SocketGroup = g.Name
			break
		}
	}
	write := func(p string, b []byte) {
		t.Helper()
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(p, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	write(cfg.Firmware, []byte("firmware"))
	if hypervisor == config.QEMU {
		cfg.FirmwareVars = filepath.Join(dir, "firmware-vars")
		write(cfg.FirmwareVars, []byte("vars"))
	}
	cfg.Normalize()
	b, e := toml.Marshal(cfg)
	if e != nil {
		t.Fatal(e)
	}
	configPath := filepath.Join(dir, "config.toml")
	write(configPath, b)
	check := exec.CommandContext(ctx, filepath.Join(bin, "vmlabd"), "--config", configPath, "--check")
	if b, e = check.CombinedOutput(); e != nil || !bytes.Contains(b, []byte("configuration is valid")) {
		t.Fatalf("check: %s %v", b, e)
	}
	log, e := os.Create(filepath.Join(dir, "daemon.log"))
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = log.Close() }()
	start := func() *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(bin, "vmlabd"), "--config", configPath)
		cmd.Stdout = log
		cmd.Stderr = log
		if e := cmd.Start(); e != nil {
			t.Fatal(e)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, e := os.Stat(cfg.SocketPath); e == nil {
				return cmd
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("daemon socket not ready")
		return nil
	}
	daemon := start()
	defer func() {
		if daemon != nil {
			_ = daemon.Process.Kill()
			_ = daemon.Wait()
		}
	}()
	cli := func(want int, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(bin, "vmlab"), append([]string{"--socket", cfg.SocketPath}, args...)...)
		// The client reads keys from its own settings, never the user's.
		cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "VMLAB_IDENTITY=", "VMLAB_PUBLIC_KEY=")
		b, e := cmd.CombinedOutput()
		code := 0
		if e != nil {
			if exit, ok := e.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				t.Fatal(e)
			}
		}
		if code != want {
			t.Fatalf("%v: exit %d want %d: %s", args, code, want, b)
		}
		return b
	}
	b = cli(0, "--json", "template", "list")
	var response protocol.Response
	if e = json.Unmarshal(b, &response); e != nil || !response.OK || string(response.Data) != "[]" {
		t.Fatalf("%s %v", b, e)
	}
	b = cli(2, "host", "doctor")
	platformCheck := map[string]string{config.Bhyve: "kernel:vmm", config.QEMU: "device:/dev/kvm"}[hypervisor]
	for _, text := range []string{"CHECK", "STATUS", platformCheck, "FAIL", "Hypervisor: " + hypervisor, "Result: host has failed checks"} {
		if !bytes.Contains(b, []byte(text)) {
			t.Fatalf("doctor missing %q: %s", text, b)
		}
	}
	write(filepath.Join(dir, "base.raw"), []byte("disk"))
	write(filepath.Join(dir, "symbols/kernel"), []byte("kernel"))
	write(filepath.Join(dir, "symbols/kernel.debug"), []byte("debug"))
	cli(0, "template", "import", "base", filepath.Join(dir, "base.raw"))
	cli(0, "kernel", "register", "debug", filepath.Join(dir, "symbols"), "--kind", "bundle")
	// With no host keys, vm create needs the user's key.
	b = cli(2, "vm", "create", "case", "--template", "base", "--kernel", "debug", "--disposable", "--share-9p")
	if !bytes.Contains(b, []byte("warning: no SSH public key found")) || !bytes.Contains(b, []byte("no SSH key would reach the guest")) {
		t.Fatalf("%s", b)
	}
	identity := filepath.Join(dir, "keys/vmlab")
	write(identity, []byte("private"))
	write(identity+".pub", []byte(testPublicKey+"\n"))
	write(filepath.Join(dir, "config/vmlab/client.toml"), []byte(`identity = "`+identity+`"`+"\n"))
	cli(0, "vm", "create", "case", "--template", "base", "--kernel", "debug", "--disposable", "--share-9p")
	cli(0, "vm", "start", "case")
	if b = cli(0, "--json", "vm", "status", "case"); !bytes.Contains(b, []byte(`"public_key": "`+testPublicKey+`"`)) {
		t.Fatalf("%s", b)
	}
	cli(0, "--json", "vm", "logs", "case", "--lines", "0")
	cli(0, "vm", "stop", "case")
	if e = daemon.Process.Signal(os.Interrupt); e != nil {
		t.Fatal(e)
	}
	if e = daemon.Wait(); e != nil {
		t.Fatal(e)
	}
	daemon = nil
	daemon = start()
	b = cli(0, "--json", "vm", "status", "case")
	if !bytes.Contains(b, []byte(`"phase": "stopped"`)) {
		t.Fatal(string(b))
	}
	if backend == "file" {
		var vm model.VM
		if e := store.Read(filepath.Join(cfg.StateRoot, "vms/case.json"), &vm); e != nil {
			t.Fatal(e)
		}
		if vm.StorageBackend != "file" || !strings.HasSuffix(vm.Disk, "/storage/vms/case/disk.raw") {
			t.Fatal(vm)
		}
		if _, e := os.Stat(vm.Disk); e != nil {
			t.Fatal(e)
		}
	}
	cli(0, "run", "clean", "case")
	if backend == "file" {
		if _, e := os.Stat(filepath.Join(cfg.StateRoot, "storage/vms/case")); !os.IsNotExist(e) {
			t.Fatal("VM file storage remains", e)
		}
	}
	cli(2, "vm", "status", "case")
	status := filepath.Join(dir, "exit.json")
	program := ""
	for _, p := range supervisor.Programs() {
		if _, e := os.Stat(p); e == nil {
			program = p
		}
	}
	if program == "" {
		t.Log("no hypervisor installed; skipping supervised exit check")
		return
	}
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "vmlab-supervise"), "--status", status, "--", program, "-h")
	e = cmd.Run()
	code := 0
	if e != nil {
		if x, ok := e.(*exec.ExitError); ok {
			code = x.ExitCode()
		} else {
			t.Fatal(e)
		}
	}
	var record model.ExitRecord
	if e = store.Read(status, &record); e != nil || record.ExitStatus == nil || *record.ExitStatus != int32(code) || record.StoppedAt == 0 {
		t.Fatalf("%+v %v", record, e)
	}
	cmd = exec.CommandContext(ctx, filepath.Join(bin, "vmlab-supervise"), "--status", status, "--", "/bin/true")
	if e = cmd.Run(); e == nil {
		t.Fatal("supervisor executed unrestricted command")
	}
}
func TestStagedInstallation(t *testing.T) {
	if testing.Short() {
		t.Skip("staged installation builds all binaries")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	prefix := "/opt/vmlab"
	install := func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, "make", "install", "DESTDIR="+dir, "PREFIX="+prefix)
		cmd.Dir = ".."
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("install: %s %v", b, e)
		}
	}
	install()
	service := "etc/rc.d/vmlabd"
	if runtime.GOOS == "linux" {
		service = "lib/systemd/system/vmlabd.service"
	}
	for _, rel := range []string{"bin/vmlab", "sbin/vmlabd", "libexec/vmlab-console", "libexec/vmlab-supervise", service, "etc/vmlab.toml", "share/vmlab/guest/freebsd/vmlab"} {
		p := filepath.Join(dir, prefix, rel)
		info, e := os.Stat(p)
		if e != nil {
			t.Fatal(p, e)
		}
		if strings.Contains(rel, "vmlab") && !strings.HasSuffix(rel, ".toml") && !strings.HasSuffix(rel, ".service") && info.Mode().Perm() != 0555 && info.Mode().Perm() != 0444 {
			t.Fatal(p, info.Mode())
		}
	}

	sample, e := config.Load(filepath.Join(dir, prefix, "etc/vmlab.toml"))
	if e != nil || sample.HelperRoot != prefix+"/libexec" {
		t.Fatal("custom helper prefix not installed", sample.HelperRoot, e)
	}
	rc, e := os.ReadFile(filepath.Join(dir, prefix, service))
	if e != nil || !bytes.Contains(rc, []byte(prefix+"/sbin/vmlabd")) {
		t.Fatal("custom service prefix not installed", e)
	}
	configPath := filepath.Join(dir, prefix, "etc/vmlab.toml")
	if e := os.WriteFile(configPath, []byte("keep existing config\n"), 0600); e != nil {
		t.Fatal(e)
	}
	install()
	b, e := os.ReadFile(configPath)
	if e != nil || string(b) != "keep existing config\n" {
		t.Fatal("configuration overwritten", e)
	}
}

// testPublicKey is a throwaway ed25519 key with no private half kept.
const testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFshvXtKYM7jaPWBGNZKrlCdPfCobBOIt9+VhWyGtnTZ lab@test"
