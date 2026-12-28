package hands

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
)

// MaxGrantDuration is the longest a grant may last.
const MaxGrantDuration = 8 * time.Hour

// ProtectedPathError says a path is one of the server's own control paths.
type ProtectedPathError struct{ Path string }

func (e *ProtectedPathError) Error() string {
	return fmt.Sprintf("%q is a protected control path", e.Path)
}

// GitWriteError says a write would land inside a .git folder.
type GitWriteError struct{ Path string }

func (e *GitWriteError) Error() string {
	return fmt.Sprintf("writes inside a .git folder are refused: %q", e.Path)
}

var (
	runtimeGOOS     = runtime.GOOS
	sandboxExecPath = "/usr/bin/sandbox-exec"
)

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

func canonicalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = expandUser(p)
	r, err := realPath(p)
	if err != nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			r = abs
		} else {
			r = p
		}
	}
	return filepath.Clean(r)
}

// bridgeTokenNames are Handcium's own browser-bridge secrets. They are matched
// by name as well as by folder, because the checkout that holds them can sit
// anywhere and a folder list cannot cover every copy.
var bridgeTokenNames = map[string]bool{
	".bridge-token":    true,
	"bridge-token.txt": true,
}

func isBridgeTokenFile(path string) bool {
	return bridgeTokenNames[strings.ToLower(filepath.Base(canonicalPath(path)))]
}

func protectedPaths() []string {
	h := homeDir()
	raw := []string{
		filepath.Join(h, ".local", "state", "handcium-hands"),
		// Handcium's retired bridge tokens live beside its state.
		filepath.Join(h, ".local", "state", "handcium"),
		AllowPath(),
		filepath.Join(h, ".config", "handcium-http-token"),
		filepath.Join(h, ".config", "tunnel-client"),
	}
	if extra := envcompat.Get("PROTECTED_PATHS"); extra != "" {
		raw = append(raw, filepath.SplitList(extra)...)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, p := range raw {
		if strings.TrimSpace(p) == "" {
			continue
		}
		cp := canonicalPath(p)
		if cp == "" || seen[cp] {
			continue
		}
		seen[cp] = true
		out = append(out, cp)
	}
	sort.Strings(out)
	return out
}

// IsProtectedPath is the one check for the server's own control files: it
// resolves symlinks and compares case-insensitively, so links, ../ loops and
// case variants of a protected path all count as protected.
func IsProtectedPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	if isBridgeTokenFile(path) {
		return true
	}
	target := strings.ToLower(canonicalPath(path))
	if target == "" {
		return false
	}
	return coveredBy(protectedPaths(), path)
}

// coveredBy says whether path is one of the bases or inside one. It compares
// names without case, then compares the files themselves, because macOS shows
// one file under several names (/System/Volumes/Data/..., /.vol/..., hard links).
func coveredBy(bases []string, path string) bool {
	real := canonicalPath(path)
	target := strings.ToLower(real)
	stats := []os.FileInfo{}
	for _, p := range bases {
		base := strings.ToLower(p)
		if target == base || isWithin(base, target) {
			return true
		}
		if st, err := os.Stat(p); err == nil {
			stats = append(stats, st)
		}
	}
	for dir := real; ; dir = filepath.Dir(dir) {
		if st, err := os.Stat(dir); err == nil {
			for _, b := range stats {
				if os.SameFile(st, b) {
					return true
				}
			}
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

// writeProtectedPaths may be read but never changed from a web door: the
// folder macOS starts programs from at login, and this program itself.
func writeProtectedPaths() []string {
	out := []string{canonicalPath(filepath.Join(homeDir(), "Library", "LaunchAgents"))}
	if exe, err := os.Executable(); err == nil {
		out = append(out, canonicalPath(exe))
	}
	return out
}

func checkWritable(path, full string) error {
	if isGitInternalPath(path) || isGitInternalPath(full) {
		return &GitWriteError{Path: full}
	}
	if coveredBy(writeProtectedPaths(), full) {
		return &ProtectedPathError{Path: full}
	}
	return nil
}

// AllowedRoots is the colon-separated HANDCIUM_ROOTS entries when set, or
// just the bound --cwd folder when unset (today's behaviour). --cwd remains
// the default folder relative paths resolve against.
func AllowedRoots(ctx context.Context) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(p string) {
		cp := canonicalPath(p)
		if cp == "" || seen[cp] {
			return
		}
		seen[cp] = true
		out = append(out, cp)
	}
	if raw := envcompat.Get("ROOTS"); raw != "" {
		for _, p := range filepath.SplitList(raw) {
			if s := strings.TrimSpace(p); s != "" {
				add(s)
			}
		}
	}
	if len(out) == 0 {
		if wd, err := WorkingDir(ctx); err == nil {
			add(wd)
		}
	}
	return out
}

func inAllowedRoot(roots []string, p string) bool {
	for _, allowed := range roots {
		if isWithin(allowed, p) {
			return true
		}
	}
	return false
}

// AllowExpiry is when this session's fresh grant expires, or the zero time
// when there is no valid grant for this session and folder.
func AllowExpiry(ctx context.Context) time.Time {
	sessions := allowSessionIDs(ctx)
	if len(sessions) == 0 {
		return time.Time{}
	}
	table := readAllowTable(AllowPath())
	now := float64(time.Now().UnixMicro()) / 1e6
	for _, session := range sessions {
		g, ok := table[session]
		if !ok || g.Expires <= now || strings.TrimSpace(g.CWD) == "" {
			continue
		}
		named, err := realPath(g.CWD)
		if err != nil {
			continue
		}
		root, err := WorkingDir(ctx)
		if err != nil {
			continue
		}
		root, err = realPath(root)
		if err != nil || named != root {
			continue
		}
		exp := g.Expires
		if capExp := now + MaxGrantDuration.Seconds(); exp > capExp {
			exp = capExp
		}
		return time.UnixMilli(int64(exp * 1000))
	}
	return time.Time{}
}

func isGitInternalPath(p string) bool {
	clean := filepath.Clean(expandUser(strings.TrimSpace(p)))
	for _, part := range strings.Split(filepath.ToSlash(clean), "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

func gitSafeArgs(args ...string) []string {
	out := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "diff.external=",
	}
	return append(out, args...)
}

func sandboxQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// SandboxProfile is the macOS sandbox-exec profile for work mode: allow by
// default, deny reading and writing every protected path, deny changing the
// LaunchAgents folder and this program, and deny sudo and launchctl.
func SandboxProfile() string {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	prot := protectedPaths()
	if len(prot) > 0 {
		b.WriteString("(deny file-read* file-write*\n")
		for _, p := range prot {
			fmt.Fprintf(&b, "  (subpath %s)\n", sandboxQuote(p))
			fmt.Fprintf(&b, "  (literal %s)\n", sandboxQuote(p))
		}
		b.WriteString(")\n")
	}
	readOnly := writeProtectedPaths()
	b.WriteString("(deny file-write*\n")
	for _, p := range readOnly {
		fmt.Fprintf(&b, "  (subpath %s)\n", sandboxQuote(p))
	}
	b.WriteString(")\n")
	// Moving a parent folder would give the files above a new, open path.
	parents := map[string]bool{}
	for _, p := range append(prot, readOnly...) {
		for d := filepath.Dir(p); d != filepath.Dir(d); d = filepath.Dir(d) {
			parents[d] = true
		}
	}
	names := make([]string, 0, len(parents))
	for d := range parents {
		names = append(names, d)
	}
	sort.Strings(names)
	b.WriteString("(deny file-write-unlink\n")
	for _, d := range names {
		fmt.Fprintf(&b, "  (literal %s)\n", sandboxQuote(d))
	}
	b.WriteString(")\n")
	b.WriteString("(deny process-exec (literal \"/usr/bin/sudo\") (literal \"/bin/launchctl\"))\n")
	return b.String()
}

var ghPRValueFlags = map[string]bool{
	"-R": true, "--repo": true, "-t": true, "--title": true,
	"-b": true, "--body": true, "-F": true, "--body-file": true,
	"-H": true, "--head": true, "-B": true, "--base": true,
	"-l": true, "--label": true, "-a": true, "--assignee": true,
	"-m": true, "--milestone": true, "--reviewer": true,
}

func workGHForbidden(args []parsedWord) bool {
	prIdx := -1
	for i := 1; i < len(args); i++ {
		if args[i].Dynamic {
			return false
		}
		if args[i].Value == "pr" {
			prIdx = i
			break
		}
	}
	if prIdx < 0 {
		return false
	}
	for i := prIdx + 1; i < len(args); i++ {
		if args[i].Dynamic {
			return false
		}
		w := args[i].Value
		if strings.HasPrefix(w, "-") {
			if !strings.Contains(w, "=") && ghPRValueFlags[w] {
				i++
			}
			continue
		}
		return w == "create" || w == "merge"
	}
	return false
}

func workLexicalDeny(command string) string {
	fields := strings.FieldsFunc(command, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";|&()<>{}", r)
	})
	for i, tok := range fields {
		tok = strings.Trim(tok, "\"'`\\")
		verb := filepath.Base(tok)
		switch verb {
		case "sudo", "launchctl":
			return fmt.Sprintf("%q is refused in work mode: a person runs this one", verb)
		case "git":
			for _, next := range fields[i+1:] {
				w := strings.Trim(next, "\"'`\\")
				if w == "push" {
					return "'git push' is refused in work mode: a person runs this one"
				}
				if !strings.HasPrefix(w, "-") {
					break
				}
			}
		case "gh":
			seenPR := false
			for _, next := range fields[i+1:] {
				w := strings.Trim(next, "\"'`\\")
				if w == "pr" {
					seenPR = true
					continue
				}
				if !seenPR || strings.HasPrefix(w, "-") {
					continue
				}
				if w == "create" || w == "merge" {
					return "'gh pr create/merge' is refused in work mode: a person runs this one"
				}
				break
			}
		}
	}
	return ""
}

func workGate(ctx context.Context, command string) string {
	cmds, errWhy := parseShellCommands(command)
	if errWhy != "" {
		return workLexicalDeny(command)
	}
	for _, cmd := range cmds {
		if len(cmd.Args) == 0 {
			continue
		}
		args, dyn := unwrapForMacBuild(cmd.Args)
		if dyn || len(args) == 0 || args[0].Dynamic {
			if why := workLexicalDeny(command); why != "" {
				return why
			}
			continue
		}
		verb := filepath.Base(args[0].Value)
		switch verb {
		case "sudo", "launchctl":
			return fmt.Sprintf("%q is refused in work mode: a person runs this one", verb)
		case "git":
			subcmd, _, _ := resolveSubcommand("git", args)
			if subcmd == "push" {
				return "'git push' is refused in work mode: a person runs this one"
			}
		case "gh":
			if workGHForbidden(args) {
				return "'gh pr create/merge' is refused in work mode: a person runs this one"
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			if len(args) >= 3 && !args[1].Dynamic && args[2].Dynamic == false && args[1].Value == "-c" {
				if why := workGate(ctx, args[2].Value); why != "" {
					return why
				}
			}
		case "eval":
			if len(args) >= 2 {
				parts := make([]string, 0, len(args)-1)
				dyn := false
				for _, a := range args[1:] {
					if a.Dynamic {
						dyn = true
						break
					}
					parts = append(parts, a.Value)
				}
				if !dyn {
					if why := workGate(ctx, strings.Join(parts, " ")); why != "" {
						return why
					}
				}
			}
		}
		wd, _ := WorkingDir(ctx)
		candidates := extractPathCandidates(verb, cmd.Args)
		for _, redir := range cmd.Redirs {
			if !redir.Dynamic && looksLikePath(redir.Target) {
				candidates = append(candidates, redir.Target)
			}
		}
		for _, p := range candidates {
			candidate := expandUser(p)
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(wd, candidate)
			}
			if IsProtectedPath(candidate) {
				return fmt.Sprintf("%q is a protected control path", p)
			}
		}
	}
	return ""
}

// globReachesProtectedPath says whether a path argument holding shell glob
// metacharacters would open a protected path once the shell expands it. The
// gate sees the pattern, the shell picks the files, so the gate checks every
// file the pattern can name. A pattern that matches nothing is left alone;
// the command will simply say it found nothing. POSIX shells negate a
// character class with [!x] while Go's glob only knows [^x], so a [! pattern
// is checked a second time with Go's negation spelling — verified on the box
// that dash expands what Go's glob does not see.
func globReachesProtectedPath(ctx context.Context, candidate string) bool {
	if !strings.ContainsAny(candidate, "*?[") {
		return false
	}
	expanded := expandUser(candidate)
	if !filepath.IsAbs(expanded) {
		wd, err := WorkingDir(ctx)
		if err != nil {
			return false
		}
		expanded = filepath.Join(wd, expanded)
	}
	patterns := []string{expanded}
	if strings.Contains(expanded, "[!") {
		patterns = append(patterns, strings.ReplaceAll(expanded, "[!", "[^"))
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			if IsProtectedPath(m) {
				return true
			}
		}
	}
	return false
}

// safeModeUnauditableReadWhy refuses the read forms whose reach the safe-mode
// gate cannot audit: a recursive search walks wherever the tree goes, and
// ripgrep searches folders by design, so neither can be checked against the
// protected paths file by file. Reads of named files stay allowed. On a Mac
// work mode runs the same searches under the sandbox instead. GNU grep spells
// recursion four ways (also --rec… and --directories=recurse, verified on the
// box) and git show/blame and a patch-mode git log print file content from a
// repository the gate cannot see into, so all of those are refused too.
func safeModeUnauditableReadWhy(verb string, args []parsedWord) string {
	switch verb {
	case "grep":
		for _, a := range args[1:] {
			w := a.Value
			if strings.HasPrefix(w, "--rec") ||
				strings.HasPrefix(w, "--directories") ||
				(w == "-d" || (strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.ContainsRune(w, 'd'))) {
				return `"grep with recursive directory search" is refused in safe mode: it walks into protected folders (-r, -R, -d recurse, --rec*, --directories=* are all recursive); search named files, or run in work mode`
			}
			if w == "--recursive" {
				return `"grep --recursive" is refused in safe mode: it walks into protected folders; search named files, or run in work mode`
			}
			if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.ContainsAny(w, "rR") {
				return `"grep -r/-R" is refused in safe mode: it walks into protected folders; search named files, or run in work mode`
			}
		}
	case "rg":
		return `"rg" is refused in safe mode: it searches folders recursively; use grep on named files, or run in work mode`
	case "diff":
		for _, a := range args[1:] {
			if a.Value == "-r" || a.Value == "--recursive" {
				return `"diff -r" is refused in safe mode: it reads whole trees; diff named files`
			}
		}
	case "git":
		subcmd, subIdx, _ := resolveSubcommand(verb, args)
		switch subcmd {
		case "show", "blame":
			return fmt.Sprintf("'git %s' is refused in safe mode: it prints file content from history or the worktree, which the gate cannot audit against protected paths", subcmd)
		case "log", "shortlog":
			for _, a := range args[subIdx+1:] {
				w := a.Value
				if strings.HasPrefix(w, "--patch") || w == "--cc" ||
					(strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") &&
						strings.ContainsAny(w, "puWL")) {
					return "'git log in patch mode' is refused in safe mode: it prints file content from history, which the gate cannot audit against protected paths"
				}
			}
		}
	}
	return ""
}

// running holds every command a door started, so closing the door ends them.
var running = struct {
	sync.Mutex
	m map[*exec.Cmd]bool
}{m: map[*exec.Cmd]bool{}}

func trackRunning(cmd *exec.Cmd, on bool) {
	running.Lock()
	defer running.Unlock()
	if on {
		running.m[cmd] = true
	} else {
		delete(running.m, cmd)
	}
}

// StopRunning ends every command still running. Each has its own session, so
// it would otherwise outlive the server that started it.
func StopRunning() {
	running.Lock()
	defer running.Unlock()
	for cmd := range running.m {
		killJobProcess(cmd)
	}
}
