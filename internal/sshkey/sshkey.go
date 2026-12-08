// Package sshkey validates OpenSSH public keys for guests' authorized_keys.
// A key is accepted only as a bare "TYPE BASE64 [COMMENT]" line: no
// authorized_keys options, such as command= or from=, can come with it.
package sshkey

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLine bounds one key line; an 8192-bit RSA key is about 1.4 KiB.
const MaxLine = 8192

// types are the accepted public key algorithms.
var types = []string{
	"ssh-ed25519", "ssh-rsa",
	"ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
	"sk-ssh-ed25519@openssh.com", "sk-ecdsa-sha2-nistp256@openssh.com",
}

// Key is a validated public key.
type Key struct {
	Type    string
	Blob    []byte
	Comment string
}

// Parse validates one public key line.
func Parse(line string) (Key, error) {
	line = strings.TrimSpace(line)
	if len(line) > MaxLine {
		return Key{}, fmt.Errorf("public key is longer than %d bytes", MaxLine)
	}
	if strings.Contains(line, "PRIVATE KEY") {
		return Key{}, fmt.Errorf("this is a private key; give the public (.pub) key")
	}
	if strings.ContainsAny(line, "\r\n") {
		return Key{}, fmt.Errorf("public key must be one line")
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return Key{}, fmt.Errorf("not an OpenSSH public key")
	}
	if !slices.Contains(types, fields[0]) {
		return Key{}, fmt.Errorf("public key must start with its type (%s), with no options", strings.Join(types, ", "))
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return Key{}, fmt.Errorf("public key is not valid base64")
	}
	// The blob starts with its own type as an SSH string.
	if len(blob) < 4 {
		return Key{}, fmt.Errorf("public key is truncated")
	}
	length := binary.BigEndian.Uint32(blob)
	if uint64(length) > uint64(len(blob)-4) || !bytes.Equal(blob[4:4+length], []byte(fields[0])) || len(blob) == int(4+length) {
		return Key{}, fmt.Errorf("public key data does not match its type %s", fields[0])
	}
	// The comment reaches vm status and other users' terminals, so it must
	// be valid UTF-8 of printable characters: no C0 or C1 controls, and no
	// bidi or other format characters that could disguise it.
	comment := strings.Join(fields[2:], " ")
	if !utf8.ValidString(comment) || strings.ContainsFunc(comment, func(r rune) bool { return r != ' ' && !unicode.IsPrint(r) }) {
		return Key{}, fmt.Errorf("public key comment must be printable UTF-8")
	}
	return Key{
		Type:    fields[0],
		Blob:    blob,
		Comment: comment,
	}, nil
}

// ParseFile validates an authorized_keys-style file of keys, one per line.
// Blank lines and lines starting with # are skipped.
func ParseFile(b []byte) ([]Key, error) {
	keys := []Key{}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := Parse(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// String is the key's authorized_keys line.
func (k Key) String() string {
	s := k.Type + " " + base64.StdEncoding.EncodeToString(k.Blob)
	if k.Comment != "" {
		s += " " + k.Comment
	}
	return s
}

// Fingerprint is the key's SHA256 fingerprint, as ssh-keygen -l prints it.
func (k Key) Fingerprint() string {
	sum := sha256.Sum256(k.Blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// Merge returns the keys' lines in order, without repeating a key.
func Merge(keys ...[]Key) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, list := range keys {
		for _, k := range list {
			if id := string(k.Blob); !seen[id] {
				seen[id] = true
				out = append(out, k.String())
			}
		}
	}
	return out
}
