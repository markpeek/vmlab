package client

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// IdentityVariable names the environment variable with the default SSH key.
const IdentityVariable = "VMLAB_IDENTITY"

// resolveIdentity picks the SSH private key for guests: the -i flag, then
// VMLAB_IDENTITY, then identity in client.toml in the user's configuration
// directory. It is empty when none is set, leaving the choice to ssh. The key
// stays with the client; the daemon never sees its path.
func resolveIdentity(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	path, source := os.Getenv(IdentityVariable), IdentityVariable
	if path == "" {
		dir, e := os.UserConfigDir()
		if e != nil {
			// No home directory: there is no file to read.
			return "", nil
		}
		source = filepath.Join(dir, "vmlab", "client.toml")
		if path, e = fileIdentity(source); e != nil || path == "" {
			return "", e
		}
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("the identity in %s must be an absolute path or start with ~/", source)
	}
	if info, e := os.Stat(path); e != nil {
		return "", fmt.Errorf("identity from %s: %w", source, e)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("identity from %s: %s is not a regular file", source, path)
	}
	return path, nil
}

func fileIdentity(path string) (string, error) {
	b, e := os.ReadFile(path)
	if errors.Is(e, fs.ErrNotExist) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	var settings struct {
		Identity string `toml:"identity"`
	}
	d := toml.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(&settings); e != nil {
		return "", fmt.Errorf("%s: %w", path, e)
	}
	return settings.Identity, nil
}
