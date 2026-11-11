// Package protocol defines the local versioned JSON control protocol.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

const Version = 1
const MaxRequest = 1024 * 1024

type Request struct {
	Version     int      `json:"version"`
	Operation   string   `json:"operation"`
	Name        string   `json:"name,omitempty"`
	Source      string   `json:"source,omitempty"`
	Size        *string  `json:"size,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	Template    string   `json:"template,omitempty"`
	Symbols     string   `json:"symbols,omitempty"`
	Memory      *string  `json:"memory,omitempty"`
	CPUs        *uint16  `json:"cpus,omitempty"`
	Passthrough []string `json:"passthrough,omitempty"`
	Share9P     bool     `json:"share_9p,omitempty"`
	GDBPort     *uint16  `json:"gdb_port,omitempty"`
	Disposable  bool     `json:"disposable,omitempty"`
	Confirm     bool     `json:"confirm,omitempty"`
	Force       bool     `json:"force,omitempty"`
	Lines       uint64   `json:"lines,omitempty"`
	Modules     []string `json:"modules,omitempty"`
}

var Operations = []string{"host_init", "host_doctor", "template_import", "template_list", "template_remove", "symbols_register", "symbols_list", "vm_create", "vm_start", "vm_status", "vm_stats", "vm_stop", "vm_reset", "vm_destroy", "vm_console", "vm_logs", "run_start", "run_status", "run_collect", "run_analyze", "run_clean"}

func (r Request) Validate() error {
	if r.Version != Version {
		return fmt.Errorf("unsupported protocol version %d; require %d", r.Version, Version)
	}
	for _, op := range Operations {
		if r.Operation == op {
			return nil
		}
	}
	return fmt.Errorf("unknown operation %q", r.Operation)
}
func Decode(b []byte) (Request, error) {
	var r Request
	d := json.NewDecoder(bytes.NewReader(b))
	if e := d.Decode(&r); e != nil {
		return r, e
	}
	if e := d.Decode(new(any)); e != io.EOF {
		return r, fmt.Errorf("expected one JSON object")
	}
	return r, r.Validate()
}

type Response struct {
	Version int             `json:"version"`
	OK      bool            `json:"ok"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func Status(ok bool, message string, data any) Response {
	r := Response{Version: Version, OK: ok, Message: message}
	if data != nil {
		b, e := json.Marshal(data)
		if e != nil {
			return Failure(e)
		}
		r.Data = b
	}
	return r
}
func Success(message string, data any) Response { return Status(true, message, data) }
func Failure(e error) Response                  { return Response{Version: Version, Message: e.Error()} }

type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}
