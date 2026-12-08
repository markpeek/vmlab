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
	// Network is vm create's and run start's default --network.
	Network string `toml:"network"`
}

// settingsPath is vmlab/client.toml in the user's configuration directory,
// or empty when there is no home directory.
func settingsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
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
	path, source, err := setting(IdentityVariable, func(s settings) string { return s.Identity })
	if err != nil || path == "" {
		return "", err
	}
	return checkFile(path, source)
}

// resolvePublicKey picks the public key vm create sends: the --public-key
// flag, then VMLAB_PUBLIC_KEY, then public_key in client.toml, then the
// identity's .pub file if it has one. It returns the key's line and the file
// it came from, both empty when there is none.
func resolvePublicKey(flag string) (key, path string, err error) {
	path, source := flag, "--public-key"
	if path == "" {
		if path, source, err = setting(PublicKeyVariable, func(s settings) string { return s.PublicKey }); err != nil {
			return "", "", err
		}
	}
	if path != "" {
		if path, err = checkFile(path, source); err != nil {
			return "", "", err
		}
	} else {
		identity, err := resolveIdentity("")
		if err != nil || identity == "" {
			return "", "", err
		}
		path = identity + ".pub"
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return "", "", nil
		}
	}
	b, err := readLimited(path, sshkey.MaxLine+1)
	if err != nil {
		return "", "", err
	}
	k, err := sshkey.Parse(string(b))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", path, err)
	}
	return k.String(), path, nil
}

// setting reads one setting from the environment variable, or else from
// client.toml, and says where it came from.
func setting(variable string, field func(settings) string) (value, source string, err error) {
	if value = os.Getenv(variable); value != "" {
		return value, variable, nil
	}
	source = settingsPath()
	if source == "" {
		// No home directory: there is no file to read.
		return "", "", nil
	}
	s, err := readSettings(source)
	return field(s), source, err
}

// checkFile expands a leading ~/ and checks that path is a regular file.
func checkFile(path, source string) (string, error) {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) && source != "--public-key" {
		return "", fmt.Errorf("the path in %s must be absolute or start with ~/", source)
	}
	if info, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("key from %s: %w", source, err)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("key from %s: %s is not a regular file", source, path)
	}
	return path, nil
}

// readLimited reads at most limit bytes of path.
func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

func readSettings(path string) (settings, error) {
	var s settings
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	d := toml.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err = d.Decode(&s); err != nil {
		return s, fmt.Errorf("%s: %w", path, config.UnknownSettings(err))
	}
	return s, nil
}

// defaultNetwork is network in client.toml, vm create's and run start's
// default --network.
func defaultNetwork() (string, error) {
	path := settingsPath()
	if path == "" {
		return "", nil
	}
	s, err := readSettings(path)
	if err != nil {
		return "", err
	}
	return s.Network, nil
}
