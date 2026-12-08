package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"vmlab/internal/fat"
	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

func TestUserKeysReachGuests(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	vm, err := c.create(protocol.Request{
		Name:      "mine",
		Template:  "base",
		Kernel:    "debug",
		PublicKey: "  " + userPublicKey + "\n",
	})
	if err != nil || vm.PublicKey != userPublicKey {
		t.Fatal(vm.PublicKey, err)
	}
	kern, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "guest")
	if err = makeGuestRoot(root); err != nil {
		t.Fatal(err)
	}
	authorized := func() string {
		t.Helper()
		if err := c.configureGuest(vm, kern, root); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(root, "root/.ssh/authorized_keys"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := authorized(); got != testPublicKey+"\n"+userPublicKey+"\n" {
		t.Fatal(got)
	}
	// The host file is read at each start, and a key in both is written once.
	writeTest(t, c.Config.SSHAuthorizedKeys, "# team\n"+userPublicKey+"\n\n"+testPublicKey+"\n")
	if got := authorized(); got != userPublicKey+"\n"+testPublicKey+"\n" {
		t.Fatal(got)
	}
	// Seeded guests get the same lines.
	if keys, err := c.authorizedKeys(vm); err != nil || strings.Join(keys, "\n") != userPublicKey+"\n"+testPublicKey {
		t.Fatal(keys, err)
	}
	// A damaged record or host file stops the start instead of locking SSH out.
	writeTest(t, c.Config.SSHAuthorizedKeys, "not a key\n")
	if err := c.configureGuest(vm, kern, root); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatal(err)
	}
}

func TestCreateRequiresAnSSHKey(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.SSHAuthorizedKeys = ""
	create := func(r protocol.Request) error {
		r.Template, r.Kernel = "base", "debug"
		_, err := c.create(r)
		return err
	}
	if err := create(protocol.Request{Name: "keyless"}); err == nil || !strings.Contains(err.Error(), "no SSH key would reach the guest") {
		t.Fatal(err)
	}
	if err := create(protocol.Request{Name: "options", PublicKey: `command="/bin/sh" ` + userPublicKey}); err == nil || !strings.Contains(err.Error(), "no options") {
		t.Fatal(err)
	}
	if err := create(protocol.Request{Name: "two", PublicKey: userPublicKey + "\n" + testPublicKey}); err == nil || !strings.Contains(err.Error(), "one line") {
		t.Fatal(err)
	}
	if err := create(protocol.Request{Name: "console-only", NoSSHKey: true}); err != nil {
		t.Fatal(err)
	}
	if err := create(protocol.Request{Name: "user", PublicKey: userPublicKey}); err != nil {
		t.Fatal(err)
	}
	// A bad host file fails creation even when the user sent a key.
	c.Config.SSHAuthorizedKeys = filepath.Join(dir, "bad_keys")
	writeTest(t, c.Config.SSHAuthorizedKeys, `from="10.0.0.1" `+testPublicKey+"\n")
	if err := create(protocol.Request{Name: "bad-host", PublicKey: userPublicKey}); err == nil || !strings.Contains(err.Error(), "bad_keys") {
		t.Fatal(err)
	}
}

func TestDoctorReportsSSHKeys(t *testing.T) {
	dir, _, c := testController(t)
	if check := c.sshKeysCheck(); !check.OK || check.Warn || !strings.Contains(check.Detail, "1 key") {
		t.Fatal(check)
	}
	writeTest(t, c.Config.SSHAuthorizedKeys, "# none yet\n")
	if check := c.sshKeysCheck(); !check.OK || !check.Warn {
		t.Fatal(check)
	}
	writeTest(t, c.Config.SSHAuthorizedKeys, "bad\n")
	if check := c.sshKeysCheck(); check.OK {
		t.Fatal(check)
	}
	c.Config.SSHAuthorizedKeys = filepath.Join(dir, "missing")
	if check := c.sshKeysCheck(); check.OK {
		t.Fatal(check)
	}
	c.Config.SSHAuthorizedKeys = ""
	if check := c.sshKeysCheck(); !check.OK || !check.Warn || !strings.Contains(check.Detail, "unset") {
		t.Fatal(check)
	}
}

// run start creates its VM from a rebuilt request, which must keep the
// creator's key and --no-ssh-key.
func TestRunStartKeepsTheCreatorsKey(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	c.Config.SSHAuthorizedKeys = ""
	run := func(r protocol.Request) protocol.Response {
		r.Version, r.Operation, r.Template, r.Kernel = protocol.Version, protocol.RunStart, "base", "debug"
		return c.Handle(context.Background(), r)
	}
	if r := run(protocol.Request{Name: "keyless"}); r.OK || !strings.Contains(r.Message, "no SSH key would reach the guest") {
		t.Fatal(r)
	}
	if r := run(protocol.Request{Name: "console-only", NoSSHKey: true}); !r.OK {
		t.Fatal(r)
	}
	if r := run(protocol.Request{Name: "mine", PublicKey: userPublicKey}); !r.OK {
		t.Fatal(r)
	}
	vm, err := c.load("mine")
	if err != nil || vm.PublicKey != userPublicKey || !vm.Disposable {
		t.Fatal(vm.PublicKey, vm.Disposable, err)
	}
}

// vmlab owns a guest's authorized_keys, so a key removed from the host file
// is revoked at the next start, unless the VM was created with --no-ssh-key.
func TestRemovedKeysAreRevoked(t *testing.T) {
	dir, _, c := testController(t)
	seed(t, c, dir)
	kern, err := c.namedKernel("debug")
	if err != nil {
		t.Fatal(err)
	}
	hostKeys := c.Config.SSHAuthorizedKeys
	managed, err := c.create(protocol.Request{
		Name:     "managed",
		Template: "base",
		Kernel:   "debug",
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Config.SSHAuthorizedKeys = ""
	unmanaged, err := c.create(protocol.Request{
		Name:     "unmanaged",
		Template: "base",
		Kernel:   "debug",
		NoSSHKey: true,
	})
	if err != nil || !unmanaged.NoSSHKey {
		t.Fatal(unmanaged.NoSSHKey, err)
	}
	c.Config.SSHAuthorizedKeys = hostKeys
	for _, tc := range []struct {
		v       model.VM
		hostKey string
		want    string
	}{
		{managed, testPublicKey + "\n", testPublicKey + "\n"},
		{managed, "# revoked\n", ""},
		// A --no-ssh-key VM gets the host's keys while there are some...
		{unmanaged, testPublicKey + "\n", testPublicKey + "\n"},
		// ...and keeps what its template has when there are none.
		{unmanaged, "", "template key\n"},
	} {
		root := filepath.Join(t.TempDir(), "guest")
		if err := makeGuestRoot(root); err != nil {
			t.Fatal(err)
		}
		writeTest(t, filepath.Join(root, "root/.ssh/authorized_keys"), "template key\n")
		writeTest(t, hostKeys, tc.hostKey)
		if err := c.configureGuest(tc.v, kern, root); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "root/.ssh/authorized_keys")); err != nil || string(b) != tc.want {
			t.Fatalf("%s with host keys %q: %q %v", tc.v.Name, tc.hostKey, b, err)
		}
		files, err := c.seedFiles(tc.v, kern, mustKeys(t, c, tc.v))
		if err != nil {
			t.Fatal(err)
		}
		seeded := slices.IndexFunc(files, func(f fat.File) bool { return f.Path == "vmlab/authorized_keys" })
		if tc.want == "template key\n" {
			if seeded >= 0 {
				t.Fatal("seed replaces the keys of a --no-ssh-key VM")
			}
		} else if seeded < 0 || string(files[seeded].Data) != tc.want {
			t.Fatal(tc.v.Name, files)
		}
	}
}

func mustKeys(t *testing.T, c *Controller, vm model.VM) []string {
	t.Helper()
	keys, err := c.authorizedKeys(vm)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}
