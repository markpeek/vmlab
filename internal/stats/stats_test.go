package stats

import (
	"encoding/json"
	"math"
	"testing"
)

func TestCounterPrecision(t *testing.T) {
	value := VMStats{Name: "test", VCPUs: []VCPUStats{{ID: 0, Counters: []Counter{{Index: 1, Value: math.MaxUint64}}}}}
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got VMStats
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.VCPUs[0].Counters[0].Value != math.MaxUint64 {
		t.Fatal(string(b))
	}
}
func TestInvalidStatsRequest(t *testing.T) {
	if _, err := Read("test\x00", 1); err == nil {
		t.Fatal("accepted NUL name")
	}
	if _, err := Read("test", 0); err == nil {
		t.Fatal("accepted zero CPUs")
	}
}

func TestMissingVMDoesNotCreateOne(t *testing.T) {
	if _, err := Read("go-unit-nonexistent", 1); err == nil {
		t.Fatal("opened nonexistent VM")
	}
}
