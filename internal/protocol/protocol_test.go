package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestOperations(t *testing.T) {
	for _, op := range Operations {
		t.Run(string(op), func(t *testing.T) {
			fixture := fmt.Sprintf(`{"version":4,"operation":%q,"name":"test","source":"/imports/input","template":"base","kernel":"debug","kind":"bundle","cpus":2,"passthrough":[],"lines":200}`, op)
			r, err := Decode([]byte(fixture))
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = Decode(b); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestMalformedAndVersions(t *testing.T) {
	for _, s := range []string{`{}`, `null`, `{"version":1,"operation":"host_doctor"}`, `{"operation":"host_doctor"}`, `{"version":4,"operation":"unknown"}`, `{"version":4,"operation":"vm_create","cpus":65536}`, `{"version":4,"operation":"vm_logs","lines":-1}`, `{} {}`, `{`} {
		if _, err := Decode([]byte(s)); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}
func TestUnknownFieldsAndVersionSkew(t *testing.T) {
	// A field this daemon doesn't know is refused, never silently dropped.
	if _, err := Decode([]byte(`{"version":4,"operation":"vm_create","name":"x","sneaky":true}`)); err == nil || !strings.Contains(err.Error(), "sneaky") {
		t.Fatal(err)
	}
	// Another version's client is told about the version, not its fields.
	if _, err := Decode([]byte(`{"version":2,"operation":"vm_create","symbols":"debug"}`)); err == nil || !strings.Contains(err.Error(), "unsupported protocol version 2; require 4") {
		t.Fatal(err)
	}
}
func TestOptionalModules(t *testing.T) {
	r, err := Decode([]byte(`{"version":4,"operation":"run_analyze","name":"test"}`))
	if err != nil || len(r.Modules) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}
func TestResponse(t *testing.T) {
	for _, response := range []Response{Success("ok", []string{}), Failure(fmt.Errorf("failure")), Success("empty", nil)} {
		data, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		if err = json.Unmarshal(data, &v); err != nil {
			t.Fatal(err)
		}
		if v["version"] != float64(Version) {
			t.Fatal(string(data))
		}
		if response.Data == nil {
			if _, ok := v["data"]; ok {
				t.Fatal("empty data serialized")
			}
		}
	}
}
func FuzzDecode(f *testing.F) {
	for _, s := range []string{`{"version":4,"operation":"host_doctor"}`, `null`, `{`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r, err := Decode([]byte(s))
		if err == nil && r.Validate() != nil {
			t.Fatal("invalid decoded request")
		}
	})
}
