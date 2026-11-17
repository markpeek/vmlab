// Package model contains versioned durable lab records.
package model

const SchemaVersion = 1

type Record struct {
	SchemaVersion int `json:"schema_version"`
}

func NewRecord() Record { return Record{SchemaVersion: SchemaVersion} }

type Template struct {
	Record
	StorageBackend string `json:"storage_backend,omitempty"`
	Disk           string `json:"disk,omitempty"`
	Name           string `json:"name"`
	Dataset        string `json:"dataset"`
	Snapshot       string `json:"snapshot"`
	Source         string `json:"source"`
	Bytes          uint64 `json:"bytes"`
	CreatedAt      uint64 `json:"created_at"`
}
type SymbolFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  uint64 `json:"bytes"`
}
type SymbolSet struct {
	Record
	Name           string       `json:"name"`
	SourceKind     string       `json:"source_kind"`
	Source         string       `json:"source"`
	StoredAt       string       `json:"stored_at"`
	Files          []SymbolFile `json:"files"`
	ManifestSHA256 string       `json:"manifest_sha256"`
	CreatedAt      uint64       `json:"created_at"`
}
type Phase string

const (
	Created   Phase = "created"
	Running   Phase = "running"
	Stopped   Phase = "stopped"
	Collected Phase = "collected"
)

type VM struct {
	Record
	StorageBackend string   `json:"storage_backend,omitempty"`
	Name           string   `json:"name"`
	Template       string   `json:"template"`
	Symbols        string   `json:"symbols"`
	Dataset        string   `json:"dataset"`
	Disk           string   `json:"disk"`
	DumpDataset    string   `json:"dump_dataset"`
	DumpDevice     string   `json:"dump_device"`
	Memory         string   `json:"memory"`
	CPUs           uint16   `json:"cpus"`
	ConsoleUnit    uint16   `json:"console_unit"`
	Tap            string   `json:"tap"`
	Address        string   `json:"address"`
	Disposable     bool     `json:"disposable"`
	Passthrough    []string `json:"passthrough"`
	Share9P        bool     `json:"share_9p"`
	GDBPort        *uint16  `json:"gdb_port"`
	Phase          Phase    `json:"phase"`
	PID            *uint32  `json:"pid"`
	CreatedAt      uint64   `json:"created_at"`
	StartedAt      *uint64  `json:"started_at"`
	StoppedAt      *uint64  `json:"stopped_at"`
	ExitStatus     *int32   `json:"exit_status"`
}

func (v VM) ConsoleHost() string  { return consoleDevice(v.ConsoleUnit, "B") }
func (v VM) ConsoleGuest() string { return consoleDevice(v.ConsoleUnit, "A") }

type ExitRecord struct {
	Record
	ExitStatus *int32 `json:"exit_status"`
	Signal     *int32 `json:"signal"`
	StoppedAt  uint64 `json:"stopped_at"`
}
type AnalysisModule struct {
	Source       string `json:"source"`
	DebugSource  string `json:"debug_source"`
	Module       string `json:"module"`
	Debug        string `json:"debug"`
	ModuleSHA256 string `json:"module_sha256"`
	DebugSHA256  string `json:"debug_sha256"`
}
