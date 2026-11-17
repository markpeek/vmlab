//go:build lab && freebsd

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"bhyve-automation-go/internal/config"
	"bhyve-automation-go/internal/protocol"
	"bhyve-automation-go/internal/runner"
)

// This opt-in test uses only newly created files and temporary md devices. It
// needs root for GEOM and mounts, but neither virtualization nor a guest image.
func TestNativeFileStorage(t *testing.T) {
	if os.Getenv("BHYVE_LAB_STORAGE_TEST") != "1" {
		t.Skip("set BHYVE_LAB_STORAGE_TEST=1 for native file-storage acceptance")
	}
	if os.Geteuid() != 0 {
		t.Fatal("native storage acceptance requires root")
	}
	dir, err := os.MkdirTemp("", "blg-storage-native-")
	if err != nil {
		t.Fatal(err)
	}
	t.Log("native storage evidence:", dir)
	t.Cleanup(func() {
		if !t.Failed() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
		}
	})
	cfg := config.Default()
	cfg.SocketPath = filepath.Join(dir, "run/s")
	cfg.StateRoot = filepath.Join(dir, "state")
	cfg.StorageBackend = "file"
	cfg.DumpSize = "1M"
	cfg.AllowedImportRoots = []string{dir}
	c, err := New(cfg, &runner.Real{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.initHost(true); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(c.Config.StorageRoot, "fixture.raw")
	if err := allocateImage(nil, source, 64<<20); err != nil {
		t.Fatal(err)
	}
	fixtureMount := filepath.Join(dir, "fixture-mount")
	if err := os.Mkdir(fixtureMount, 0700); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.releaseImage(source, fixtureMount); err != nil {
			t.Error("fixture cleanup:", err)
		}
	}()
	err = c.withImage(source, fixtureMount, func(device string) error {
		for _, cmd := range [][]string{{"/sbin/gpart", "create", "-s", "gpt", device}, {"/sbin/gpart", "add", "-t", "freebsd-ufs", device}, {"/sbin/newfs", "-U", device + "p1"}, {"/sbin/mount", "-t", "ufs", device + "p1", fixtureMount}} {
			if _, err := c.run(cmd[0], cmd[1:]...); err != nil {
				return err
			}
		}
		var writeErr error
		for _, name := range []string{"etc", "boot"} {
			writeErr = errors.Join(writeErr, os.MkdirAll(filepath.Join(fixtureMount, name), 0755))
		}
		_, unmountErr := c.run("/sbin/umount", fixtureMount)
		return errors.Join(writeErr, unmountErr)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.importTemplate(protocol.Request{Name: "native-base", Source: source}); err != nil {
		t.Fatal(err)
	}
	symbols := filepath.Join(dir, "native-symbols")
	writeTest(t, filepath.Join(symbols, "kernel"), "native test kernel")
	writeTest(t, filepath.Join(symbols, "kernel.debug"), "native test symbols")
	if _, err = c.registerSymbols(protocol.Request{Name: "native-symbols", Source: symbols, Kind: "bundle"}); err != nil {
		t.Fatal(err)
	}
	v, err := c.create(protocol.Request{Name: "native-file", Template: "native-base", Symbols: "native-symbols", Disposable: true})
	if err != nil {
		t.Fatal(err)
	}
	mountpoint := filepath.Join(c.runtime(v.Name), "mount")
	defer func() {
		if exists(v.Disk) {
			if err := c.releaseImage(v.Disk, mountpoint); err != nil {
				t.Error("VM cleanup:", err)
			}
		}
	}()
	if err = c.prepareGuest(v); err != nil {
		t.Fatal(err)
	}
	err = c.withImage(v.Disk, mountpoint, func(device string) error {
		if _, err := c.run("/sbin/mount", "-r", "-t", "ufs", device+"p1", mountpoint); err != nil {
			return err
		}
		got, readErr := os.ReadFile(filepath.Join(mountpoint, "boot/kernel/kernel"))
		_, unmountErr := c.run("/sbin/umount", mountpoint)
		if readErr == nil && string(got) != "native test kernel" {
			t.Error("prepared kernel does not match")
		}
		return errors.Join(readErr, unmountErr)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Cleanup must finish before the successful-test cleanup removes backing files.
	if err = c.removeDisks(v); err != nil {
		t.Fatal(err)
	}
	if err = c.removeTemplate(protocol.Request{Name: "native-base", Confirm: true}); err != nil {
		t.Fatal(err)
	}
	if err = c.checkFileStorage(); err != nil {
		t.Fatal(err)
	}
}
