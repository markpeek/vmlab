package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"vmlab/internal/config"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
)

type handler struct{ calls int }

func (h *handler) Handle(_ context.Context, r protocol.Request) protocol.Response {
	h.calls++
	return protocol.Success(string(r.Operation), []string{})
}
func TestSocketRequests(t *testing.T) {
	for _, scenario := range []struct {
		name, input string
		ok          bool
		calls       int
	}{{"success", "{\"version\":4,\"operation\":\"template_list\"}\n", true, 1}, {"bad version", "{\"version\":1,\"operation\":\"template_list\"}\n", false, 0}, {"malformed", "{\n", false, 0}} {
		t.Run(scenario.name, func(t *testing.T) {
			server, client := net.Pipe()
			defer func() { _ = client.Close() }()
			h := &handler{}
			done := make(chan error, 1)
			go func() { defer func() { _ = server.Close() }(); done <- Serve(context.Background(), server, h) }()
			if _, err := client.Write([]byte(scenario.input)); err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(client).ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			var r protocol.Response
			if err = json.Unmarshal(line, &r); err != nil {
				t.Fatal(err)
			}
			if r.OK != scenario.ok {
				t.Fatal(string(line))
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			if h.calls != scenario.calls {
				t.Fatal(h.calls)
			}
		})
	}
}

// identityHandler records the identity each request's context carries.
type identityHandler struct {
	id peer.Identity
	ok bool
}

func (h *identityHandler) Handle(ctx context.Context, r protocol.Request) protocol.Response {
	h.id, h.ok = peer.FromContext(ctx)
	return protocol.Success(string(r.Operation), []string{})
}

func TestRequestsCarryTheCallersIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	h := &identityHandler{}
	done := make(chan error, 1)
	go func() { defer func() { _ = conn.Close() }(); done <- Serve(identify(context.Background(), conn, h)) }()
	if _, err = client.Write([]byte("{\"version\":4,\"operation\":\"template_list\"}\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = bufio.NewReader(client).ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if !h.ok || h.id.UID != uint32(os.Geteuid()) {
		t.Fatalf("identity %+v (%v), want uid %d", h.id, h.ok, os.Geteuid())
	}
}

func TestUnreadableCredentialsAreRefused(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	h := &handler{}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = server.Close() }()
		done <- Serve(context.Background(), server, refuse{errors.New("read peer credentials: no")})
	}()
	if _, err := client.Write([]byte("{\"version\":4,\"operation\":\"template_list\"}\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var r protocol.Response
	if err = json.Unmarshal(line, &r); err != nil {
		t.Fatal(err)
	}
	if r.OK || !strings.Contains(string(line), "peer credentials") || h.calls != 0 {
		t.Fatalf("got %s", line)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOversizeAndTruncation(t *testing.T) {
	for _, body := range []string{strings.Repeat("x", protocol.MaxRequest+1) + "\n", "{"} {
		server, client := net.Pipe()
		h := &handler{}
		done := make(chan error, 1)
		go func() { defer func() { _ = server.Close() }(); done <- Serve(context.Background(), server, h) }()
		_, _ = client.Write([]byte(body))
		_ = client.Close()
		if err := <-done; err == nil {
			t.Fatal("accepted invalid framing")
		}
		if h.calls != 0 {
			t.Fatal("dispatched invalid frame")
		}
	}
}
func TestPrepareSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "vmlab-socket-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "control.sock")
	if err = PrepareSocket(path); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if PrepareSocket(path) == nil {
		t.Fatal("removed regular file")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if PrepareSocket(path) == nil {
		t.Fatal("removed live socket")
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err = PrepareSocket(path); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if PrepareSocket("relative") == nil {
		t.Fatal("accepted relative path")
	}
}
func TestTightenTreeRemovesGroupWrite(t *testing.T) {
	top := t.TempDir()
	if err := os.Chmod(top, os.ModeSetgid|0770); err != nil {
		t.Fatal(err)
	}
	paths := map[string]os.FileMode{"vms": 0770, "vms/old.json": 0660, "shares": 0700, "shares/guest": 0777}
	for _, p := range []string{"vms", "shares", "shares/guest"} {
		if err := os.Mkdir(filepath.Join(top, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(top, "vms/old.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for p, m := range paths {
		if err := os.Chmod(filepath.Join(top, p), m); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(top, "vms/link")); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(top, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err = os.Chmod(filepath.Join(top, "console.sock"), 0660); err != nil {
		t.Fatal(err)
	}
	if err = tightenTree(top, nil, filepath.Join(top, "shares")); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{".": os.ModeSetgid | 0750, "vms": 0750, "vms/old.json": 0640, "shares/guest": 0777, "console.sock": 0660} {
		info, err := os.Lstat(filepath.Join(top, p))
		if err != nil || info.Mode()&(os.ModePerm|os.ModeSetgid) != want {
			t.Fatal(p, info.Mode(), err)
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0666 {
		t.Fatal("followed a symlink out of the tree", info.Mode())
	}
}
func TestTightenTreeFollowsSymlinkedRoot(t *testing.T) {
	target := t.TempDir()
	for _, p := range []string{"vms", "shares/guest"} {
		if err := os.MkdirAll(filepath.Join(target, p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for p, m := range map[string]os.FileMode{"vms": 0770, "shares/guest": 0777} {
		if err := os.Chmod(filepath.Join(target, p), m); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := tightenTree(link, nil, filepath.Join(link, "shares")); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{"vms": 0750, "shares/guest": 0777} {
		info, err := os.Stat(filepath.Join(target, p))
		if err != nil || info.Mode().Perm() != want {
			t.Fatal(p, info.Mode(), err)
		}
	}
}

func TestPrepareDirectoriesMigratesExternalFileStorage(t *testing.T) {
	top := t.TempDir()
	cfg := config.Default()
	cfg.StateRoot = filepath.Join(top, "state")
	cfg.ArtifactRoot = filepath.Join(top, "artifacts")
	cfg.SocketPath = filepath.Join(top, "run/s")
	cfg.StorageBackend = config.StorageFile
	cfg.StorageRoot = filepath.Join(top, "external-storage")
	cfg.Normalize()
	for _, dir := range []string{filepath.Join(cfg.StateRoot, "vms"), filepath.Join(cfg.StateRoot, "shares/guest"), filepath.Join(cfg.StorageRoot, "vms/old")} {
		if err := os.MkdirAll(dir, 0770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0770); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(cfg.StorageRoot, "vms/old/disk.raw")
	if err := os.WriteFile(image, []byte("image"), 0660); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(image, 0660); err != nil {
		t.Fatal(err)
	}
	share := filepath.Join(cfg.StateRoot, "shares/guest")
	if err := os.Chmod(share, 0777); err != nil {
		t.Fatal(err)
	}
	if err := prepareDirectories(cfg, os.Getgid()); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{cfg.StateRoot: 0750, cfg.RuntimeRoot(): 0750, cfg.StorageRoot: 0700, filepath.Dir(image): 0750, image: 0640, share: 0777} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatal(path, info.Mode(), want)
		}
	}
}

// systemd resets a RuntimeDirectory to root:root at every start; the runtime
// tree gets its group back. The test moves entries between two of the
// caller's own groups instead of from root.
func TestTightenTreeRestoresRuntimeGroup(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	from, to := os.Getgid(), -1
	for _, g := range groups {
		if g != from {
			to = g
			break
		}
	}
	if to < 0 {
		t.Skip("needs membership of a second group")
	}
	top := t.TempDir()
	vm := filepath.Join(top, "vms/a")
	if err = os.MkdirAll(filepath.Join(vm, "qemu"), 0750); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(vm, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	outside := filepath.Join(t.TempDir(), "outside")
	if err = os.WriteFile(outside, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// BSD file systems give a new file its directory's group, which can be
	// the group the test moves to.
	if err = os.Chown(outside, -1, from); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(vm, "link")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(vm, "other.log")
	if err = os.WriteFile(other, nil, 0640); err != nil {
		t.Fatal(err)
	}
	if err = os.Chown(other, -1, to); err != nil {
		t.Fatal(err)
	}
	if err = tightenTree(top, &groupChange{from: from, to: to}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{top, filepath.Join(top, "vms"), vm, filepath.Join(vm, "qemu"), filepath.Join(vm, "console.sock"), filepath.Join(vm, "link"), other} {
		var st syscall.Stat_t
		if err = syscall.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		if int(st.Gid) != to {
			t.Fatal(p, "group", st.Gid, "want", to)
		}
	}
	var st syscall.Stat_t
	if err = syscall.Stat(outside, &st); err != nil || int(st.Gid) != from {
		t.Fatal("followed a symlink out of the tree", st.Gid, err)
	}
}
