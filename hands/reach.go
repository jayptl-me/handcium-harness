package hands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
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

func protectedPaths() []string {
	h := homeDir()
	raw := []string{
		filepath.Join(h, ".local", "state", "handcium-hands"),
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
	target := strings.ToLower(canonicalPath(path))
	if target == "" {
		return false
	}
	for _, p := range protectedPaths() {
		base := strings.ToLower(p)
		if target == base || isWithin(base, target) {
			return true
		}
	}
	return false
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
	session := ctxSession(ctx)
	if session == "" {
		return time.Time{}
	}
	g, ok := readAllowTable(AllowPath())[session]
	if !ok {
		return time.Time{}
	}
	now := float64(time.Now().UnixMicro()) / 1e6
	if g.Expires <= now || strings.TrimSpace(g.CWD) == "" {
		return time.Time{}
	}
	named, err := realPath(g.CWD)
	if err != nil {
		return time.Time{}
	}
	root, err := WorkingDir(ctx)
	if err != nil {
		return time.Time{}
	}
	root, err = realPath(root)
	if err != nil || named != root {
		return time.Time{}
	}
	exp := g.Expires
	if capExp := now + MaxGrantDuration.Seconds(); exp > capExp {
		exp = capExp
	}
	return time.UnixMilli(int64(exp * 1000))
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
// default, deny reading and writing every protected path, and deny writing
// the user's LaunchAgents folder.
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
	launchAgents := canonicalPath(filepath.Join(homeDir(), "Library", "LaunchAgents"))
	b.WriteString("(deny file-write*\n")
	fmt.Fprintf(&b, "  (subpath %s)\n", sandboxQuote(launchAgents))
	fmt.Fprintf(&b, "  (literal %s)\n", sandboxQuote(launchAgents))
	b.WriteString(")\n")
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
