package client

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"vmlab/internal/config"
	"vmlab/internal/sshkey"
)

// IdentityVariable names the environment variable with the default SSH key.
const IdentityVariable = "VMLAB_IDENTITY"

// PublicKeyVariable names the environment variable with the public key that
// vm create puts in the guest.
const PublicKeyVariable = "VMLAB_PUBLIC_KEY"

// settings are the user's vmlab/client.toml.
type settings struct {
	Identity  string `toml:"identity"`
	PublicKey string `toml:"public_key"`
}

// settingsPath is vmlab/client.toml in the user's configuration directory,
// or empty when there is no home directory.
func settingsPath() string {
	dir, e := os.UserConfigDir()
	if e != nil {
		return ""
	}
	return filepath.Join(dir, "vmlab", "client.toml")
}

// resolveIdentity picks the SSH private key for guests: the -i flag, then
// VMLAB_IDENTITY, then identity in client.toml. It is empty when none is
// set, leaving the choice to ssh. The key stays with the client; the daemon
// never sees its path.
func resolveIdentity(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	path, source, e := setting(IdentityVariable, func(s settings) string { return s.Identity })
	if e != nil || path == "" {
		return "", e
	}
	return checkFile(path, source)
}

// resolvePublicKey picks the public key vm create sends: the --public-key
// flag, then VMLAB_PUBLIC_KEY, then public_key in client.toml, then the
// identity's .pub file if it has one. It returns the key's line and the file
// it came from, both empty when there is none.
func resolvePublicKey(flag string) (key, path string, e error) {
	path, source := flag, "--public-key"
	if path == "" {
		if path, source, e = setting(PublicKeyVariable, func(s settings) string { return s.PublicKey }); e != nil {
			return "", "", e
		}
	}
	if path != "" {
		if path, e = checkFile(path, source); e != nil {
			return "", "", e
		}
	} else {
		identity, e := resolveIdentity("")
		if e != nil || identity == "" {
			return "", "", e
		}
		path = identity + ".pub"
		if info, e := os.Stat(path); e != nil || !info.Mode().IsRegular() {
			return "", "", nil
		}
	}
	b, e := readLimited(path, sshkey.MaxLine+1)
	if e != nil {
		return "", "", e
	}
	k, e := sshkey.Parse(string(b))
	if e != nil {
		return "", "", fmt.Errorf("%s: %w", path, e)
	}
	return k.String(), path, nil
}

// setting reads one setting from the environment variable, or else from
// client.toml, and says where it came from.
func setting(variable string, field func(settings) string) (value, source string, e error) {
	if value = os.Getenv(variable); value != "" {
		return value, variable, nil
	}
	source = settingsPath()
	if source == "" {
		// No home directory: there is no file to read.
		return "", "", nil
	}
	s, e := readSettings(source)
	return field(s), source, e
}

// checkFile expands a leading ~/ and checks that path is a regular file.
func checkFile(path, source string) (string, error) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) && source != "--public-key" {
		return "", fmt.Errorf("the path in %s must be absolute or start with ~/", source)
	}
	if info, e := os.Stat(path); e != nil {
		return "", fmt.Errorf("key from %s: %w", source, e)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("key from %s: %s is not a regular file", source, path)
	}
	return path, nil
}

// readLimited reads at most limit bytes of path.
func readLimited(path string, limit int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

func readSettings(path string) (settings, error) {
	var s settings
	b, e := os.ReadFile(path)
	if errors.Is(e, fs.ErrNotExist) {
		return s, nil
	}
	if e != nil {
		return s, e
	}
	d := toml.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(&s); e != nil {
		return s, fmt.Errorf("%s: %w", path, config.UnknownSettings(e))
	}
	return s, nil
}
