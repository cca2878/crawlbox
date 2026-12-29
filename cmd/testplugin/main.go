//go:build wasip1

package main

import (
	"encoding/json"
	"errors"
	"github.com/cca2878/crawlbox/internal/wire"
	"github.com/extism/go-pdk"
)

//go:wasmimport extism:host/user call
func hostCall(uint64) uint64
func call(q wire.Request) (wire.Response, error) {
	var r wire.Response
	m, e := pdk.AllocateJSON(q)
	if e != nil {
		return r, e
	}
	defer m.Free()
	out := pdk.FindMemory(hostCall(m.Offset()))
	defer out.Free()
	e = json.Unmarshal(out.ReadBytes(), &r)
	if e == nil && r.Error != "" {
		e = errors.New(r.Error)
	}
	return r, e
}

// The integration suite runs both revisions in one manager.
var fixtureABI = "1"

func descriptor() wire.Descriptor {
	d := wire.Descriptor{ID: "fixture", Version: "1.0.0", ABI: wire.ABI, ConfigSchema: json.RawMessage(`{"type":"object"}`)}
	if fixtureABI == "2" {
		d.ABI = wire.ABI2
		d.Redirects = wire.Redirects{}
	}
	return d
}

//go:wasmexport describe
func describe() int32 {
	_ = pdk.OutputJSON(descriptor())
	return 0
}

//go:wasmexport validate_config
func validateConfig() int32 { return 0 }

//go:wasmexport run
func run() int32 {
	var in wire.Input
	if e := pdk.InputJSON(&in); e != nil {
		pdk.SetError(e)
		return 1
	}
	if in.ABI != descriptor().ABI {
		pdk.SetError(errors.New("run ABI does not match descriptor"))
		return 1
	}
	var cfg struct {
		Message  string            `json:"message"`
		Files    map[string]string `json:"files"`
		Deletes  []string          `json:"deletes"`
		NoChange bool              `json:"no_change"`
		Fail     bool              `json:"fail"`
		Wait     bool              `json:"wait"`
	}
	if e := json.Unmarshal(in.Config, &cfg); e != nil {
		pdk.SetError(e)
		return 1
	}
	if cfg.NoChange {
		_ = pdk.OutputJSON(wire.Result{Status: "no_change", Message: cfg.Message})
		return 0
	}
	for path, content := range cfg.Files {
		r, e := call(wire.Request{Op: "create"})
		if e == nil {
			_, e = call(wire.Request{Op: "write", Handle: r.Handle, Data: []byte(content)})
		}
		if e == nil {
			_, e = call(wire.Request{Op: "close", Handle: r.Handle})
		}
		if e == nil {
			_, e = call(wire.Request{Op: "publish_file", Path: path, Handle: r.Handle})
		}
		if e != nil {
			pdk.SetError(e)
			return 1
		}
	}
	for _, path := range cfg.Deletes {
		if _, e := call(wire.Request{Op: "delete_file", Path: path}); e != nil {
			pdk.SetError(e)
			return 1
		}
	}
	if cfg.Wait {
		_, _ = call(wire.Request{Op: "progress", Data: []byte("fixture waiting")})
		for {
		}
	}
	if cfg.Fail {
		pdk.SetError(errors.New("fixture failure after candidate"))
		return 1
	}
	_ = pdk.OutputJSON(wire.Result{Status: "candidate", Message: cfg.Message, State: json.RawMessage(`{"cursor":"committed"}`), Metadata: json.RawMessage(`{"version":"fixture-v1"}`)})
	return 0
}
func main() {}
