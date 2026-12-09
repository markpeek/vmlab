package upgrade

import (
	"os"
	"strings"
	"testing"

	"vmlab/internal/config"
)

// The release's example keeps its descriptions, with the file's settings
// in place of its lines and the lines the file doesn't set commented out.
func TestMergeExample(t *testing.T) {
	example, err := os.ReadFile("../../config/vmlab.toml.example")
	if err != nil {
		t.Fatal(err)
	}
	current := `# this host's notes, which the merge drops
lab_cidr = "192.0.2.0/24"   # kept from an old example
default_memory = "2G"
outbound_host_blocked = true
outbound_allow = [
  "group:wheel",
]
`
	got, err := MergeExample(example, []byte(current), false)
	if err != nil {
		t.Fatal(err)
	}
	merged := string(got)
	for _, want := range []string{
		"\nlab_cidr = \"192.0.2.0/24\"   # kept from an old example\n",
		"\n" + defaultNote + "\ndefault_memory = \"2G\"\n",
		"\noutbound_allow = [\n  \"group:wheel\",\n]\n",
		// Prose that starts like a setting stays; the setting's line
		// takes the value.
		"\n# outbound_host_blocked = true; host doctor warns",
		"\noutbound_host_blocked = true\n",
		// Lines the file doesn't set no longer pin their values.
		"\n# bridge = \"bridge99\"\n",
	} {
		if !strings.Contains(merged, want) {
			t.Errorf("no %q in\n%s", want, merged)
		}
	}
	if strings.Contains(merged, "this host's notes") || strings.Count(merged, "\ndefault_memory =") != 1 {
		t.Errorf("%s", merged)
	}
	// Merging again changes nothing.
	again, err := MergeExample(example, got, false)
	if err != nil || string(again) != merged {
		t.Fatalf("%v\n%s", err, again)
	}
}

// With commentDefaults, lines that set defaults are left out, so those
// settings follow the release's defaults; the others stay.
func TestMergeExampleCommentDefaults(t *testing.T) {
	example, err := os.ReadFile("../../config/vmlab.toml.example")
	if err != nil {
		t.Fatal(err)
	}
	current := "lab_cidr = \"192.0.2.0/24\"\ndefault_memory = \"2G\"\n"
	got, err := MergeExample(example, []byte(current), true)
	if err != nil {
		t.Fatal(err)
	}
	merged := string(got)
	if !strings.Contains(merged, "\nlab_cidr = \"192.0.2.0/24\"\n") || !strings.Contains(merged, "\n# default_memory = \"2G\"\n") || strings.Contains(merged, defaultNote) {
		t.Fatal(merged)
	}
	cfg, err := config.Parse(got)
	if err != nil || cfg.InFile("default_memory") || !cfg.InFile("lab_cidr") {
		t.Fatal(err)
	}
}

// Settings the example lacks are added at its end, and a merge that would
// change a setting is refused.
func TestMergeExampleAddsAndChecks(t *testing.T) {
	current := "bridge = \"bridge7\"\nlab_cidr = \"172.30.9.0/24\"\n"
	got, err := MergeExample([]byte("# The lab bridge.\nbridge = \"bridge1\"\n"), []byte(current), false)
	if err != nil {
		t.Fatal(err)
	}
	want := "# The lab bridge.\nbridge = \"bridge7\"\n\n# Settings this example doesn't show.\nlab_cidr = \"172.30.9.0/24\"\n"
	if string(got) != want {
		t.Fatalf("%q", got)
	}
	// Appended after a table, lab_cidr would no longer be a setting.
	if _, err = MergeExample([]byte("bridge = \"bridge1\"\n[table]\n"), []byte(current), false); err == nil || !strings.Contains(err.Error(), "merge by hand") {
		t.Fatal(err)
	}
}
