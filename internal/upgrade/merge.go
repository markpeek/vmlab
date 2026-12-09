package upgrade

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"vmlab/internal/config"

	"github.com/pelletier/go-toml/v2"
)

// settingLine matches a line that may set a setting, commented out or not.
var settingLine = regexp.MustCompile(`^(#\s*)?([a-z0-9_]+)\s*=`)

// defaultNote precedes a line that sets a setting to its default, which
// keeps it there when a later release changes the default.
const defaultNote = "# The default; comment out the line to follow future defaults."

// MergeExample returns example, the text of a release's vmlab.toml.example,
// with the settings that current, the text of a vmlab.toml, sets in place
// of the example's lines for them: the release's descriptions of every
// setting around this host's values. Settings current leaves unset are
// commented out, and those the example lacks are added at the end. With
// commentDefaults, a setting current sets to its default is left unset as
// well, so it follows later releases' defaults; otherwise its line is
// marked. The result is refused unless it gives the same settings as
// current, from the file or by default as current gives them, apart from
// those commentDefaults leaves unset. Comments in current are lost except
// at the ends of setting lines.
func MergeExample(example, current []byte, commentDefaults bool) ([]byte, error) {
	cfg, err := config.Parse(current)
	if err != nil {
		return nil, err
	}
	want, err := Capture(cfg)
	if err != nil {
		return nil, err
	}
	set, err := settingsIn(current, want)
	if err != nil {
		return nil, err
	}
	if commentDefaults {
		for key, value := range set {
			if value.atDefault {
				delete(set, key)
				want.Settings[key] = Setting{Value: want.Settings[key].Value}
			}
		}
	}
	lines := strings.SplitAfter(string(example), "\n")
	// Each setting the file sets replaces the example's line that sets it,
	// or else the first commented example of it.
	target := map[string]int{}
	for i, line := range lines {
		key, active := exampleSetting(line, want)
		if key == "" {
			continue
		}
		if j, ok := target[key]; !ok || (active && !isActive(lines[j])) {
			target[key] = i
		}
	}
	var out strings.Builder
	for i, line := range lines {
		key, active := exampleSetting(line, want)
		value, isSet := set[key]
		switch {
		case key == "":
			out.WriteString(line)
		case isSet && target[key] == i:
			value.write(&out)
		case active:
			out.WriteString("# " + line)
		default:
			out.WriteString(line)
		}
	}
	extra := []string{}
	for key := range set {
		if _, ok := target[key]; !ok {
			extra = append(extra, key)
		}
	}
	slices.SortFunc(extra, func(a, b string) int { return set[a].order - set[b].order })
	if len(extra) > 0 {
		if !strings.HasSuffix(out.String(), "\n") {
			out.WriteString("\n")
		}
		out.WriteString("\n# Settings this example doesn't show.\n")
		for _, key := range extra {
			set[key].write(&out)
		}
	}
	merged := []byte(out.String())
	if err = sameSettings(want, merged); err != nil {
		if commentDefaults {
			// Defaults can follow other settings, as firmware_vars's
			// follows firmware, so leaving several unset can change one.
			return nil, fmt.Errorf("%w, or merge without commenting out defaults", err)
		}
		return nil, err
	}
	return merged, nil
}

// setting is one setting's text in a vmlab.toml.
type setting struct {
	// text is its lines, as the file writes them.
	text string
	// order is its place in the file.
	order int
	// atDefault is set when the line sets the default, so removing it
	// changes nothing.
	atDefault bool
}

func (s setting) write(out *strings.Builder) {
	if s.atDefault {
		out.WriteString(defaultNote + "\n")
	}
	out.WriteString(s.text)
	if !strings.HasSuffix(s.text, "\n") {
		out.WriteString("\n")
	}
}

// settingsIn finds the text of each setting that current sets, among the
// settings in want, current's snapshot.
func settingsIn(current []byte, want Snapshot) (map[string]setting, error) {
	lines := strings.SplitAfter(string(current), "\n")
	set := map[string]setting{}
	for i := 0; i < len(lines); i++ {
		match := settingLine.FindStringSubmatch(strings.TrimLeft(lines[i], " \t"))
		if match == nil || match[1] != "" || !want.Settings[match[2]].FromFile {
			continue
		}
		key := match[2]
		// A value can span lines, as a list does: take lines until they
		// parse.
		end := i + 1
		for ; end <= len(lines); end++ {
			if parses(strings.Join(lines[i:end], "")) {
				break
			}
		}
		if end > len(lines) {
			return nil, fmt.Errorf("can't find where %s's value ends in vmlab.toml", key)
		}
		set[key] = setting{
			text:  strings.Join(lines[i:end], ""),
			order: i,
		}
		without := slices.Concat(lines[:i], lines[end:])
		if rest, parseErr := config.Parse([]byte(strings.Join(without, ""))); parseErr == nil {
			if snap, captureErr := Capture(rest); captureErr == nil && sameJSON(snap.Settings[key].Value, want.Settings[key].Value) {
				entry := set[key]
				entry.atDefault = true
				set[key] = entry
			}
		}
		i = end - 1
	}
	for key, value := range want.Settings {
		if value.FromFile {
			if _, ok := set[key]; !ok {
				return nil, fmt.Errorf("can't find the line that sets %s in vmlab.toml; merge by hand", key)
			}
		}
	}
	return set, nil
}

// exampleSetting returns the setting that line, an example's line, sets,
// and whether it does so uncommented; key is "" for any other line,
// including prose that starts like a setting.
func exampleSetting(line string, want Snapshot) (key string, active bool) {
	match := settingLine.FindStringSubmatch(line)
	if match == nil {
		return "", false
	}
	if _, ok := want.Settings[match[2]]; !ok {
		return "", false
	}
	if !parses(strings.TrimPrefix(line, match[1])) {
		return "", false
	}
	return match[2], match[1] == ""
}

func isActive(line string) bool { return !strings.HasPrefix(line, "#") }

// parses reports whether text is complete TOML.
func parses(text string) bool {
	var v map[string]any
	return toml.Unmarshal([]byte(text), &v) == nil
}

// sameSettings checks that merged, a merged vmlab.toml, gives the settings
// want records, from the file and by default alike.
func sameSettings(want Snapshot, merged []byte) error {
	cfg, err := config.Parse(merged)
	if err != nil {
		return fmt.Errorf("the merged file doesn't load (%w); merge by hand", err)
	}
	got, err := Capture(cfg)
	if err != nil {
		return err
	}
	if changes := Diff(want, got); len(changes) > 0 {
		change := changes[0]
		return fmt.Errorf("the merged file changes %s from %s to %s; merge by hand", change.Key, Show(change.Old.Value), Show(change.New.Value))
	}
	for key, value := range want.Settings {
		if got.Settings[key].FromFile != value.FromFile {
			return fmt.Errorf("the merged file changes whether vmlab.toml sets %s; merge by hand", key)
		}
	}
	return nil
}
