package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"vmlab/internal/model"
	"vmlab/internal/protocol"
)

type sshResult struct{ out, text string }

// fakeWaiter plays back VM states and ssh results; the last of each repeats.
func fakeWaiter(release string, vms []model.VM, ssh []sshResult) (*waiter, *time.Duration) {
	elapsed := time.Duration(0)
	base := time.Unix(1000, 0)
	next := func(i *int, n int) int {
		k := min(*i, n-1)
		*i++
		return k
	}
	var statusCalls, sshCalls int
	return &waiter{
		status: func(context.Context) (model.VM, protocol.Response, error) {
			vm := vms[next(&statusCalls, len(vms))]
			return vm, protocol.Success("VM status", vm), nil
		},
		release: func(context.Context, model.VM) (string, error) { return release, nil },
		ssh: func(context.Context, model.VM) (string, string, error) {
			r := ssh[next(&sshCalls, len(ssh))]
			if r.text != "" {
				return "", r.text, errors.New("exit status 255")
			}
			return r.out, "", nil
		},
		now:   func() time.Time { return base.Add(elapsed) },
		sleep: func(_ context.Context, d time.Duration) { elapsed += d },
	}, &elapsed
}

func TestWait(t *testing.T) {
	created := model.VM{Name: "case", Phase: model.Created}
	running := model.VM{
		Name:    "case",
		Address: "192.0.2.10",
		Phase:   model.Running,
	}
	panicked := running
	panicked.GuestState = "guest-panicked"
	stopped := model.VM{
		Name:       "case",
		Phase:      model.Stopped,
		ExitReason: model.ExitReboot,
	}
	refused := sshResult{text: "connect to host 192.0.2.10 port 22: Connection refused"}
	denied := sshResult{text: "root@192.0.2.10: Permission denied (publickey)."}
	dropped := sshResult{text: "kex_exchange_identification: read: Connection reset by peer"}
	for _, tc := range []struct {
		name    string
		ssh     bool
		release string
		vms     []model.VM
		results []sshResult
		want    string
		seconds float64
	}{
		{"running", false, "", []model.VM{running}, nil, "", 0},
		{"starts later", false, "", []model.VM{created, created, running}, nil, "", 4},
		{"never starts", false, "", []model.VM{created}, nil, "not ready after 1m30s: VM case is created", 90},
		{"ssh", true, "", []model.VM{running}, []sshResult{refused, refused, {out: "15.2"}}, "", 4},
		{"ssh never", true, "", []model.VM{running}, []sshResult{refused}, "Connection refused", 90},
		{"release", true, "6.12.0", []model.VM{running}, []sshResult{{out: "6.1.0"}, refused, {out: "6.12.0"}}, "", 4},
		{"wrong release", true, "6.12.0", []model.VM{running}, []sshResult{{out: "6.1.0"}}, "runs kernel 6.1.0, not 6.12.0", 90},
		{"stops", true, "", []model.VM{running, stopped}, []sshResult{refused}, "VM case is stopped: reboot", 2},
		{"panics", true, "", []model.VM{running, panicked}, []sshResult{refused}, "panicked", 2},
		{"denied for a while", true, "", []model.VM{running}, []sshResult{denied, denied, {out: "x"}}, "", 4},
		{"denied", true, "", []model.VM{running}, []sshResult{denied}, "keeps refusing the SSH key", 60},
		// sshd penalizes the failed logins and drops later connections.
		{"denied then penalized", true, "", []model.VM{running}, []sshResult{denied, denied, dropped}, "keeps refusing the SSH key", 60},
		{"dropped while booting", true, "", []model.VM{running}, []sshResult{dropped}, "not ready after 1m30s", 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, elapsed := fakeWaiter(tc.release, tc.vms, tc.results)
			_, err := w.wait(context.Background(), tc.ssh, 90*time.Second)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatal(err)
			}
			if elapsed.Seconds() != tc.seconds {
				t.Fatal(elapsed)
			}
		})
	}
}

func TestWaitOutput(t *testing.T) {
	stopped := model.VM{Name: "case", Phase: model.Stopped}
	w, _ := fakeWaiter("", []model.VM{stopped}, nil)
	var out bytes.Buffer
	err := runWait(context.Background(), *w, &out, true, "case", false, time.Second)
	var exit *ExitError
	var response protocol.Response
	if !errors.As(err, &exit) || exit.Code != 2 || json.Unmarshal(out.Bytes(), &response) != nil || response.OK || !strings.Contains(response.Message, "is stopped") {
		t.Fatal(err, out.String())
	}
	out.Reset()
	if err = runWait(context.Background(), *w, &out, false, "case", false, time.Second); err == nil || errors.As(err, &exit) && exit == nil || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	w, _ = fakeWaiter("", []model.VM{{Name: "case", Phase: model.Running}}, nil)
	if err = runWait(context.Background(), *w, &out, false, "case", false, time.Second); err != nil || out.String() != "VM case is ready\n" {
		t.Fatal(err, out.String())
	}
	out.Reset()
	if err = runWait(context.Background(), *w, &out, true, "case", false, time.Second); err != nil || !strings.Contains(out.String(), `"phase": "running"`) {
		t.Fatal(err, out.String())
	}
}

func TestIdentityDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv(IdentityVariable, "")
	write := func(p, body string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	check := func(flag, want, message string) {
		t.Helper()
		got, err := resolveIdentity(flag)
		if got != want || message == "" && err != nil || message != "" && (err == nil || !strings.Contains(err.Error(), message)) {
			t.Fatal(got, err)
		}
	}
	check("", "", "")
	env, file := write(filepath.Join(dir, "env-key"), "k"), write(filepath.Join(dir, "file-key"), "k")
	settings := filepath.Join(dir, "config/vmlab/client.toml")
	write(settings, "identity = \"~/file-key\"\n")
	check("", file, "")
	t.Setenv(IdentityVariable, env)
	check("", env, "")
	check("relative-flag", "relative-flag", "")
	t.Setenv(IdentityVariable, "relative")
	check("", "", "must be absolute")
	t.Setenv(IdentityVariable, filepath.Join(dir, "missing"))
	check("", "", "VMLAB_IDENTITY")
	t.Setenv(IdentityVariable, dir)
	check("", "", "not a regular file")
	t.Setenv(IdentityVariable, "")
	write(settings, "identity = \"/k\"\nkey = 1\n")
	check("", "", "client.toml: unknown setting: key (line 2)")
}

func TestPublicKeyDefaults(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv(IdentityVariable, "")
	t.Setenv(PublicKeyVariable, "")
	write := func(p, body string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := strings.Replace(testPublicKey, "lab@test", "other", 1)
	check := func(flag, wantPath, message string) {
		t.Helper()
		key, path, err := resolvePublicKey(flag)
		if path != wantPath || message == "" && err != nil || message != "" && (err == nil || !strings.Contains(err.Error(), message)) {
			t.Fatal(key, path, err)
		}
		if wantPath != "" && !strings.HasPrefix(key, "ssh-ed25519 ") {
			t.Fatal(key)
		}
	}
	// Nothing configured: no key, and no error.
	check("", "", "")
	// The identity's .pub file, but only if it exists.
	identity := write(filepath.Join(dir, "keys/id"), "private")
	t.Setenv(IdentityVariable, identity)
	check("", "", "")
	idPub := write(identity+".pub", testPublicKey+"\n")
	check("", idPub, "")
	// client.toml, then the environment, then the flag override it.
	settings := filepath.Join(dir, "config/vmlab/client.toml")
	filePub := write(filepath.Join(dir, "file.pub"), other)
	write(settings, "public_key = \"~/file.pub\"\n")
	check("", filePub, "")
	envPub := write(filepath.Join(dir, "env.pub"), other)
	t.Setenv(PublicKeyVariable, envPub)
	check("", envPub, "")
	flagPub := write(filepath.Join(dir, "flag.pub"), other)
	check(flagPub, flagPub, "")
	// A named key that is missing or invalid is an error, not a fallback.
	t.Setenv(PublicKeyVariable, filepath.Join(dir, "missing.pub"))
	check("", "", "VMLAB_PUBLIC_KEY")
	t.Setenv(PublicKeyVariable, identity)
	check("", "", "not an OpenSSH public key")
	t.Setenv(PublicKeyVariable, write(filepath.Join(dir, "opts.pub"), `command="/bin/sh" `+testPublicKey))
	check("", "", "no options")
	t.Setenv(PublicKeyVariable, write(filepath.Join(dir, "private"), "-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbg==\n-----END OPENSSH PRIVATE KEY-----\n"))
	check("", "", "private key")
}

func TestSSHOptions(t *testing.T) {
	vm := model.VM{Address: "192.0.2.10", Phase: model.Running}
	_, args, err := RemoteArgs("ssh", vm, Remote{Options: []string{"ConnectTimeout=3", "LogLevel=DEBUG1"}}, nil)
	if err != nil || slices.Index(args, "ConnectTimeout=3") > slices.Index(args, "ConnectTimeout=10") || slices.Index(args, "LogLevel=DEBUG1") > slices.Index(args, "LogLevel=ERROR") {
		t.Fatal(args, err)
	}
	for _, bad := range []string{"ProxyCommand=x", "StrictHostKeyChecking=yes", "ConnectTimeout", "ConnectTimeout=", "ConnectTimeout=1 -oProxyCommand=x", "LocalCommand=ls", "connecttimeout=3"} {
		if _, _, err := RemoteArgs("ssh", vm, Remote{Options: []string{bad}}, nil); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestWaitHintsAtAMissingHook(t *testing.T) {
	seeded := model.VM{
		Name:          "case",
		Template:      "zroot-15",
		ProvisionMode: model.ProvisionSeed,
		Address:       "192.0.2.10",
		Phase:         model.Running,
	}
	refused := []sshResult{{text: "ssh: connect to host 192.0.2.10 port 22: Connection refused"}}
	for _, tc := range []struct {
		name   string
		vm     model.VM
		serial []string
		hint   bool
	}{
		{"no marker", seeded, []string{"Starting devd."}, true},
		{"marker", seeded, []string{"vmlab: seed applied"}, false},
		{"mount", model.VM{
			Name:    "case",
			Address: "192.0.2.10",
			Phase:   model.Running,
		}, nil, false},
	} {
		w, _ := fakeWaiter("", []model.VM{tc.vm}, refused)
		w.serial = func(context.Context) ([]string, error) { return tc.serial, nil }
		_, err := w.wait(context.Background(), true, 10*time.Second)
		if err == nil || strings.Contains(err.Error(), "vmlab rc.d hook") != tc.hint {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
