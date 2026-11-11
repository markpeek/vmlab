// Package stats reads structured per-vCPU counters from libvmmapi.
package stats

type VMStats struct {
	Name  string      `json:"name"`
	VCPUs []VCPUStats `json:"vcpus"`
}
type VCPUStats struct {
	ID        uint16     `json:"id"`
	SampledAt SampleTime `json:"sampled_at"`
	Counters  []Counter  `json:"counters"`
}
type SampleTime struct {
	Seconds      int64 `json:"seconds"`
	Microseconds int64 `json:"microseconds"`
}
type Counter struct {
	Index       uint64 `json:"index"`
	Description string `json:"description"`
	Value       uint64 `json:"value"`
}
