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
	}{{"success", "{\"version\":3,\"operation\":\"template_list\"}\n", true, 1}, {"bad version", "{\"version\":1,\"operation\":\"template_list\"}\n", false, 0}, {"malformed", "{\n", false, 0}} {
		t.Run(scenario.name, func(t *testing.T) {
			server, client := net.Pipe()
			defer func() { _ = client.Close() }()
			h := &handler{}
			done := make(chan error, 1)
			go func() { defer func() { _ = server.Close() }(); done <- Serve(context.Background(), server, h) }()
			if _, e := client.Write([]byte(scenario.input)); e != nil {
				t.Fatal(e)
			}
			line, e := bufio.NewReader(client).ReadBytes('\n')
			if e != nil {
				t.Fatal(e)
			}
			var r protocol.Response
			if e = json.Unmarshal(line, &r); e != nil {
				t.Fatal(e)
			}
			if r.OK != scenario.ok {
				t.Fatal(string(line))
			}
			if e = <-done; e != nil {
				t.Fatal(e)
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
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = l.Close() }()
	client, e := net.Dial("unix", path)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = client.Close() }()
	conn, e := l.AcceptUnix()
	if e != nil {
		t.Fatal(e)
	}
	h := &identityHandler{}
	done := make(chan error, 1)
	go func() { defer func() { _ = conn.Close() }(); done <- Serve(identify(context.Background(), conn, h)) }()
	if _, e = client.Write([]byte("{\"version\":3,\"operation\":\"template_list\"}\n")); e != nil {
		t.Fatal(e)
	}
	if _, e = bufio.NewReader(client).ReadBytes('\n'); e != nil {
		t.Fatal(e)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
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
	if _, e := client.Write([]byte("{\"version\":3,\"operation\":\"template_list\"}\n")); e != nil {
		t.Fatal(e)
	}
	line, e := bufio.NewReader(client).ReadBytes('\n')
	if e != nil {
		t.Fatal(e)
	}
	var r protocol.Response
	if e = json.Unmarshal(line, &r); e != nil {
		t.Fatal(e)
	}
	if r.OK || !strings.Contains(string(line), "peer credentials") || h.calls != 0 {
		t.Fatalf("got %s", line)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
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
		if e := <-done; e == nil {
			t.Fatal("accepted invalid framing")
		}
		if h.calls != 0 {
			t.Fatal("dispatched invalid frame")
		}
	}
}
func TestPrepareSocket(t *testing.T) {
	dir, e := os.MkdirTemp("/tmp", "vmlab-socket-")
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	p := filepath.Join(dir, "control.sock")
	if e = PrepareSocket(p); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(p, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	if PrepareSocket(p) == nil {
		t.Fatal("removed regular file")
	}
	if e = os.Remove(p); e != nil {
		t.Fatal(e)
	}
	l, e := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: p})
	if e != nil {
		t.Fatal(e)
	}
	l.SetUnlinkOnClose(false)
	if PrepareSocket(p) == nil {
		t.Fatal("removed live socket")
	}
	if e = l.Close(); e != nil {
		t.Fatal(e)
	}
	if e = PrepareSocket(p); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Lstat(p); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if PrepareSocket("relative") == nil {
		t.Fatal("accepted relative path")
	}
}
func TestTightenTreeRemovesGroupWrite(t *testing.T) {
	top := t.TempDir()
	if e := os.Chmod(top, os.ModeSetgid|0770); e != nil {
		t.Fatal(e)
	}
	paths := map[string]os.FileMode{"vms": 0770, "vms/old.json": 0660, "shares": 0700, "shares/guest": 0777}
	for _, p := range []string{"vms", "shares", "shares/guest"} {
		if e := os.Mkdir(filepath.Join(top, p), 0700); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.WriteFile(filepath.Join(top, "vms/old.json"), []byte("{}"), 0600); e != nil {
		t.Fatal(e)
	}
	for p, m := range paths {
		if e := os.Chmod(filepath.Join(top, p), m); e != nil {
			t.Fatal(e)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if e := os.WriteFile(outside, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(outside, 0666); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(top, "vms/link")); e != nil {
		t.Fatal(e)
	}
	listener, e := net.Listen("unix", filepath.Join(top, "console.sock"))
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = listener.Close() }()
	if e = os.Chmod(filepath.Join(top, "console.sock"), 0660); e != nil {
		t.Fatal(e)
	}
	if e = tightenTree(top, nil, filepath.Join(top, "shares")); e != nil {
		t.Fatal(e)
	}
	for p, want := range map[string]os.FileMode{".": os.ModeSetgid | 0750, "vms": 0750, "vms/old.json": 0640, "shares/guest": 0777, "console.sock": 0660} {
		info, e := os.Lstat(filepath.Join(top, p))
		if e != nil || info.Mode()&(os.ModePerm|os.ModeSetgid) != want {
			t.Fatal(p, info.Mode(), e)
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0666 {
		t.Fatal("followed a symlink out of the tree", info.Mode())
	}
}
func TestTightenTreeFollowsSymlinkedRoot(t *testing.T) {
	target := t.TempDir()
	for _, p := range []string{"vms", "shares/guest"} {
		if e := os.MkdirAll(filepath.Join(target, p), 0700); e != nil {
			t.Fatal(e)
		}
	}
	for p, m := range map[string]os.FileMode{"vms": 0770, "shares/guest": 0777} {
		if e := os.Chmod(filepath.Join(target, p), m); e != nil {
			t.Fatal(e)
		}
	}
	link := filepath.Join(t.TempDir(), "state")
	if e := os.Symlink(target, link); e != nil {
		t.Fatal(e)
	}
	if e := tightenTree(link, nil, filepath.Join(link, "shares")); e != nil {
		t.Fatal(e)
	}
	for p, want := range map[string]os.FileMode{"vms": 0750, "shares/guest": 0777} {
		info, e := os.Stat(filepath.Join(target, p))
		if e != nil || info.Mode().Perm() != want {
			t.Fatal(p, info.Mode(), e)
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
	groups, e := os.Getgroups()
	if e != nil {
		t.Fatal(e)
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
	if e = os.MkdirAll(filepath.Join(vm, "qemu"), 0750); e != nil {
		t.Fatal(e)
	}
	listener, e := net.Listen("unix", filepath.Join(vm, "console.sock"))
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = listener.Close() }()
	outside := filepath.Join(t.TempDir(), "outside")
	if e = os.WriteFile(outside, nil, 0600); e != nil {
		t.Fatal(e)
	}
	// BSD file systems give a new file its directory's group, which can be
	// the group the test moves to.
	if e = os.Chown(outside, -1, from); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink(outside, filepath.Join(vm, "link")); e != nil {
		t.Fatal(e)
	}
	other := filepath.Join(vm, "other.log")
	if e = os.WriteFile(other, nil, 0640); e != nil {
		t.Fatal(e)
	}
	if e = os.Chown(other, -1, to); e != nil {
		t.Fatal(e)
	}
	if e = tightenTree(top, &groupChange{from: from, to: to}); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{top, filepath.Join(top, "vms"), vm, filepath.Join(vm, "qemu"), filepath.Join(vm, "console.sock"), filepath.Join(vm, "link"), other} {
		var st syscall.Stat_t
		if e = syscall.Lstat(p, &st); e != nil {
			t.Fatal(e)
		}
		if int(st.Gid) != to {
			t.Fatal(p, "group", st.Gid, "want", to)
		}
	}
	var st syscall.Stat_t
	if e = syscall.Stat(outside, &st); e != nil || int(st.Gid) != from {
		t.Fatal("followed a symlink out of the tree", st.Gid, e)
	}
}
