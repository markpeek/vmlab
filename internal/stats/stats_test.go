package stats

import (
	"encoding/json"
	"math"
	"testing"
)

func TestCounterPrecision(t *testing.T) {
	value := VMStats{Name: "test", VCPUs: []VCPUStats{{ID: 0, Counters: []Counter{{Index: 1, Value: math.MaxUint64}}}}}
	b, e := json.Marshal(value)
	if e != nil {
		t.Fatal(e)
	}
	var got VMStats
	if e = json.Unmarshal(b, &got); e != nil {
		t.Fatal(e)
	}
	if got.VCPUs[0].Counters[0].Value != math.MaxUint64 {
		t.Fatal(string(b))
	}
}
func TestInvalidStatsRequest(t *testing.T) {
	if _, e := Read("test\x00", 1); e == nil {
		t.Fatal("accepted NUL name")
	}
	if _, e := Read("test", 0); e == nil {
		t.Fatal("accepted zero CPUs")
	}
}

func TestMissingVMDoesNotCreateOne(t *testing.T) {
	if _, e := Read("go-unit-nonexistent", 1); e == nil {
		t.Fatal("opened nonexistent VM")
	}
}
