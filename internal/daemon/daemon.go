// Package daemon serves one versioned request per local connection.
package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"vmlab/internal/config"
	"vmlab/internal/controller"
	"vmlab/internal/peer"
	"vmlab/internal/protocol"
	"vmlab/internal/runner"
	"vmlab/internal/upgrade"
)

func PrepareSocket(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("socket path must be absolute")
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to replace non-socket %s", path)
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("another process is listening on %s", path)
	}
	// Only a refused connection proves this is a stale socket.
	if !errors.Is(err, os.ErrNotExist) && !isRefused(err) {
		return err
	}
	return os.Remove(path)
}
func Run(ctx context.Context, cfg config.Config) error {
	if !cfg.DryRun && os.Geteuid() != 0 {
		return fmt.Errorf("daemon must run as root unless dry_run is enabled")
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := cfg.ResolveStorageRoots(); err != nil {
		return err
	}
	group, err := user.LookupGroup(cfg.SocketGroup)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return err
	}
	if err = prepareDirectories(cfg, gid); err != nil {
		return err
	}
	if err = PrepareSocket(cfg.SocketPath); err != nil {
		return err
	}
	c, err := controller.New(cfg, &runner.Real{DryRun: cfg.DryRun})
	if err != nil {
		return err
	}
	// The next release's vmlabd --check compares its settings with these.
	// Without them it reports less, so vmlabd starts anyway.
	if err = upgrade.Save(cfg); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "vmlabd: recording the settings for upgrades:", err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: cfg.SocketPath, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if err = os.Chown(cfg.SocketPath, -1, gid); err != nil {
		return err
	}
	if err = os.Chmod(cfg.SocketPath, 0660); err != nil {
		return err
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	go func() { <-ctx.Done(); _ = listener.Close() }()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = conn.Close() }()
			if err := Serve(identify(ctx, conn, c)); err != nil {
				_, _ = fmt.Fprintln(os.Stderr, "vmlabd:", err)
			}
		}()
	}
}

type Handler interface {
	Handle(context.Context, protocol.Request) protocol.Response
}

// identify adds the caller's credentials to the request's context. A
// connection whose credentials can't be read is answered with the error
// and never handled.
func identify(ctx context.Context, conn *net.UnixConn, h Handler) (context.Context, net.Conn, Handler) {
	id, err := peer.FromConn(conn)
	if err != nil {
		return ctx, conn, refuse{err}
	}
	return peer.NewContext(ctx, id), conn, h
}

// refuse answers every request with its error.
type refuse struct{ err error }

func (r refuse) Handle(context.Context, protocol.Request) protocol.Response {
	return protocol.Failure(r.err)
}

func Serve(ctx context.Context, conn net.Conn, target Handler) error {
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	// LimitedReader bounds allocation even when a peer never sends a newline.
	reader := bufio.NewReader(io.LimitReader(conn, protocol.MaxRequest+1))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("request must end with newline: %w", err)
	}
	if len(line) > protocol.MaxRequest {
		return fmt.Errorf("request exceeds 1 MiB")
	}
	r, err := protocol.Decode(line)
	var response protocol.Response
	if err != nil {
		response = protocol.Failure(fmt.Errorf("invalid request: %w", err))
	} else {
		response = target.Handle(ctx, r)
	}
	if err = conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	return json.NewEncoder(conn).Encode(response)
}
