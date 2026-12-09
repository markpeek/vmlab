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
	dir, err := os.MkdirTemp("/tmp", "vmlab-integration-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bin := filepath.Join(dir, "bin")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin+"/", "./cmd/...")
	build.Dir = ".."
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", b, err)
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
	gids, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	gids = append([]int{os.Getgid()}, gids...)
	for _, gid := range gids {
		g, err := user.LookupGroupId(strconv.Itoa(gid))
		if err == nil {
			cfg.SocketGroup = g.Name
			break
		}
	}
	write := func(p string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(cfg.Firmware, []byte("firmware"))
	if hypervisor == config.QEMU {
		cfg.FirmwareVars = filepath.Join(dir, "firmware-vars")
		write(cfg.FirmwareVars, []byte("vars"))
	}
	cfg.Normalize()
	data, err := toml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.toml")
	write(configPath, data)
	check := exec.CommandContext(ctx, filepath.Join(bin, "vmlabd"), "--config", configPath, "--check")
	if data, err = check.CombinedOutput(); err != nil || !bytes.Contains(data, []byte("configuration is valid")) {
		t.Fatalf("check: %s %v", data, err)
	}
	log, err := os.Create(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	start := func() *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(ctx, filepath.Join(bin, "vmlabd"), "--config", configPath)
		cmd.Stdout = log
		cmd.Stderr = log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(cfg.SocketPath); err == nil {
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
		b, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		if code != want {
			t.Fatalf("%v: exit %d want %d: %s", args, code, want, b)
		}
		return b
	}
	data = cli(0, "--json", "template", "list")
	var response protocol.Response
	if err = json.Unmarshal(data, &response); err != nil || !response.OK || string(response.Data) != "[]" {
		t.Fatalf("%s %v", data, err)
	}
	data = cli(2, "host", "doctor")
	platformCheck := map[string]string{config.Bhyve: "kernel:vmm", config.QEMU: "device:/dev/kvm"}[hypervisor]
	for _, text := range []string{"CHECK", "STATUS", platformCheck, "FAIL", "Hypervisor: " + hypervisor, "Result: host has failed checks"} {
		if !bytes.Contains(data, []byte(text)) {
			t.Fatalf("doctor missing %q: %s", text, data)
		}
	}
	write(filepath.Join(dir, "base.raw"), []byte("disk"))
	write(filepath.Join(dir, "symbols/kernel"), []byte("kernel"))
	write(filepath.Join(dir, "symbols/kernel.debug"), []byte("debug"))
	cli(0, "template", "import", "base", filepath.Join(dir, "base.raw"))
	cli(0, "kernel", "register", "debug", filepath.Join(dir, "symbols"), "--kind", "bundle")
	// With no host keys, vm create needs the user's key.
	data = cli(2, "vm", "create", "case", "--template", "base", "--kernel", "debug", "--disposable", "--share-9p")
	if !bytes.Contains(data, []byte("warning: no SSH public key found")) || !bytes.Contains(data, []byte("no SSH key would reach the guest")) {
		t.Fatalf("%s", data)
	}
	identity := filepath.Join(dir, "keys/vmlab")
	write(identity, []byte("private"))
	write(identity+".pub", []byte(testPublicKey+"\n"))
	write(filepath.Join(dir, "config/vmlab/client.toml"), []byte(`identity = "`+identity+`"`+"\n"))
	cli(0, "vm", "create", "case", "--template", "base", "--kernel", "debug", "--disposable", "--share-9p")
	cli(0, "vm", "start", "case")
	if data = cli(0, "--json", "vm", "status", "case"); !bytes.Contains(data, []byte(`"public_key": "`+testPublicKey+`"`)) {
		t.Fatalf("%s", data)
	}
	cli(0, "--json", "vm", "logs", "case", "--lines", "0")
	cli(0, "vm", "stop", "case")
	if err = daemon.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err = daemon.Wait(); err != nil {
		t.Fatal(err)
	}
	daemon = nil
	daemon = start()
	data = cli(0, "--json", "vm", "status", "case")
	if !bytes.Contains(data, []byte(`"phase": "stopped"`)) {
		t.Fatal(string(data))
	}
	if backend == "file" {
		var vm model.VM
		if err := store.Read(filepath.Join(cfg.StateRoot, "vms/case.json"), &vm); err != nil {
			t.Fatal(err)
		}
		if vm.StorageBackend != "file" || !strings.HasSuffix(vm.Disk, "/storage/vms/case/disk.raw") {
			t.Fatal(vm)
		}
		if _, err := os.Stat(vm.Disk); err != nil {
			t.Fatal(err)
		}
	}
	cli(0, "run", "clean", "case")
	if backend == "file" {
		if _, err := os.Stat(filepath.Join(cfg.StateRoot, "storage/vms/case")); !os.IsNotExist(err) {
			t.Fatal("VM file storage remains", err)
		}
	}
	cli(2, "vm", "status", "case")
	status := filepath.Join(dir, "exit.json")
	program := ""
	for _, p := range supervisor.Programs() {
		if _, err := os.Stat(p); err == nil {
			program = p
		}
	}
	if program == "" {
		t.Log("no hypervisor installed; skipping supervised exit check")
		return
	}
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "vmlab-supervise"), "--status", status, "--", program, "-h")
	err = cmd.Run()
	code := 0
	if err != nil {
		if x, ok := err.(*exec.ExitError); ok {
			code = x.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	var record model.ExitRecord
	if err = store.Read(status, &record); err != nil || record.ExitStatus == nil || *record.ExitStatus != int32(code) || record.StoppedAt == 0 {
		t.Fatalf("%+v %v", record, err)
	}
	cmd = exec.CommandContext(ctx, filepath.Join(bin, "vmlab-supervise"), "--status", status, "--", "/bin/true")
	if err = cmd.Run(); err == nil {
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
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install: %s %v", b, err)
		}
	}
	install()
	service := "etc/rc.d/vmlabd"
	if runtime.GOOS == "linux" {
		service = "lib/systemd/system/vmlabd.service"
	}
	for _, rel := range []string{"bin/vmlab", "sbin/vmlabd", "libexec/vmlab-console", "libexec/vmlab-supervise", service, "etc/vmlab.toml", "share/vmlab/guest/freebsd/vmlab", "share/vmlab/skills/vmlab/SKILL.md"} {
		p := filepath.Join(dir, prefix, rel)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(p, err)
		}
		if strings.Contains(rel, "vmlab") && !strings.HasSuffix(rel, ".toml") && !strings.HasSuffix(rel, ".service") && info.Mode().Perm() != 0555 && info.Mode().Perm() != 0444 {
			t.Fatal(p, info.Mode())
		}
	}

	sample, err := config.Load(filepath.Join(dir, prefix, "etc/vmlab.toml"))
	if err != nil || sample.HelperRoot != prefix+"/libexec" {
		t.Fatal("custom helper prefix not installed", sample.HelperRoot, err)
	}
	rc, err := os.ReadFile(filepath.Join(dir, prefix, service))
	if err != nil || !bytes.Contains(rc, []byte(prefix+"/sbin/vmlabd")) {
		t.Fatal("custom service prefix not installed", err)
	}
	// make install-skill replaces a copy an earlier release installed with a
	// link to the installed skill, and refuses to replace another skill.
	skills := t.TempDir()
	if err = os.MkdirAll(filepath.Join(skills, "vmlab"), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(skills, "vmlab/SKILL.md"), []byte("---\nname: other\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	installSkill := func() ([]byte, error) {
		cmd := exec.CommandContext(ctx, "make", "install-skill", "SKILLS_DIR="+skills, "PREFIX="+filepath.Join(dir, prefix))
		cmd.Dir = ".."
		return cmd.CombinedOutput()
	}
	if out, skillErr := installSkill(); skillErr == nil || !bytes.Contains(out, []byte("is not a vmlab skill")) {
		t.Fatalf("replaced another skill: %s %v", out, skillErr)
	}
	if err = os.WriteFile(filepath.Join(skills, "vmlab/SKILL.md"), []byte("---\nname: vmlab\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if out, skillErr := installSkill(); skillErr != nil {
		t.Fatalf("install-skill: %s %v", out, skillErr)
	}
	if target, linkErr := os.Readlink(filepath.Join(skills, "vmlab")); linkErr != nil || target != filepath.Join(dir, prefix, "share/vmlab/skills/vmlab") {
		t.Fatal("skill not linked", target, linkErr)
	}
	configPath := filepath.Join(dir, prefix, "etc/vmlab.toml")
	if err := os.WriteFile(configPath, []byte("keep existing config\n"), 0600); err != nil {
		t.Fatal(err)
	}
	install()
	b, err := os.ReadFile(configPath)
	if err != nil || string(b) != "keep existing config\n" {
		t.Fatal("configuration overwritten", err)
	}
}

// testPublicKey is a throwaway ed25519 key with no private half kept.
const testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFshvXtKYM7jaPWBGNZKrlCdPfCobBOIt9+VhWyGtnTZ lab@test"
