// Package core: the small shared behaviours of the web-brain harness —
// pacing, stuck rows, and native routing. Port of the matching dia-agent
// modules, one file per module, state-file formats unchanged.
//
// Paths default beside this package's source (the Python HERE). Tests and
// embedders point the exported path vars at scratch dirs before use.
package core

import (
	"path/filepath"
	"runtime"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// Dir is this package's directory: where pacing.jsonl, pacing.json, and
// recoveries/ live by default, as in Python beside the module file.
var Dir string

// nowFunc is the clock. Tests pin it.
var nowFunc = time.Now

func init() {
	if _, file, _, ok := runtime.Caller(0); ok {
		Dir = filepath.Dir(file)
	}
	PacingLogPath = filepath.Join(Dir, "pacing.jsonl")
	PacingStatePath = filepath.Join(Dir, "pacing.json")
	RecoveriesDir = filepath.Join(Dir, "recoveries")
}

func writeJSONAtomic(path string, data []byte) {
	_ = sysutil.WriteFileAtomic(path, data, 0o644)
}
