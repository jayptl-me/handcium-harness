// Package core: the small shared behaviours of the web-brain harness:
// pacing, stuck rows, and native routing. Port of the matching dia-agent
// modules, one file per module, state-file formats unchanged.
//
// Paths default beside this package's source (the Python HERE) when it is run
// from source, else to a folder in the home directory. Tests and
// embedders point the exported path vars at scratch dirs before use.
package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// Dir is where pacing.jsonl, pacing.json, and recoveries/ live: the source
// folder in a development run, as in Python, and one folder per browser profile
// in the home folder for a built program. Accounts are limited one by one.
var Dir string

// nowFunc is the clock. Tests pin it.
var nowFunc = time.Now

// stateDir: a trimmed build knows its source only as a relative path, which
// would put these files into whatever project is open.
func stateDir(source string) string {
	if filepath.IsAbs(source) {
		return filepath.Dir(source)
	}
	profile := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return '-'
	}, envcompat.Get("TARGET_PROFILE"))
	if profile == "" {
		profile = "default"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".local", "state", "handcium-harness", profile)
}

func init() {
	_, file, _, _ := runtime.Caller(0)
	Dir = stateDir(file)
	PacingLogPath = filepath.Join(Dir, "pacing.jsonl")
	PacingStatePath = filepath.Join(Dir, "pacing.json")
	RecoveriesDir = filepath.Join(Dir, "recoveries")
}

func writeJSONAtomic(path string, data []byte) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = sysutil.WriteFileAtomic(path, data, 0o644)
}
