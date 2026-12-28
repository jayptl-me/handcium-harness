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
// folder macOS starts programs from at login, this program itself, and the
// ssh client config, because the box tool's ssh reads that file and a planted
// ProxyCommand or LocalCommand would run on this machine (round 3, 28 Dec).
func writeProtectedPaths() []string {
	out := []string{canonicalPath(filepath.Join(homeDir(), "Library", "LaunchAgents"))}
	if exe, err := os.Executable(); err == nil {
		out = append(out, canonicalPath(exe))
	}
	out = append(out, canonicalPath(filepath.Join(homeDir(), ".ssh", "config")))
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
			// The shell parses bracket classes differently than Go: dash
			// reads []x] as the class {']','x'} where Go sees a syntax
			// error, and reads an unbalanced [ as a literal character. The
			// gate cannot say what the shell will open, so a pattern it
			// cannot check is refused.
			return true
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
// grep's directory action is read by value: -d read and --directories=read
// (and -d skip) do not descend, so they stay allowed; every other action
// descends or makes grep fail, so they are refused.
func safeModeUnauditableReadWhy(verb string, args []parsedWord) string {
	const grepRecWhy = `"grep with recursive directory search" is refused in safe mode: it walks into protected folders (-r, -R, -d recurse, --rec*, --directories=* are all recursive); search named files, or run in work mode`
	switch verb {
	case "grep":
		action := ""
		words := args[1:]
		for i, a := range words {
			w := a.Value
			if strings.HasPrefix(w, "--rec") {
				return grepRecWhy
			}
			if w == "--directories" || strings.HasPrefix(w, "--directories=") {
				if eq := strings.IndexByte(w, '='); eq >= 0 {
					action = w[eq+1:]
				} else if i+1 < len(words) {
					action = words[i+1].Value
				}
				continue
			}
			if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") {
				if strings.ContainsAny(w, "rR") {
					return `"grep -r/-R" is refused in safe mode: it walks into protected folders; search named files, or run in work mode`
				}
				if idx := strings.IndexByte(w, 'd'); idx >= 0 {
					if idx+1 < len(w) {
						action = w[idx+1:]
					} else if i+1 < len(words) {
						action = words[i+1].Value
					}
				}
			}
		}
		switch strings.ToLower(action) {
		case "", "read", "skip":
		default:
			return grepRecWhy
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
		case "show":
			// git show is allowed when every argument confines it to names,
			// counts or the commit message (--stat, --name-only, -s, ...);
			// bare show and any patch flag print file content.
			if why := gitShowPatchModeWhy(args, subIdx); why != "" {
				return fmt.Sprintf("'git show %s' is refused in safe mode: it prints file content from history, which the gate cannot audit against protected paths (--stat, --name-only, --name-status or -s keep it to names and counts)", why)
			}
		case "blame":
			return "'git blame' is refused in safe mode: it prints file content from history or the worktree, which the gate cannot audit against protected paths"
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

// gitShowPatchModeWhy names the argument that makes a git show print file
// content, or "" when the show is confined to names, counts and messages:
// some diff-suppressing flag is present and no patch flag is.
func gitShowPatchModeWhy(args []parsedWord, subIdx int) string {
	if subIdx < 0 {
		return "(bare show prints the patch)"
	}
	patch := ""
	suppressed := false
	for _, a := range args[subIdx+1:] {
		w := a.Value
		if !strings.HasPrefix(w, "-") || w == "-" {
			continue
		}
		switch {
		case w == "-p" || w == "-u" || w == "-m" || w == "-c" || w == "-W" || w == "--cc" ||
			strings.HasPrefix(w, "--patch") || strings.HasPrefix(w, "-U") ||
			strings.HasPrefix(w, "--unified"):
			patch = w
		case w == "-s" || w == "--no-patch" || w == "--stat" || w == "--shortstat" ||
			w == "--numstat" || w == "--raw" || w == "--name-only" || w == "--name-status" ||
			w == "--dirstat" || w == "--summary":
			suppressed = true
		}
	}
	if patch != "" {
		return patch
	}
	if !suppressed {
		return "(bare show prints the patch)"
	}
	return ""
}

// ---- the operating-system barrier --------------------------------------------

// gitWorkdirFromArgs is the folder a git command runs in: the -C value when
// given, else the session folder.
func gitWorkdirFromArgs(ctx context.Context, args []parsedWord, subIdx int) string {
	wd, _ := WorkingDir(ctx)
	for i := 1; i < subIdx && i < len(args); i++ {
		w := args[i].Value
		abs := func(p string) string {
			p = expandUser(p)
			if !filepath.IsAbs(p) {
				p = filepath.Join(wd, p)
			}
			return p
		}
		if w == "-C" && i+1 < len(args) {
			return abs(args[i+1].Value)
		}
		if strings.HasPrefix(w, "-C") && len(w) > 2 {
			return abs(w[2:])
		}
	}
	return wd
}

// bwrapPath is the bubblewrap binary when it is installed AND can start its
// user namespace, else "". Linux has no sandbox-exec; bubblewrap is the OS
// barrier for safe and work mode there. Ubuntu 24.04 ships the binary while
// blocking unprivileged user namespaces for it, so a presence check would
// wrap every command in a barrier that fails at start: safe mode's refusal
// would become a run error and work mode would break ordinary reads (red
// team, mini-arm, 28 Dec). HANDCIUM_BWRAP=none forces the no-barrier shape
// (tests, and an operator who wants the refusal instead); the door never
// passes HANDCIUM_* variables to the commands it runs, so a command cannot
// set it.
func bwrapPath() string {
	if runtimeGOOS != "linux" {
		return ""
	}
	p := strings.TrimSpace(os.Getenv("HANDCIUM_BWRAP"))
	switch {
	case p == "none":
		return ""
	case p == "":
		var err error
		if p, err = exec.LookPath("bwrap"); err != nil {
			return ""
		}
	}
	if !bwrapUsable(p) {
		return ""
	}
	return p
}

// bwrapUsable probes one bubblewrap binary once and remembers the answer for
// that path: it must actually start a namespace (--ro-bind / / /bin/true).
// A binary that merely exists is not a barrier. Keyed by path so tests that
// change HANDCIUM_BWRAP re-probe.
var bwrapProbe struct {
	sync.Mutex
	path string
	ok   bool
	done bool
}

func bwrapUsable(p string) bool {
	bwrapProbe.Lock()
	defer bwrapProbe.Unlock()
	if bwrapProbe.done && bwrapProbe.path == p {
		return bwrapProbe.ok
	}
	ok := exec.Command(p, "--ro-bind", "/", "/", "/bin/true").Run() == nil
	bwrapProbe.path, bwrapProbe.ok, bwrapProbe.done = p, ok, true
	return ok
}

// linuxBarrierPrefix builds the bubblewrap argv prefix that hides the
// protected paths from the command and from everything it starts: an empty
// tmpfs over each protected folder and /dev/null bound over each protected
// file — the Linux shape of the Mac profile's deny file-read* file-write*
// subpath. The rest of the tree, /dev and /proc stay as they are, so ordinary
// commands and ssh keep working. A child (ssh's ProxyCommand, a LocalCommand)
// inherits the hiding, which is the point: the gate checks words, the barrier
// binds paths.
func linuxBarrierPrefix() []string {
	// /dev comes from --dev, not --dev-bind: a device node bound from the
	// host is owned by a user the new namespace cannot map, and opening it
	// read-write (git opens /dev/null that way) is denied. A fresh --dev
	// tmpfs owns its nodes properly. /dev first would be covered by the root
	// bind, so the root bind comes first and /dev, /proc overlay it.
	args := []string{
		bwrapPath(), "--die-with-parent",
		"--bind", "/", "/",
		"--proc", "/proc",
		"--dev", "/dev",
	}
	prot := protectedPaths()
	for i, p := range prot {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		// A path inside an already-hidden path needs no mount of its own,
		// and binding one would fail: the mount point does not exist in the
		// new namespace once the parent folder is hidden.
		covered := false
		for j, q := range prot {
			if i != j && q != p && isWithin(q, p) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if st.IsDir() {
			args = append(args, "--tmpfs", p)
		} else {
			args = append(args, "--ro-bind", "/dev/null", p)
		}
	}
	return args
}

// BarrierRefusal is why safe mode refuses to run a command on this system, or
// "" when an OS barrier is available (or the mode does not need one). The
// gate checks the words of a command; without the barrier nothing checks what
// the running process actually opens, and safe mode does not run blind.
func BarrierRefusal() string {
	if Mode != "safe" && Mode != "work" {
		return ""
	}
	if runtimeGOOS == "darwin" {
		if st, err := os.Stat(sandboxExecPath); err != nil || st.IsDir() {
			return "sandbox-exec is missing; safe and work modes refuse to run commands without the macOS sandbox"
		}
		return ""
	}
	if runtimeGOOS == "linux" {
		if bwrapPath() != "" {
			return ""
		}
		if Mode == "safe" {
			return "no OS barrier is available on this system (bubblewrap is not installed and landlock is not wired), so safe mode refuses to run commands; install bubblewrap, or run with a person present"
		}
	}
	return ""
}

// gitChangedProtectedWhy says why a git diff in this working folder would
// print a protected file's changes, or "" when nothing protected changed.
// Tracked changes only: git diff never prints untracked files. Porcelain
// names paths relative to the repository root, so the root is resolved
// first; the check runs before any diff is printed, in every mode.
func gitChangedProtectedWhy(ctx context.Context, workdir string) string {
	root, err := realPath(workdir)
	if err != nil {
		return ""
	}
	top := RunOnce(ctx, "git", 20, false, gitSafeArgs("-C", root, "rev-parse", "--show-toplevel"))
	if ok, _ := top["ok"].(bool); ok {
		if line := strings.TrimSpace(fmt.Sprint(top["output"])); line != "" {
			if r, err := realPath(line); err == nil {
				root = r
			}
		}
	}
	status := RunOnce(ctx, "git", 20, false,
		gitSafeArgs("-C", root, "status", "--porcelain", "--untracked-files=all"))
	if ok, _ := status["ok"].(bool); !ok {
		return ""
	}
	for _, line := range strings.Split(fmt.Sprint(status["output"]), "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 || strings.HasPrefix(line, "??") {
			continue
		}
		name := strings.TrimSpace(line[3:])
		if idx := strings.Index(name, " -> "); idx >= 0 {
			name = name[idx+4:]
		}
		name = strings.Trim(name, `"`)
		if name == "" {
			continue
		}
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if IsProtectedPath(p) {
			return "the working tree has changes to a protected file"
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
