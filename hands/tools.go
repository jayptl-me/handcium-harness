package hands

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// Seams core fills in production; nil defaults keep the honest refusal
// shapes Python gives when the other half is unavailable.

// NotifySend sends one line to the user's phone (core notify). Nil means
// the phone half is not available.
var NotifySend func(text string) map[string]any

// StuckRow returns one session's recovery row text (core stuck). Nil falls
// back to reading recoveries/<session>.json beside state.json.
var StuckRow func(session string) (row map[string]any, say string, ok bool)

// LanesIface is what spawn_lane and friends delegate to (core lanes).
type LanesIface interface {
	Spawn(ctx context.Context, task, site string) map[string]any
	Lanes(ctx context.Context) map[string]any
	LaneRead(ctx context.Context, lane string) map[string]any
	LaneWait(ctx context.Context, lane string, timeoutS float64) map[string]any
}

// LanesImpl is nil until core wires its lanes.
var LanesImpl LanesIface

func argStr(args map[string]any, key string) string {
	if s, ok := args[key].(string); ok {
		return s
	}
	return ""
}

func argInt(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return def
}

func argFloat(args map[string]any, key string, def float64) float64 {
	switch v := args[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	if b, ok := args[key].(bool); ok {
		return b
	}
	return def
}

// ---- file tools -------------------------------------------------------------

func ReadFile(ctx context.Context, path string, startLine, maxLines int) map[string]any {
	full, err := ResolveRead(ctx, path)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return map[string]any{"ok": false, "error": fmt.Sprintf("not a file: %s", path)}
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	lines := strings.SplitAfter(string(data), "\n")
	// SplitAfter leaves a trailing "" for a final newline; drop it so the
	// line count matches readlines().
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start := startLine
	if start < 1 {
		start = 1
	}
	max := maxLines
	if max < 1 {
		max = 1
	}
	end := start - 1 + max
	if end > len(lines) {
		end = len(lines)
	}
	var b strings.Builder
	for i := start - 1; i < end; i++ {
		fmt.Fprintf(&b, "%d\t%s", start+i-(start-1), lines[i])
	}
	shownCount := end - (start - 1)
	if shownCount < 0 {
		shownCount = 0
	}
	shown := fmt.Sprintf("%d-%d", start, start+shownCount-1)
	return map[string]any{
		"ok": true, "path": full, "lines": len(lines),
		"shown": shown, "text": Clip(b.String()),
	}
}

func WriteFile(ctx context.Context, path, content string) (map[string]any, error) {
	full, err := Resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := checkWritable(path, full); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "path": full, "bytes": len(content)}, nil
}

func ListDir(ctx context.Context, path string) map[string]any {
	if path == "" {
		path = "."
	}
	full, err := ResolveRead(ctx, path)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	st, err := os.Stat(full)
	if err != nil || !st.IsDir() {
		return map[string]any{"ok": false, "error": fmt.Sprintf("not a directory: %s", path)}
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	names := []string{}
	for _, e := range entries {
		if IsProtectedPath(filepath.Join(full, e.Name())) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) > 400 {
		names = names[:400]
	}
	rows := []string{}
	for _, name := range names {
		item := filepath.Join(full, name)
		kind := "-"
		size := int64(-1)
		if fi, err := os.Stat(item); err == nil {
			size = fi.Size()
			if fi.IsDir() {
				kind = "d"
			}
		}
		rows = append(rows, fmt.Sprintf("%s %9d %s", kind, size, name))
	}
	return map[string]any{"ok": true, "path": full, "entries": Clip(strings.Join(rows, "\n"))}
}

func EditFile(ctx context.Context, path, old, new string) (map[string]any, error) {
	full, err := Resolve(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := checkWritable(path, full); err != nil {
		return nil, err
	}
	if st, err := os.Stat(full); err != nil || st.IsDir() {
		return map[string]any{"ok": false, "error": fmt.Sprintf("not a file: %s", path)}, nil
	}
	if old == "" {
		return map[string]any{"ok": false, "error": "the old text is empty",
			"hint": "read the file first, then copy the exact text you want replaced"}, nil
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	text := string(data)
	count := strings.Count(text, old)
	if count == 0 {
		return map[string]any{"ok": false, "error": "that exact text is not in the file, whitespace included",
			"hint": "read the file and copy the passage exactly; do not retype it"}, nil
	}
	updated := strings.Replace(text, old, new, 1)
	if err := os.WriteFile(full, []byte(updated), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "path": full, "occurrences": count,
		"bytes_before": len(text), "bytes_after": len(updated)}, nil
}

// ---- running ----------------------------------------------------------------

type job struct {
	cmd     *exec.Cmd
	path    string
	started time.Time
	expires time.Time
	mu      sync.Mutex
	done    *int
	doneCh  chan struct{}
}

// maxFinishedJobs caps how many finished background jobs stay in memory
// and on disk; the oldest finished job is evicted past this.
const maxFinishedJobs = 50

type jobTable struct {
	m        map[string]*job
	finished []string
}

// jobs keeps one table per owner (the OAuth login id, or "" for stdio and
// direct in-process calls). One owner cannot read or evict another's jobs.
var jobs = struct {
	sync.Mutex
	owners map[string]*jobTable
}{owners: map[string]*jobTable{}}

// maxOwnerJobTables caps how many owners keep a job table, so a long-lived door
// does not accumulate one table per login for ever.
const maxOwnerJobTables = 32

// jobTableLocked returns owner's table, creating it if needed. Caller holds jobs.
func jobTableLocked(owner string) *jobTable {
	if jobs.owners == nil {
		jobs.owners = map[string]*jobTable{}
	}
	if t := jobs.owners[owner]; t != nil {
		return t
	}
	if len(jobs.owners) >= maxOwnerJobTables {
		pruneIdleOwnerLocked()
	}
	t := &jobTable{m: map[string]*job{}}
	jobs.owners[owner] = t
	return t
}

// pruneIdleOwnerLocked forgets one owner's table when that owner has nothing
// running. A table with a live job is never dropped, and the ownerless stdio
// table stays. The choice is the lowest owner id, so the outcome is repeatable.
func pruneIdleOwnerLocked() {
	drop := ""
	for owner, t := range jobs.owners {
		if owner == "" || t == nil {
			continue
		}
		busy := false
		for _, j := range t.m {
			j.mu.Lock()
			running := j.done == nil
			j.mu.Unlock()
			if running {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		if drop == "" || owner < drop {
			drop = owner
		}
	}
	if drop != "" {
		delete(jobs.owners, drop)
	}
}

// RunOnce runs argv (or a shell string) once; past timeoutS it becomes a
// background job. Polling is a ticker, not Python's tight loop.
func RunOnce(ctx context.Context, argvOrShell string, timeoutS float64, shell bool, argv []string) map[string]any {
	return runOnceWrapped(ctx, nil, argvOrShell, timeoutS, shell, argv)
}

// runOnceWrapped runs one command under an optional OS-barrier prefix
// (sandbox-exec's profile on the Mac, bubblewrap's hidden paths on Linux):
// prefix nil runs bare, a prefix ending in "/bin/sh -c" takes the shell
// string, any other prefix takes argv.
func runOnceWrapped(ctx context.Context, prefix []string, argvOrShell string, timeoutS float64, shell bool, argv []string) map[string]any {
	wd, err := WorkingDir(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	var cmd *exec.Cmd
	wrapped := len(prefix) > 0 && prefix[len(prefix)-1] == "-c"
	switch {
	case wrapped:
		args := append(append([]string{}, prefix...), argvOrShell)
		cmd = exec.Command(prefix[0], args[1:]...)
	case len(prefix) > 0:
		cmd = exec.Command(prefix[0], append(append([]string{}, prefix[1:]...), argv...)...)
	case shell:
		cmd = exec.Command("/bin/sh", "-c", argvOrShell)
	default:
		cmd = exec.Command(argvOrShell, argv...)
	}
	cmd.Dir = wd
	cmd.Env = ChildEnv()
	cmd.Stdin = nil
	sysutil.DetachProcess(cmd)
	out, err := os.CreateTemp("", "handcium-hands-*.log")
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	outPath := out.Name()
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		out.Close()
		_ = os.Remove(outPath)
		if len(prefix) > 0 {
			return map[string]any{"ok": false, "error": "the OS barrier failed to start: " + err.Error()}
		}
		return map[string]any{"ok": false, "error": err.Error()}
	}
	doneCh := make(chan struct{})
	trackRunning(cmd, true)
	go func() {
		_ = cmd.Wait()
		trackRunning(cmd, false)
		close(doneCh)
	}()
	deadline := time.NewTimer(time.Duration(timeoutS * float64(time.Second)))
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	defer deadline.Stop()
	for {
		select {
		case <-doneCh:
			out.Close()
			data, _ := os.ReadFile(outPath)
			_ = os.Remove(outPath)
			code := cmd.ProcessState.ExitCode()
			return map[string]any{"ok": code == 0, "exit_code": code, "output": Clip(string(data))}
		case <-deadline.C:
			return registerJob(ctx, cmd, outPath, out, doneCh, timeoutS)
		case <-tick.C:
			select {
			case <-doneCh:
				out.Close()
				data, _ := os.ReadFile(outPath)
				_ = os.Remove(outPath)
				code := cmd.ProcessState.ExitCode()
				return map[string]any{"ok": code == 0, "exit_code": code, "output": Clip(string(data))}
			default:
			}
		case <-ctx.Done():
			// The caller gave up; the job keeps running detached, as in
			// Python where the process owns it. Report it as a job.
			return registerJob(ctx, cmd, outPath, out, doneCh, timeoutS)
		}
	}
}

func registerJob(ctx context.Context, cmd *exec.Cmd, outPath string, out *os.File, doneCh chan struct{}, timeoutS float64) map[string]any {
	owner := ownerFrom(ctx)
	jobID := sysutil.RandID("job_", 5)
	j := &job{cmd: cmd, path: outPath, started: time.Now(), doneCh: doneCh, expires: AllowExpiry(ctx)}
	jobs.Lock()
	jobTableLocked(owner).m[jobID] = j
	jobs.Unlock()
	if !j.expires.IsZero() {
		go func() {
			d := time.Until(j.expires)
			if d < 0 {
				d = 0
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				select {
				case <-doneCh:
					return
				default:
				}
				j.mu.Lock()
				finished := j.done != nil
				j.mu.Unlock()
				if !finished {
					killJobProcess(cmd)
				}
			case <-doneCh:
			}
		}()
	}
	go func() {
		<-doneCh
		code := cmd.ProcessState.ExitCode()
		j.mu.Lock()
		j.done = &code
		j.mu.Unlock()
		out.Close()
		finishJob(owner, jobID, j)
	}()
	return map[string]any{
		"ok": true, "job": jobID,
		"note": fmt.Sprintf("still running after %ds, so it became a background job. Call job_output with job_id=%s to read it.", int(timeoutS), jobID),
	}
}

func finishJob(owner, jobID string, j *job) {
	jobs.Lock()
	defer jobs.Unlock()
	t := jobTableLocked(owner)
	t.finished = append(t.finished, jobID)
	for len(t.finished) > maxFinishedJobs {
		oldID := t.finished[0]
		t.finished = t.finished[1:]
		old := t.m[oldID]
		if old == nil {
			continue
		}
		delete(t.m, oldID)
		old.mu.Lock()
		p := old.path
		old.path = ""
		old.mu.Unlock()
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

// JobOutput reads a job this caller owns. A job belonging to another owner is
// refused without revealing its output, path, command or timing.
func JobOutput(ctx context.Context, jobID string, tailLines int) map[string]any {
	owner := ownerFrom(ctx)
	jobs.Lock()
	t := jobs.owners[owner]
	var j *job
	if t != nil {
		j = t.m[jobID]
	}
	otherOwner := false
	if j == nil {
		for o, ot := range jobs.owners {
			if o == owner || ot == nil {
				continue
			}
			if _, ok := ot.m[jobID]; ok {
				otherOwner = true
				break
			}
		}
	}
	jobs.Unlock()
	if j == nil {
		if otherOwner {
			return map[string]any{"ok": false, "error": fmt.Sprintf("job %q is not yours", jobID)}
		}
		return map[string]any{"ok": false, "error": fmt.Sprintf("unknown job %q (this process keeps jobs only in memory; a server restart loses them)", jobID)}
	}
	j.mu.Lock()
	path := j.path
	done := j.done
	j.mu.Unlock()
	var data []byte
	if path != "" {
		data, _ = os.ReadFile(path)
	}
	text := string(data)
	lines := strings.Split(text, "\n")
	if tailLines < 1 {
		tailLines = 1
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	var exitCode any
	if done != nil {
		exitCode = *done
	}
	return map[string]any{
		"ok": true, "running": done == nil, "exit_code": exitCode,
		"seconds": math.Round(time.Since(j.started).Seconds()*10) / 10,
		"output":  Clip(strings.Join(lines, "\n")),
	}
}

// CheckCommand enforces the Mac-compute and mode gates for a shell command.
// It returns an explicit refusal map (ok=false, blocked=true) when blocked,
// or nil when the command may run.
func CheckCommand(ctx context.Context, command string) map[string]any {
	if built := MacBuildWhy(command); built != "" {
		logLine("run_command refused reason=compute")
		return map[string]any{
			"ok": false, "blocked": true, "compute": true,
			"error":   fmt.Sprintf("blocked: %q is a build, a test or an install, and those run on a compute box, never on this machine. Use box(name, command) with a configured box name (set HANDCIUM_BOXES if none are listed). Nothing ran.", built),
			"command": command,
		}
	}
	if why := Gate(ctx, command); why != "" {
		logLine(fmt.Sprintf("run_command refused reason=blocked mode=%s", Mode))
		return map[string]any{
			"ok": false, "blocked": true, "mode": Mode,
			"error":   fmt.Sprintf("blocked: %s. This harness runs commands in %s mode; a person has to run this one, or the mode has to be widened before it starts.", why, Mode),
			"command": command,
		}
	}
	return nil
}

// RunCommand is the shell tool with the Mac-compute and mode gates.
func RunCommand(ctx context.Context, command string, timeoutS float64) map[string]any {
	if refused := CheckCommand(ctx, command); refused != nil {
		return refused
	}
	t := timeoutS
	if t == 0 {
		t = 100
	}
	capS := math.Max(1, math.Min(t, CommandCapS))
	// Safe and work mode always run under the operating system barrier: the
	// gate checks the words of a command, but only the barrier sees what the
	// running process actually opens, so a search, a glob or a config-driven
	// child cannot walk around the gate. macOS: sandbox-exec with the
	// profile. Linux: bubblewrap hiding the protected paths; without it safe
	// mode refuses and says so (BarrierRefusal), work mode runs bare and logs.
	if Mode == "work" || Mode == "safe" {
		if runtimeGOOS == "darwin" {
			if why := BarrierRefusal(); why != "" {
				return map[string]any{"ok": false, "blocked": true, "error": why + " Nothing ran."}
			}
			return runOnceWrapped(ctx, []string{sandboxExecPath, "-p", SandboxProfile(), "/bin/sh", "-c"}, command, capS, true, nil)
		}
		if runtimeGOOS == "linux" && bwrapPath() != "" {
			return runOnceWrapped(ctx, append(linuxBarrierPrefix(), "/bin/sh", "-c"), command, capS, true, nil)
		}
		if why := BarrierRefusal(); why != "" {
			logLine("run_command refused reason=no_os_barrier")
			return map[string]any{"ok": false, "blocked": true, "error": why + " Nothing ran."}
		}
		logLine("work mode runs without an OS barrier on this system (bubblewrap missing, landlock not wired)")
	}
	return RunOnce(ctx, command, capS, true, nil)
}

// Box runs one gated command on a compute box over ssh.
func Box(ctx context.Context, name, command, action string) map[string]any {
	alias := strings.TrimSpace(name)
	known := false
	for _, b := range Boxes {
		if b == alias {
			known = true
		}
	}
	if !known {
		hint := "the local machine is not a box; pick one of the names above"
		if len(Boxes) == 0 {
			hint = "no compute boxes are configured; set HANDCIUM_BOXES to a comma-separated list of box names"
		}
		return map[string]any{"ok": false, "error": fmt.Sprintf("unknown box %q", alias),
			"boxes": Boxes, "hint": hint}
	}
	if action == "health" {
		command = "uname -sr; nproc; df -h / | tail -1"
	}
	if strings.TrimSpace(command) == "" {
		return map[string]any{"ok": false, "error": "no command given", "hint": "box(name, 'ls ~/work')"}
	}
	if why := BoxGate(command); why != "" {
		logLine(fmt.Sprintf("box %s refused reason=blocked", alias))
		return map[string]any{"ok": false, "blocked": true, "box": alias, "error": "blocked: " + why}
	}
	logLine(fmt.Sprintf("box %s: run", alias))
	started := time.Now()
	// PermitLocalCommand=no: ssh options win over ~/.ssh/config, so a config
	// planted before this door ran cannot make ssh run a LocalCommand. And on
	// the Mac ssh runs under the sandbox profile, so any config-driven child
	// — a ProxyCommand, a Match exec — cannot read a protected path and carry
	// it back in the box output (round 3, 28 Dec). On Linux ssh cannot run
	// under bubblewrap: the user namespace shows root-owned system ssh
	// configs as nobody and ssh refuses them ("Bad owner or permissions"),
	// so there the config-write refusal is the only barrier and a
	// PRE-PLANTED ProxyCommand stays a known residual (test canary).
	sshArgv := []string{"-o", "BatchMode=yes", "-o", "PermitLocalCommand=no", "-o", "ConnectTimeout=8", alias, command}
	var out map[string]any
	if Mode == "work" || Mode == "safe" {
		if runtimeGOOS == "darwin" && BarrierRefusal() == "" {
			out = runOnceWrapped(ctx, append([]string{sandboxExecPath, "-p", SandboxProfile()}, "ssh"), "", CommandCapS, false, sshArgv)
		} else {
			out = RunOnce(ctx, "ssh", CommandCapS, false, sshArgv)
		}
	} else {
		out = RunOnce(ctx, "ssh", CommandCapS, false, sshArgv)
	}
	ok, _ := out["ok"].(bool)
	code, _ := out["exit_code"].(int)
	logLine(fmt.Sprintf("box %s -> ok=%v exit=%d %.1fs", alias, ok, code, time.Since(started).Seconds()))
	out["box"] = alias
	out["command"] = command
	return out
}

// AskT3 puts a job in T3's hands; the turn ends and T3 writes back here.
func AskT3(ctx context.Context, what, detail string) (map[string]any, error) {
	text := strings.TrimSpace(what)
	if text == "" {
		return map[string]any{"ok": false,
			"error": "say what you need in `what`, for example: 'copy this project to a compute box and run the Godot import, then tell me the exit line'"}, nil
	}
	wd, err := WorkingDir(ctx)
	if err != nil {
		return nil, err
	}
	record := map[string]any{
		"at": time.Now().Format("2006-01-02T15:04:05"), "cwd": wd,
		"what": text, "detail": strings.TrimSpace(detail),
	}
	if err := os.MkdirAll(requestsDir(), 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(requestsDir(), time.Now().Format("20060102-150405")+".json")
	if IsProtectedPath(path) {
		return map[string]any{"ok": false, "error": fmt.Sprintf("%q is a protected control path", path)}, nil
	}
	data, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return nil, err
	}
	logLine(fmt.Sprintf("ask_t3: recorded bytes=%d", len(data)))
	return map[string]any{"ok": true, "request": record, "recorded": path,
		"note": "T3 has this and the turn ends here. Its result arrives as the next message in this chat; carry on from it."}, nil
}

func gitWorkdirAllowed(ctx context.Context) error {
	wd, err := WorkingDir(ctx)
	if err != nil {
		return err
	}
	r, err := realPath(wd)
	if err != nil {
		return err
	}
	if IsProtectedPath(r) {
		return &ProtectedPathError{Path: r}
	}
	return nil
}

func GitStatus(ctx context.Context) map[string]any {
	if err := gitWorkdirAllowed(ctx); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	return RunOnce(ctx, "git", 20, false, gitSafeArgs("status", "--short", "--branch"))
}

func GitDiff(ctx context.Context, path string, staged bool) map[string]any {
	if err := gitWorkdirAllowed(ctx); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	// A diff prints whatever changed in the worktree; the tree holds the
	// paths. Look at the changed paths first and refuse when a protected
	// file would be printed (round 3, 28 Dec) — in every mode, because the
	// tool bypasses the run_command gate and sandbox.
	wd, err := WorkingDir(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if why := gitChangedProtectedWhy(ctx, wd); why != "" {
		return map[string]any{"ok": false, "blocked": true,
			"error": "refused: git diff would print " + why + "; nothing ran"}
	}
	args := []string{"diff", "--no-ext-diff"}
	if staged {
		args = append(args, "--cached")
	}
	if path != "" {
		if strings.ContainsAny(path, ";|&$`<>\n\r") {
			return map[string]any{"ok": false, "error": fmt.Sprintf("invalid path for git diff: %q", path)}
		}
		full, err := Resolve(ctx, path)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		args = append(args, "--", full)
	}
	return RunOnce(ctx, "git", 30, false, gitSafeArgs(args...))
}

func GitLog(ctx context.Context, limit int) map[string]any {
	if err := gitWorkdirAllowed(ctx); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	return RunOnce(ctx, "git", 20, false, gitSafeArgs("log", "--oneline", "-n", strconv.Itoa(limit)))
}

// ---- skills -----------------------------------------------------------------

func skillsRoot() string {
	if r := os.Getenv("HANDCIUM_SKILLS_ROOT"); r != "" {
		return r
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "skills")
}

func ListSkills() map[string]any {
	root := skillsRoot()
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return map[string]any{"ok": false, "error": fmt.Sprintf("no skills folder at %s", root)}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() && !IsProtectedPath(filepath.Join(root, e.Name())) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	rows := []map[string]any{}
	for _, name := range names {
		summary := ""
		data, err := os.ReadFile(filepath.Join(root, name, "SKILL.md"))
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(strings.ToLower(line), "description:") {
					summary = sysutil.TruncateRunes(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]), 180)
					break
				}
			}
		}
		rows = append(rows, map[string]any{"name": name, "summary": summary})
	}
	return map[string]any{"ok": true, "count": len(rows), "skills": rows}
}

func ReadSkill(name string, maxChars int) (map[string]any, error) {
	name = strings.Trim(strings.TrimSpace(name), "/")
	if name == "" || strings.Contains(name, "/") || strings.HasPrefix(name, ".") {
		return nil, fmt.Errorf("a skill is one folder name, not a path")
	}
	root, err := realPath(skillsRoot())
	if err != nil {
		return nil, err
	}
	full, err := realPath(filepath.Join(root, name))
	if err != nil {
		return nil, err
	}
	if !isWithin(root, full) {
		return nil, fmt.Errorf("that path is outside the skills folder")
	}
	path, err := realPath(filepath.Join(full, "SKILL.md"))
	if err != nil {
		return nil, err
	}
	if IsProtectedPath(full) || IsProtectedPath(path) {
		return nil, &ProtectedPathError{Path: path}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("no SKILL.md in %q", name)}, nil
	}
	text := string(data)
	cap := maxChars
	if cap == 0 {
		cap = 20000
	}
	if cap < 1000 {
		cap = 1000
	}
	if cap > MaxText {
		cap = MaxText
	}
	r := []rune(text)
	cut := len(r) > cap
	if cut {
		text = string(r[:cap])
	}
	return map[string]any{"ok": true, "name": name, "text": text, "cut": cut, "bytes": len(data)}, nil
}

// ---- why stuck / notify -----------------------------------------------------

func recoveriesDir() string {
	if d := os.Getenv("HANDCIUM_RECOVERIES_DIR"); d != "" {
		return d
	}
	return filepath.Join(stateDir(), "recoveries")
}

func stuckText(data map[string]any) string {
	status, _ := data["status"].(string)
	if status == "none" || status == "" {
		if _, has := data["steps"]; !has {
			return "No recovery was needed."
		}
		status = "recovering"
	}
	mark := map[string]string{"recovering": "still trying", "stuck": "STOPPED", "done": "recovered"}[status]
	if mark == "" {
		mark = status
	}
	since, _ := data["since"].(float64)
	end := float64(time.Now().UnixMilli()) / 1000.0
	if v, ok := data["stoppedAt"].(float64); ok && v > 0 {
		end = v
	} else if v, ok := data["doneAt"].(float64); ok && v > 0 {
		end = v
	}
	age := 0
	if since > 0 {
		age = int(end - since)
		if age < 0 {
			age = 0
		}
	}
	attempts, _ := data["attempts"].(float64)
	line := fmt.Sprintf("%s for %ds, %d attempt(s)", mark, age, int(attempts))
	if why, _ := data["why"].(string); why != "" {
		line += ": " + why
	}
	if steps, ok := data["steps"].([]any); ok {
		if len(steps) > 12 {
			steps = steps[len(steps)-12:]
		}
		for _, s := range steps {
			m, _ := s.(map[string]any)
			tv, _ := m["t"].(float64)
			when := time.Unix(int64(tv), 0).Format("15:04:05")
			okStr := "ok"
			if b, has := m["ok"].(bool); has && !b {
				okStr = "failed"
			}
			extra := ""
			if d, _ := m["detail"].(string); d != "" {
				extra = " (" + d + ")"
			}
			what, _ := m["what"].(string)
			line += fmt.Sprintf("\n  %s  %s  %s%s", when, what, okStr, extra)
		}
	}
	return line
}

// WhyStuck is this thread's recovery row, read-only.
func WhyStuck(ctx context.Context) map[string]any {
	session := ctxSession(ctx)
	if session == "" {
		session = "tunnel"
	}
	if StuckRow != nil {
		row, say, ok := StuckRow(session)
		if ok {
			return map[string]any{"ok": true, "row": row, "say": say}
		}
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return -1
	}, session)
	if len(safe) > 64 {
		safe = safe[:64]
	}
	if safe == "" {
		safe = "tunnel"
	}
	recPath := filepath.Join(recoveriesDir(), safe+".json")
	if IsProtectedPath(recPath) {
		return map[string]any{"ok": false, "error": fmt.Sprintf("%q is a protected control path", recPath)}
	}
	data, err := os.ReadFile(recPath)
	if err != nil {
		row := map[string]any{"status": "none", "attempts": 0, "since": nil, "steps": []any{}}
		return map[string]any{"ok": true, "row": row, "say": stuckText(row)}
	}
	var row map[string]any
	if json.Unmarshal(data, &row) != nil {
		return map[string]any{"ok": false, "error": "the recovery row could not be read (bad JSON)"}
	}
	return map[string]any{"ok": true, "row": row, "say": stuckText(row)}
}

// NotifyPhone sends one capped line to the user's phone through core notify.
func NotifyPhone(text, why string) map[string]any {
	body := strings.TrimSpace(text)
	if body == "" {
		return map[string]any{"ok": false, "sent": false,
			"error": "say what to send in `text`; a blank message would buzz their phone for nothing"}
	}
	if NotifySend == nil {
		return map[string]any{"ok": false, "sent": false, "error": "the phone half is not available (notify not wired)"}
	}
	if phoneSent.Load() >= PhoneMaxPerRun {
		return map[string]any{"ok": false, "sent": false,
			"error": fmt.Sprintf("this process has already sent %d messages; a channel that buzzes constantly gets muted. Say it in the reply instead", PhoneMaxPerRun)}
	}
	if why != "" {
		body += "\n\n(" + sysutil.TruncateRunes(strings.TrimSpace(why), 200) + ")"
	}
	got := NotifySend(body)
	if sent, _ := got["sent"].(bool); sent {
		n := phoneSent.Add(1)
		logLine(fmt.Sprintf("notify_phone: sent (%d/%d this run)", n, PhoneMaxPerRun))
	}
	return got
}

// ---- steps for you: cards, never jobs ---------------------------------------

// StepForYou hands a human-only step to the user. It never runs the command:
// there is deliberately no code path from here to a process.
func StepForYou(ctx context.Context, command, folder, expect, why string) (map[string]any, error) {
	command = strings.TrimSpace(command)
	expect = strings.TrimSpace(expect)
	folder = strings.TrimSpace(folder)
	if folder == "" {
		wd, err := WorkingDir(ctx)
		if err != nil {
			return nil, err
		}
		folder = wd
	}
	if command == "" {
		return map[string]any{"ok": false, "ran": false,
			"error": "a step needs the exact command the user should run in `command`; if the step is not a command, say what to click in the same field"}, nil
	}
	if expect == "" {
		return map[string]any{"ok": false, "ran": false,
			"error": "a step needs `expect`, what they should see when it worked. Without it the step cannot be marked done or failed, only guessed at"}, nil
	}
	wd, err := WorkingDir(ctx)
	if err != nil {
		return nil, err
	}
	ident := time.Now().Format("20060102-150405") + "-" + sysutil.RandHex(3)
	owner := ownerFrom(ctx)
	record := map[string]any{
		"id": ident, "at": time.Now().Format("2006-01-02T15:04:05"), "cwd": wd,
		"command": command, "folder": folder, "expect": expect,
		"why": strings.TrimSpace(why), "status": "waiting", "doneAt": nil, "result": "",
	}
	// Local stdio calls have no owner and keep the old record shape.
	if owner != "" {
		record["owner"] = owner
	}
	if err := os.MkdirAll(stepsDir(), 0o755); err != nil {
		return map[string]any{"ok": false, "ran": false, "error": fmt.Sprintf("the step could not be recorded (%v)", err)}, nil
	}
	data, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return nil, err
	}
	stepPath := filepath.Join(stepsDir(), ident+".json")
	if IsProtectedPath(stepPath) {
		return map[string]any{"ok": false, "ran": false, "error": fmt.Sprintf("%q is a protected control path", stepPath)}, nil
	}
	if err := os.WriteFile(stepPath, data, 0o644); err != nil {
		return map[string]any{"ok": false, "ran": false, "error": fmt.Sprintf("the step could not be recorded (%v)", err)}, nil
	}
	logLine(fmt.Sprintf("step_for_you: recorded id=%s bytes=%d", ident, len(data)))
	phone := map[string]any{"sent": false}
	func() {
		defer func() { _ = recover() }()
		phone = NotifyPhone(fmt.Sprintf("Step for you: %s", sysutil.TruncateRunes(command, 120)),
			sysutil.TruncateRunes(expect, 150))
	}()
	return map[string]any{
		"ok": true, "ran": false, "id": ident, "step": record, "phone": phone,
		"say": fmt.Sprintf("**STEP FOR YOU, not run yet.** In `%s`, run:\n\n    %s\n\nExpect: %s\n\nTell me it is done (or what it said instead) and I will carry on. `step_done` with id `%s` marks it.", folder, command, expect, ident),
	}, nil
}

var stepIDPattern = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[0-9a-f]{6}$`)

func stepOwner(record map[string]any) string {
	owner, _ := record["owner"].(string)
	return owner
}

// StepDone marks a handed-over step done or failed.
func StepDone(ctx context.Context, stepID, result string, failed bool) map[string]any {
	stepID = strings.TrimSpace(stepID)
	if stepID == "" {
		return map[string]any{"ok": false, "error": "which step? pass the `step_id` from step_for_you"}
	}
	if !stepIDPattern.MatchString(stepID) {
		return map[string]any{"ok": false, "error": fmt.Sprintf("invalid step id %q; pass the id from step_for_you", stepID)}
	}
	baseDir, err := realPath(stepsDir())
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("step folder could not be resolved (%v)", err)}
	}
	candidate := filepath.Join(baseDir, stepID+".json")
	if fi, err := os.Lstat(candidate); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return map[string]any{"ok": false, "error": fmt.Sprintf("step %q is a symlink and cannot be marked", stepID)}
	}
	path, err := realPath(candidate)
	if err != nil || path == baseDir || !isWithin(baseDir, path) {
		return map[string]any{"ok": false, "error": fmt.Sprintf("step %q resolves outside the steps folder", stepID)}
	}
	if IsProtectedPath(baseDir) || IsProtectedPath(path) {
		return map[string]any{"ok": false, "error": fmt.Sprintf("%q is a protected control path", path)}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("no step with id %q; nothing was marked", stepID)}
	}
	var record map[string]any
	if json.Unmarshal(data, &record) != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("that step could not be read (%s)", stepID)}
	}
	if stepOwner(record) != ownerFrom(ctx) {
		logLine(fmt.Sprintf("step_done: %s refused reason=not_owner", stepID))
		return map[string]any{"ok": false, "error": fmt.Sprintf("step %q is not yours; nothing was marked", stepID)}
	}
	if failed {
		record["status"] = "failed"
	} else {
		record["status"] = "done"
	}
	record["doneAt"] = time.Now().Format("2006-01-02T15:04:05")
	record["result"] = sysutil.TruncateRunes(strings.TrimSpace(result), 4000)
	out, err := json.MarshalIndent(record, "", " ")
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("that step could not be updated (%s)", stepID)}
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("that step could not be updated (%s)", stepID)}
	}
	logLine(fmt.Sprintf("step_done: %s -> %s", stepID, record["status"]))
	return map[string]any{"ok": true, "step": record}
}

// WaitingSteps lists every step still waiting on this caller, newest last.
// Steps made by another owner are never listed.
func WaitingSteps(ctx context.Context) map[string]any {
	owner := ownerFrom(ctx)
	out := []any{}
	entries, err := os.ReadDir(stepsDir())
	if err == nil {
		names := []string{}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			stepPath := filepath.Join(stepsDir(), name)
			if IsProtectedPath(stepPath) {
				continue
			}
			data, err := os.ReadFile(stepPath)
			if err != nil {
				continue
			}
			var record map[string]any
			if json.Unmarshal(data, &record) != nil {
				continue
			}
			if record["status"] == "waiting" && stepOwner(record) == owner {
				out = append(out, record)
			}
		}
	}
	return map[string]any{"ok": true, "waiting": out, "count": len(out)}
}

// ---- dispatch ---------------------------------------------------------------

// TunnelAsks names the tools that need a human grant from the tunnel side.
var TunnelAsks = map[string]string{
	"write_file":   "write",
	"edit_file":    "write",
	"run_command":  "run",
	"box":          "run",
	"ask_t3":       "write",
	"notify_phone": "run",
	"step_for_you": "write",
	"step_done":    "write",
	"spawn_lane":   "run",
}

// ToolNames is every tool this server and the in-process hands offer.
var ToolNames = []string{
	"read_file", "write_file", "edit_file", "list_dir", "run_command",
	"job_output", "box", "ask_t3", "git_status", "git_diff", "git_log",
	"list_skills", "read_skill", "why_stuck", "notify_phone",
	"add_related_folder", "related", "drop_related_folder",
	"step_for_you", "step_done", "waiting_steps",
	"spawn_lane", "lanes", "lane_read", "lane_wait",
}

func reasonOfErr(err error) string {
	if err == nil {
		return "ok"
	}
	var protected *ProtectedPathError
	if errors.As(err, &protected) {
		return "protected"
	}
	var outside *OutsideFolder
	if errors.As(err, &outside) {
		return "outside"
	}
	var gitWrite *GitWriteError
	if errors.As(err, &gitWrite) {
		return "git_internal"
	}
	if os.IsNotExist(err) {
		return "not_found"
	}
	if os.IsPermission(err) {
		return "permission_denied"
	}
	return reasonFromText(err.Error())
}

func reasonFromText(s string) string {
	l := strings.ToLower(s)
	switch {
	case strings.Contains(l, "protected"):
		return "protected"
	case strings.Contains(l, "outside"):
		return "outside"
	case strings.Contains(l, ".git folder"):
		return "git_internal"
	case strings.Contains(l, "not a file"), strings.Contains(l, "not a directory"),
		strings.Contains(l, "not found"), strings.Contains(l, "no such file"),
		strings.Contains(l, "unknown job"):
		return "not_found"
	case strings.Contains(l, "permission denied"):
		return "permission_denied"
	case strings.Contains(l, "invalid"), strings.Contains(l, "unparseable"), strings.Contains(l, "unknown tool"):
		return "invalid"
	case strings.Contains(l, "refused"), strings.Contains(l, "not allowed"),
		strings.Contains(l, "not available"), strings.Contains(l, "outside the"):
		return "refused"
	}
	return "failed"
}

func failureReason(result map[string]any) string {
	if result == nil {
		return "failed"
	}
	if b, _ := result["needs_human"].(bool); b {
		return "no_grant"
	}
	if b, _ := result["blocked"].(bool); b {
		if c, _ := result["compute"].(bool); c {
			return "compute"
		}
		return "blocked"
	}
	if s, _ := result["error"].(string); s != "" {
		return reasonFromText(s)
	}
	return "failed"
}

// CallTool runs one tool and returns Python's result-dict shape. An unknown
// tool or malformed use returns an error (the loop formats it as
// "Type: message"; the MCP layer packs it as an isError result).
func CallTool(ctx context.Context, name string, args map[string]any, viaTunnel bool) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	if viaTunnel {
		if name == "add_related_folder" || name == "drop_related_folder" {
			logLine(fmt.Sprintf("%s refused: reason=unavailable", name))
			return map[string]any{
				"ok": false, "tool": name, "unavailable": true,
				"error": fmt.Sprintf("%s is not available on web doors; folders are set on this machine only", name),
			}, nil
		}
		if need, ok := TunnelAsks[name]; ok && !AllowGrants(ctx)[need] {
			what := "write files"
			flag := "--write"
			if need == "run" {
				what = "run commands"
				flag = "--run"
			}
			logLine(fmt.Sprintf("%s refused: reason=no_grant need=%s", name, need))
			sess := ctxSession(ctx)
			if sess == "" {
				sess = "<id>"
			}
			dir, derr := WorkingDir(ctx)
			if derr != nil || dir == "" {
				dir = "<dir>"
			}
			return map[string]any{
				"ok": false, "needs_human": true, "tool": name,
				"error": fmt.Sprintf("this session may not %s without a fresh grant. Run, on this machine: handcium hands allow --session %s --cwd %s --minutes 15 %s - and this call works until it expires. Nothing was written or run.", what, sess, dir, flag),
			}, nil
		}
	}
	started := time.Now()
	result, err := dispatch(ctx, name, args)
	if err != nil {
		logLine(fmt.Sprintf("%s %.1fs -> ok=false reason=%s", name, time.Since(started).Seconds(), reasonOfErr(err)))
		return nil, err
	}
	ok, _ := result["ok"].(bool)
	if ok {
		logLine(fmt.Sprintf("%s %.1fs -> ok=true", name, time.Since(started).Seconds()))
	} else {
		logLine(fmt.Sprintf("%s %.1fs -> ok=false reason=%s", name, time.Since(started).Seconds(), failureReason(result)))
	}
	return result, nil
}

func dispatch(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	switch name {
	case "read_file":
		return ReadFile(ctx, argStr(args, "path"), argInt(args, "start_line", 1), argInt(args, "max_lines", 2000)), nil
	case "write_file":
		return WriteFile(ctx, argStr(args, "path"), argStr(args, "content"))
	case "edit_file":
		return EditFile(ctx, argStr(args, "path"), argStr(args, "old"), argStr(args, "new"))
	case "list_dir":
		return ListDir(ctx, argStr(args, "path")), nil
	case "run_command":
		return RunCommand(ctx, argStr(args, "command"), argFloat(args, "timeout_s", 100)), nil
	case "job_output":
		return JobOutput(ctx, argStr(args, "job_id"), argInt(args, "tail_lines", 400)), nil
	case "box":
		action := argStr(args, "action")
		if action == "" {
			action = "sh"
		}
		return Box(ctx, argStr(args, "name"), argStr(args, "command"), action), nil
	case "ask_t3":
		return AskT3(ctx, argStr(args, "what"), argStr(args, "detail"))
	case "git_status":
		return GitStatus(ctx), nil
	case "git_diff":
		return GitDiff(ctx, argStr(args, "path"), argBool(args, "staged", false)), nil
	case "git_log":
		return GitLog(ctx, argInt(args, "limit", 20)), nil
	case "list_skills":
		return ListSkills(), nil
	case "read_skill":
		return ReadSkill(argStr(args, "name"), argInt(args, "max_chars", 20000))
	case "why_stuck":
		return WhyStuck(ctx), nil
	case "notify_phone":
		return NotifyPhone(argStr(args, "text"), argStr(args, "why")), nil
	case "add_related_folder":
		return AddRelatedFolder(ctx, argStr(args, "path"), argStr(args, "why")), nil
	case "related":
		return Related(ctx), nil
	case "drop_related_folder":
		return DropRelatedFolder(ctx, argStr(args, "path")), nil
	case "step_for_you":
		return StepForYou(ctx, argStr(args, "command"), argStr(args, "folder"), argStr(args, "expect"), argStr(args, "why"))
	case "step_done":
		return StepDone(ctx, argStr(args, "step_id"), argStr(args, "result"), argBool(args, "failed", false)), nil
	case "waiting_steps":
		return WaitingSteps(ctx), nil
	case "spawn_lane":
		if LanesImpl == nil {
			return map[string]any{"ok": false, "error": "lanes are not available in this process"}, nil
		}
		return LanesImpl.Spawn(ctx, argStr(args, "task"), argStr(args, "site")), nil
	case "lanes":
		if LanesImpl == nil {
			return map[string]any{"ok": false, "error": "lanes are not available in this process"}, nil
		}
		return LanesImpl.Lanes(ctx), nil
	case "lane_read":
		if LanesImpl == nil {
			return map[string]any{"ok": false, "error": "lanes are not available in this process"}, nil
		}
		return LanesImpl.LaneRead(ctx, argStr(args, "lane")), nil
	case "lane_wait":
		if LanesImpl == nil {
			return map[string]any{"ok": false, "error": "lanes are not available in this process"}, nil
		}
		return LanesImpl.LaneWait(ctx, argStr(args, "lane"), argFloat(args, "timeout_s", 120)), nil
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

var allowMu sync.Mutex

// AllowMain is `hands allow --session <id> --cwd <dir> --minutes 15 [--write] [--run]`:
// leave a fresh session-scoped tunnel grant for the bound session and folder,
// expiring after the given minutes.
func AllowMain(ctx context.Context, argv []string) int {
	fs := flag.NewFlagSet("allow", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		sessionID string
		cwd       string
		minutes   float64
		wantWrite bool
		wantRun   bool
	)
	fs.StringVar(&sessionID, "session", "", "session ID to grant access to")
	fs.StringVar(&cwd, "cwd", "", "project directory to grant access to")
	fs.Float64Var(&minutes, "minutes", 15.0, "grant duration in minutes")
	fs.BoolVar(&wantWrite, "write", false, "grant write access")
	fs.BoolVar(&wantRun, "run", false, "grant run access")
	if err := fs.Parse(argv); err != nil {
		fmt.Fprintf(os.Stderr, "cannot grant: %v\nusage: handcium hands allow --session <id> --cwd <dir> [--minutes 15] [--write] [--run]\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "cannot grant: unexpected arguments: %s\nusage: handcium hands allow --session <id> --cwd <dir> [--minutes 15] [--write] [--run]\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if strings.TrimSpace(sessionID) == "" {
		sessionID = os.Getenv("HANDCIUM_SESSION_ID")
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = os.Getenv("HANDCIUM_CWD")
	}
	cfg, err := ResolveServerConfig(sessionID, cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot grant: %v\n", err)
		return 2
	}
	allow := []string{}
	if wantWrite {
		allow = append(allow, "write")
	}
	if wantRun {
		allow = append(allow, "run")
	}
	if len(allow) == 0 {
		allow = []string{"run", "write"}
	} else {
		sort.Strings(allow)
	}
	if minutes < 1 {
		minutes = 1
	}
	if maxMinutes := MaxGrantDuration.Minutes(); minutes > maxMinutes {
		minutes = maxMinutes
	}

	allowPath := AllowPath()
	if err := os.MkdirAll(filepath.Dir(allowPath), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "cannot grant: %v\n", err)
		return 1
	}

	now := float64(time.Now().UnixMilli()) / 1000.0
	expires := now + minutes*60

	allowMu.Lock()
	table := readAllowTable(allowPath)
	for id, g := range table {
		if g.Expires < now || strings.TrimSpace(g.CWD) == "" {
			delete(table, id)
		}
	}
	table[cfg.SessionID] = allowGrant{
		CWD:     cfg.CWD,
		Expires: expires,
		Allow:   allow,
	}
	data, err := json.MarshalIndent(table, "", " ")
	if err != nil {
		allowMu.Unlock()
		fmt.Fprintf(os.Stderr, "cannot grant: %v\n", err)
		return 1
	}
	err = sysutil.WriteFileAtomic(allowPath, data, 0o600)
	allowMu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot grant: %v\n", err)
		return 1
	}

	fmt.Printf("granted %v for session %s in %s until %s\n", allow, cfg.SessionID, cfg.CWD,
		time.Unix(int64(expires), 0).UTC().Format("2006-01-02T15:04:05Z"))
	fmt.Printf("the hands server reads it from %s\n", allowPath)
	return 0
}
