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
			r, e := Decode([]byte(fixture))
			if e != nil {
				t.Fatal(e)
			}
			b, e := json.Marshal(r)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = Decode(b); e != nil {
				t.Fatal(e)
			}
		})
	}
}
func TestMalformedAndVersions(t *testing.T) {
	for _, s := range []string{`{}`, `null`, `{"version":1,"operation":"host_doctor"}`, `{"operation":"host_doctor"}`, `{"version":4,"operation":"unknown"}`, `{"version":4,"operation":"vm_create","cpus":65536}`, `{"version":4,"operation":"vm_logs","lines":-1}`, `{} {}`, `{`} {
		if _, e := Decode([]byte(s)); e == nil {
			t.Errorf("accepted %s", s)
		}
	}
}
func TestUnknownFieldsAndVersionSkew(t *testing.T) {
	// A field this daemon doesn't know is refused, never silently dropped.
	if _, e := Decode([]byte(`{"version":4,"operation":"vm_create","name":"x","sneaky":true}`)); e == nil || !strings.Contains(e.Error(), "sneaky") {
		t.Fatal(e)
	}
	// Another version's client is told about the version, not its fields.
	if _, e := Decode([]byte(`{"version":2,"operation":"vm_create","symbols":"debug"}`)); e == nil || !strings.Contains(e.Error(), "unsupported protocol version 2; require 4") {
		t.Fatal(e)
	}
}
func TestOptionalModules(t *testing.T) {
	r, e := Decode([]byte(`{"version":4,"operation":"run_analyze","name":"test"}`))
	if e != nil || len(r.Modules) != 0 {
		t.Fatalf("%+v %v", r, e)
	}
}
func TestResponse(t *testing.T) {
	for _, r := range []Response{Success("ok", []string{}), Failure(fmt.Errorf("failure")), Success("empty", nil)} {
		b, e := json.Marshal(r)
		if e != nil {
			t.Fatal(e)
		}
		var v map[string]any
		if e = json.Unmarshal(b, &v); e != nil {
			t.Fatal(e)
		}
		if v["version"] != float64(Version) {
			t.Fatal(string(b))
		}
		if r.Data == nil {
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
		r, e := Decode([]byte(s))
		if e == nil && r.Validate() != nil {
			t.Fatal("invalid decoded request")
		}
	})
}
