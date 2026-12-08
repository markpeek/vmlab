package sshkey

import (
	"strings"
	"testing"
)

const (
	testKey         = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFshvXtKYM7jaPWBGNZKrlCdPfCobBOIt9+VhWyGtnTZ lab@test"
	testFingerprint = "SHA256:A+leCQdMBxcC9tUDYRwQGcCJshWUJ9gfjmtAUEHn0Ss"
	// rsaBlob is an ssh-rsa blob, which an ed25519 line must not carry.
	rsaBlob = "AAAAB3NzaC1yc2EAAAADAQAB"
)

func TestParse(t *testing.T) {
	k, err := Parse("  " + testKey + "\n")
	if err != nil || k.String() != testKey || k.Fingerprint() != testFingerprint || k.Comment != "lab@test" {
		t.Fatal(k, err)
	}
	if k, err := Parse(testKey + " Zoë's laptop"); err != nil || k.Comment != "lab@test Zoë's laptop" {
		t.Fatal(k, err)
	}
	bare, err := Parse(strings.TrimSuffix(testKey, " lab@test"))
	if err != nil || bare.Comment != "" || bare.String() != strings.TrimSuffix(testKey, " lab@test") {
		t.Fatal(bare, err)
	}
	for line, want := range map[string]string{
		"":                                         "not an OpenSSH public key",
		"ssh-ed25519":                              "not an OpenSSH public key",
		`command="/bin/sh" ` + testKey:             "with no options",
		`from="10.0.0.1" ` + testKey:               "with no options",
		"ssh-dss AAAAB3NzaC1kc3MAAAA= x":           "with no options",
		"ssh-ed25519 !!!":                          "base64",
		"ssh-ed25519 AAAA":                         "truncated",
		"ssh-ed25519 " + rsaBlob:                   "does not match",
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5":         "does not match",
		testKey + "\n" + testKey:                   "one line",
		testKey + "\x1b[2J":                        "printable UTF-8",
		testKey + "\u009b2J":                       "printable UTF-8",
		testKey + "\u202egnp.exe":                  "printable UTF-8",
		testKey + "\xff":                           "printable UTF-8",
		"-----BEGIN OPENSSH PRIVATE KEY-----":      "private key",
		"ssh-ed25519 " + strings.Repeat("A", 9000): "longer than",
	} {
		if _, err := Parse(line); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", line, err, want)
		}
	}
}

func TestParseFileAndMerge(t *testing.T) {
	keys, err := ParseFile([]byte("# team keys\n\n" + testKey + "\n" + testKey + " again\n"))
	if err != nil || len(keys) != 2 {
		t.Fatal(keys, err)
	}
	if got := Merge(keys, keys[:1]); len(got) != 1 || got[0] != testKey {
		t.Fatal(got)
	}
	if _, err := ParseFile([]byte(testKey + "\nbad\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatal(err)
	}
	if keys, err := ParseFile(nil); err != nil || len(keys) != 0 {
		t.Fatal(keys, err)
	}
}
