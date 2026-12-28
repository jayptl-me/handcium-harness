// Package hands is files, shell and read-only git, spoken as tools.
//
// Port of dia-agent/hands.py. Two numbers decide the shape, both from the
// tunnel docs: a request must finish within 120 seconds and within 10 MiB,
// so every result caps its output and run_command never waits longer than
// 100 seconds: a longer command becomes a job collected with job_output.
// The working directory comes from state.json, which the ACP agent rewrites
// on every turn; it is read on every call because the MCP process outlives
// any one turn. In-process callers (loop) scope the directory per context
// instead of per thread: see WithContext.
package hands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/envcompat"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"mvdan.cc/sh/v3/syntax"
)

const (
	ServerName    = "handcium-hands"
	ServerVersion = "0.1.0"

	// MaxText caps one tool result's text, far below the tunnel's 10 MiB.
	MaxText = 30_000
	// CommandCapS is the tunnel budget minus room to serialise and answer.
	CommandCapS    = 100.0
	PhoneMaxPerRun = 6
	RelatedMax     = 8
)

var phoneSent atomic.Int64

// Mode is HANDCIUM_HANDS_MODE: safe (read-only
// verbs), trusted, work (ordinary commands, sandboxed on macOS), or dangerous.
var Mode = envMode()

func envMode() string {
	m := strings.ToLower(strings.TrimSpace(envcompat.Get("HANDS_MODE")))
	if m == "" {
		return "safe"
	}
	return m
}

// StatePath is where the agent records the working directory. The agent and
// this server must agree: set HANDCIUM_STATE_PATH in both processes.
func StatePath() string {
	if p := os.Getenv("HANDCIUM_STATE_PATH"); p != "" {
		return p
	}
	return "state.json"
}

func stateDir() string {
	if d := filepath.Dir(StatePath()); d != "" {
		return d
	}
	return "."
}

func requestsDir() string {
	if d := os.Getenv("HANDCIUM_REQUESTS_DIR"); d != "" {
		return d
	}
	return filepath.Join(stateDir(), "requests")
}

func stepsDir() string {
	if d := os.Getenv("HANDCIUM_STEPS_DIR"); d != "" {
		return d
	}
	return filepath.Join(stateDir(), "steps")
}

func relatedPath() string {
	if p := os.Getenv("HANDCIUM_RELATED_PATH"); p != "" {
		return p
	}
	return filepath.Join(stateDir(), "related.json")
}

// AllowPath is the grant file: a fresh grant left here lets a web
// door write or run until it expires.
func AllowPath() string {
	if p := os.Getenv("HANDCIUM_ALLOW_PATH"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "handcium-hands", "allow.json")
}

func logLine(msg string) {
	fmt.Fprintf(os.Stderr, "[%s] %s\n", ServerName, msg)
}

// ---- where we are -----------------------------------------------------------

type ctxKey struct{}

type ownerKey struct{}

// withOwner records the authenticated OAuth login that owns this call. Only the
// HTTP auth layer sets it from the stored login; a header or tool argument can
// never choose an owner. It uses its own context key so WithContext in the MCP
// server wrapper does not replace it.
func withOwner(ctx context.Context, owner string) context.Context {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return ctx
	}
	return context.WithValue(ctx, ownerKey{}, owner)
}

func ownerFrom(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(ownerKey{}).(string); ok {
			return v
		}
	}
	return ""
}

// SessionCtx carries one thread's folder and id, replacing Python's
// threading.local: prompts run on their own goroutines, so a process-wide
// value would let one thread's write land in another thread's project.
type SessionCtx struct {
	CWD       string
	SessionID string
}

// WithContext scopes every hand called with ctx to one folder.
func WithContext(ctx context.Context, cwd, sessionID string) context.Context {
	real := ""
	if cwd != "" {
		if r, err := realPath(cwd); err == nil {
			if st, err := os.Stat(r); err == nil && st.IsDir() {
				real = r
			}
		}
	}
	return context.WithValue(ctx, ctxKey{}, SessionCtx{CWD: real, SessionID: sessionID})
}

func sessionFrom(ctx context.Context) SessionCtx {
	if ctx != nil {
		if v, ok := ctx.Value(ctxKey{}).(SessionCtx); ok {
			return v
		}
	}
	return SessionCtx{}
}

// Process-wide fallback for callers with no context (the MCP server wraps
// these per call). Not goroutine-scoped: prefer WithContext.
var (
	fallbackCWD     atomic.Value // string
	fallbackSession atomic.Value // string
)

// SetWorkingDir scopes this process's hands to one folder ("" clears).
func SetWorkingDir(path string) {
	real := ""
	if path != "" {
		if r, err := realPath(path); err == nil {
			if st, err := os.Stat(r); err == nil && st.IsDir() {
				real = r
			}
		}
	}
	fallbackCWD.Store(real)
}

// SetSession says which thread this process serves.
func SetSession(id string) { fallbackSession.Store(id) }

func baseSession(ctx context.Context) string {
	if id := sessionFrom(ctx).SessionID; id != "" {
		return id
	}
	if v := fallbackSession.Load(); v != nil {
		return v.(string)
	}
	return ""
}

func sessionForOwner(session, owner string) string {
	if owner == "" {
		return session
	}
	if session == "" {
		return owner
	}
	return session + ":" + owner
}

func ctxSession(ctx context.Context) string {
	return sessionForOwner(baseSession(ctx), ownerFrom(ctx))
}

// allowSessionIDs are the grant-table keys that apply to ctx: the caller's own
// owner-scoped session first, then the door's base session written by
// `web on` for the whole door. Another owner's session is never listed.
func allowSessionIDs(ctx context.Context) []string {
	base := baseSession(ctx)
	owner := ownerFrom(ctx)
	if owner == "" {
		if base == "" {
			return nil
		}
		return []string{base}
	}
	own := sessionForOwner(base, owner)
	if base == "" || base == own {
		return []string{own}
	}
	return []string{own, base}
}

// WorkingDir is this thread's bound folder, or an explicit error if no
// directory is bound to the context or process.
func WorkingDir(ctx context.Context) (string, error) {
	if cwd := sessionFrom(ctx).CWD; cwd != "" {
		return cwd, nil
	}
	if v := fallbackCWD.Load(); v != nil && v.(string) != "" {
		return v.(string), nil
	}
	return "", fmt.Errorf("no working directory bound for this session: pass --session and --cwd (or set HANDCIUM_SESSION_ID and HANDCIUM_CWD)")
}

// realPath is os.path.realpath: symlinks resolved for the existing prefix
// and even for a dangling final symlink, lexical for the rest (the target may
// not exist yet).
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return realPathDepth(filepath.Clean(abs), 0)
}

func realPathDepth(abs string, depth int) (string, error) {
	if depth > 255 {
		return abs, nil
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	dir, rest := filepath.Split(abs)
	if dir == "" || filepath.Clean(dir) == abs {
		return abs, nil
	}
	resolvedDir, err := realPathDepth(filepath.Clean(dir), depth+1)
	if err != nil {
		return abs, nil
	}
	candidate := filepath.Join(resolvedDir, rest)
	if fi, err := os.Lstat(candidate); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(candidate)
		if err != nil {
			return candidate, nil
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(resolvedDir, target)
		}
		if resolved, err := realPathDepth(filepath.Clean(target), depth+1); err == nil {
			return resolved, nil
		}
		return filepath.Clean(target), nil
	}
	return candidate, nil
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// OutsideFolder is a path outside the session folder: the caller's fault,
// never a setup fault.
type OutsideFolder struct{ Msg string }

func (e *OutsideFolder) Error() string { return e.Msg }

// isWithin reports whether child is equal to or inside parent. Both paths
// must be cleaned absolute paths.
func isWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Resolve is a writable path inside one of the allowed roots, or a loud
// refusal. Protected control paths are refused everywhere.
func Resolve(ctx context.Context, path string) (string, error) {
	root, err := WorkingDir(ctx)
	if err != nil {
		return "", err
	}
	root, _ = realPath(root)
	roots := AllowedRoots(ctx)
	if path == "" {
		if IsProtectedPath(root) {
			return "", &ProtectedPathError{Path: root}
		}
		if !inAllowedRoot(roots, root) {
			return "", &OutsideFolder{Msg: fmt.Sprintf("%q is outside the allowed folders %s", path, strings.Join(roots, ", "))}
		}
		return root, nil
	}
	path = expandUser(path)
	candidate := path
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	real, err := realPath(candidate)
	if err != nil {
		return "", err
	}
	if IsProtectedPath(real) {
		return "", &ProtectedPathError{Path: real}
	}
	if inAllowedRoot(roots, real) {
		return real, nil
	}
	return "", &OutsideFolder{Msg: fmt.Sprintf("%q is outside the allowed folders %s", path, strings.Join(roots, ", "))}
}

// ---- related folders: context from outside, read-only -----------------------

type relatedRow struct {
	CWD     string   `json:"cwd"`
	Folders []string `json:"folders"`
	At      float64  `json:"at"`
}

func relatedTable() map[string]relatedRow {
	data, err := os.ReadFile(relatedPath())
	if err != nil {
		return map[string]relatedRow{}
	}
	var t map[string]relatedRow
	if json.Unmarshal(data, &t) != nil || t == nil {
		return map[string]relatedRow{}
	}
	return t
}

func relatedRowFor(ctx context.Context) *relatedRow {
	session := ctxSession(ctx)
	if session == "" {
		return nil
	}
	root, err := WorkingDir(ctx)
	if err != nil {
		return nil
	}
	root, _ = realPath(root)
	row, ok := relatedTable()[session]
	if !ok {
		return nil
	}
	if r, err := realPath(row.CWD); err != nil || r != root {
		return nil
	}
	return &row
}

func saveRelated(session, cwd string, folders []string) error {
	if session == "" {
		return nil
	}
	t := relatedTable()
	t[session] = relatedRow{CWD: cwd, Folders: folders, At: float64(time.Now().UnixMicro()) / 1e6}
	target := relatedPath()
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(target, data, 0o644)
}

// RelatedFolders is the extra roots this thread may read.
func RelatedFolders(ctx context.Context) []string {
	row := relatedRowFor(ctx)
	if row == nil {
		return nil
	}
	out := []string{}
	for _, f := range row.Folders {
		if st, err := os.Stat(f); err == nil && st.IsDir() {
			out = append(out, f)
		}
	}
	return out
}

// ResolveRead is a path this thread may read: inside an allowed root, or
// inside a related folder. Protected control paths are refused.
func ResolveRead(ctx context.Context, path string) (string, error) {
	root, err := WorkingDir(ctx)
	if err != nil {
		return "", err
	}
	root, _ = realPath(root)
	roots := AllowedRoots(ctx)
	if path == "" {
		if IsProtectedPath(root) {
			return "", &ProtectedPathError{Path: root}
		}
		if !inAllowedRoot(roots, root) {
			return "", &OutsideFolder{Msg: fmt.Sprintf("%q is outside the allowed folders and every related folder", path)}
		}
		return root, nil
	}
	p := expandUser(path)
	candidate := p
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	real, err := realPath(candidate)
	if err != nil {
		return "", err
	}
	if IsProtectedPath(real) {
		return "", &ProtectedPathError{Path: real}
	}
	if inAllowedRoot(roots, real) {
		return real, nil
	}
	for _, folder := range RelatedFolders(ctx) {
		if isWithin(folder, real) {
			return real, nil
		}
	}
	return "", &OutsideFolder{Msg: fmt.Sprintf("%q is outside the allowed folders and every related folder", p)}
}

// AddRelatedFolder lets this thread read one folder outside its project.
// Never writable, never a parent of the project.
func AddRelatedFolder(ctx context.Context, path, why string) map[string]any {
	raw := strings.TrimSpace(path)
	fail := func(msg string) map[string]any { return map[string]any{"ok": false, "error": msg} }
	session := ctxSession(ctx)
	if session == "" {
		return fail("no session bound for this context")
	}
	if raw == "" {
		return fail("name the folder to add in `path`")
	}
	full, err := realPath(expandUser(raw))
	if err != nil {
		return fail(fmt.Sprintf("not a folder: %s", raw))
	}
	if st, err := os.Stat(full); err != nil || !st.IsDir() {
		return fail(fmt.Sprintf("not a folder: %s", raw))
	}
	if IsProtectedPath(full) {
		return fail(fmt.Sprintf("%q is a protected control path", full))
	}
	root, err := WorkingDir(ctx)
	if err != nil {
		return fail(err.Error())
	}
	root, _ = realPath(root)
	switch {
	case full == root:
		return fail("that is the project folder itself, which is already readable; related folders are the places that are not")
	case isWithin(root, full):
		return fail(fmt.Sprintf("%s is inside the project folder, so it is already readable and needs no entry", raw))
	case isWithin(full, root):
		return fail(fmt.Sprintf("%s contains the project folder, so adding it would make everything under it readable. Name the folder you actually need", raw))
	}
	folders := RelatedFolders(ctx)
	for _, f := range folders {
		if f == full {
			return map[string]any{"ok": true, "path": full, "already": true, "folders": folders}
		}
	}
	if len(folders) >= RelatedMax {
		return fail(fmt.Sprintf("already %d related folders; drop one before adding another", RelatedMax))
	}
	folders = append(folders, full)
	if err := saveRelated(session, root, folders); err != nil {
		return fail(fmt.Sprintf("could not save related folders: %v", err))
	}
	logLine(fmt.Sprintf("related: added folders=%d", len(folders)))
	return map[string]any{"ok": true, "path": full, "why": sysutil.TruncateRunes(why, 200), "folders": folders, "read_only": true}
}

// DropRelatedFolder removes one related folder from this thread.
func DropRelatedFolder(ctx context.Context, path string) map[string]any {
	session := ctxSession(ctx)
	if session == "" {
		return map[string]any{"ok": false, "error": "no session bound for this context"}
	}
	raw := strings.TrimSpace(path)
	if raw == "" {
		return map[string]any{"ok": false, "error": "name the folder to drop in `path`"}
	}
	full, err := realPath(expandUser(raw))
	if err != nil {
		full = expandUser(raw)
	}
	folders := RelatedFolders(ctx)
	found := false
	kept := []string{}
	for _, f := range folders {
		if f == full {
			found = true
			continue
		}
		kept = append(kept, f)
	}
	if !found {
		return map[string]any{"ok": false, "error": fmt.Sprintf("%s is not one of this thread's related folders", raw), "folders": folders}
	}
	root, err := WorkingDir(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	root, _ = realPath(root)
	if err := saveRelated(ctxSession(ctx), root, kept); err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("could not save related folders: %v", err)}
	}
	logLine(fmt.Sprintf("related: dropped folders=%d", len(kept)))
	return map[string]any{"ok": true, "path": full, "folders": kept}
}

// Related lists what this thread may read outside its project.
func Related(ctx context.Context) map[string]any {
	root, err := WorkingDir(ctx)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	root, _ = realPath(root)
	return map[string]any{"ok": true, "project": root, "folders": RelatedFolders(ctx), "read_only": true, "max": RelatedMax}
}

type allowGrant struct {
	CWD     string   `json:"cwd"`
	Expires float64  `json:"expires"`
	Allow   []string `json:"allow"`
}

func readAllowTable(path string) map[string]allowGrant {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return map[string]allowGrant{}
	}
	defer root.Close()
	data, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return map[string]allowGrant{}
	}
	var table map[string]allowGrant
	if json.Unmarshal(data, &table) != nil || table == nil {
		return map[string]allowGrant{}
	}
	return table
}

// AllowGrants is what a fresh tunnel grant unlocks for the bound session and
// working directory, or nothing. Fails closed: empty session, missing,
// unreadable, expired, or other-folder grants grant nil.
func AllowGrants(ctx context.Context) map[string]bool {
	sessions := allowSessionIDs(ctx)
	if len(sessions) == 0 {
		return nil
	}
	table := readAllowTable(AllowPath())
	for _, session := range sessions {
		g, ok := table[session]
		if !ok {
			continue
		}
		if g.Expires < float64(time.Now().UnixMicro())/1e6 {
			continue
		}
		if strings.TrimSpace(g.CWD) == "" {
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
		out := map[string]bool{}
		for _, a := range g.Allow {
			out[a] = true
		}
		return out
	}
	return nil
}

// ---- which folder needs no click --------------------------------------------

// BuildFolders are the suffixes configured for builds: inside
// one, a write or a local command needs no click; everything else does.
var BuildFolders = []string{"Projects/Games/zombie-city"}

func buildRoots(ctx context.Context) []string {
	base, err := WorkingDir(ctx)
	if err != nil {
		return nil
	}
	base, _ = realPath(base)
	roots := []string{}
	for _, rel := range BuildFolders {
		roots = append(roots, filepath.Join(base, rel))
		if strings.HasSuffix(base, string(filepath.Separator)+rel) {
			roots = append(roots, base)
		}
	}
	return roots
}

// InBuildFolder is true when the path is inside a named build folder.
func InBuildFolder(ctx context.Context, path string) bool {
	full, err := Resolve(ctx, path)
	if err != nil {
		return false
	}
	for _, root := range buildRoots(ctx) {
		if isWithin(root, full) {
			return true
		}
	}
	return false
}

func argEscapesBuildFolder(val string) bool {
	if strings.HasPrefix(val, "/") || strings.HasPrefix(val, "~") || strings.Contains(val, "..") {
		return true
	}
	if strings.HasPrefix(val, "-") {
		if _, rhs, ok := strings.Cut(val, "="); ok {
			if strings.HasPrefix(rhs, "/") || strings.HasPrefix(rhs, "~") || strings.Contains(rhs, "..") {
				return true
			}
		}
		if len(val) > 2 && val[1] != '-' {
			rest := val[2:]
			if strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "~") || strings.Contains(rest, "..") {
				return true
			}
		}
	}
	return false
}

func commandStaysHere(ctx context.Context, command string) bool {
	wd, err := WorkingDir(ctx)
	if err != nil || !InBuildFolder(ctx, wd) {
		return false
	}
	cmds, why := parseShellCommands(command)
	if why != "" || len(cmds) == 0 {
		return false
	}
	for _, cmd := range cmds {
		if len(cmd.Redirs) > 0 || len(cmd.Args) == 0 {
			return false
		}
		for _, a := range cmd.Assigns {
			if a.Dynamic || isDangerousEnv(a.Name) {
				return false
			}
		}
		for _, w := range cmd.Args {
			if w.Dynamic {
				return false
			}
		}
		rawVerb := cmd.Args[0].Value
		verb := filepath.Base(rawVerb)
		if verb == "cd" || verb == "pushd" || verb == "popd" {
			return false
		}
		if strings.HasPrefix(rawVerb, "/") || strings.HasPrefix(rawVerb, "~") || strings.Contains(rawVerb, "..") {
			return false
		}
		for _, w := range cmd.Args[1:] {
			if argEscapesBuildFolder(w.Value) {
				return false
			}
		}
	}
	return true
}

// AutoOK is whether this call needs no click: a write inside a build
// folder, or a run_command that cannot name a path outside it. A box
// command always asks; a write anywhere else always asks.
func AutoOK(ctx context.Context, name, kind string, args map[string]any) bool {
	if name == "add_related_folder" {
		return false
	}
	if kind == "edit" && (name == "write_file" || name == "edit_file") {
		p, _ := args["path"].(string)
		return p != "" && InBuildFolder(ctx, p)
	}
	if kind == "execute" && name == "run_command" {
		c, _ := args["command"].(string)
		return c != "" && commandStaysHere(ctx, c)
	}
	return false
}

// Clip caps text at MaxText with a cut note, exactly as Python's clip.
func Clip(text string) string {
	r := []rune(text)
	if len(r) <= MaxText {
		return text
	}
	return string(r[:MaxText]) + fmt.Sprintf("\n\n[cut at %d characters of %d]", MaxText, len(r))
}

var secretName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSW|PASSPHRASE|CREDENTIAL|AUTH|COOKIE|SESSION|BEARER)`)

var keepNames = map[string]bool{
	"PATH": true, "HOME": true, "LANG": true, "TERM": true, "TMPDIR": true,
	"SHELL": true, "USER": true, "LOGNAME": true, "PWD": true, "SHLVL": true,
	"TZ": true, "HOSTNAME": true, "MallocNanoZone": true, "XPC_FLAGS": true,
	"XPC_SERVICE_NAME": true,
}

// ChildEnv is the environment a command runs in: harmless names kept, live
// credentials dropped, and this product's own variables dropped under either
// prefix, HANDCIUM_* today and the legacy DIA_*, so a child never inherits
// them by accident. A child that genuinely needs one gets it from its own
// explicit env, which mcpclient layers on top.
func ChildEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case keepNames[name] || strings.HasPrefix(name, "LC_") || strings.HasPrefix(name, "XDG_"):
			env = append(env, kv)
		case secretName.MatchString(name) ||
			strings.HasPrefix(name, envcompat.Prefix) ||
			strings.HasPrefix(name, envcompat.LegacyPrefix):
			continue
		default:
			env = append(env, kv)
		}
	}
	return env
}

// ---- POSIX shell AST parsing ------------------------------------------------

type parsedAssign struct {
	Name    string
	Value   string
	Dynamic bool
	Reason  string
}

type parsedWord struct {
	Value   string
	Dynamic bool
	Reason  string
}

type parsedRedir struct {
	Op      string
	Target  string
	Dynamic bool
	Reason  string
}

type parsedCmd struct {
	Assigns []parsedAssign
	Args    []parsedWord
	Redirs  []parsedRedir
}

func unescapeUnquotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i++
				continue
			}
			i++
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeDblQuotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			nxt := s[i+1]
			if nxt == '\n' {
				i++
				continue
			}
			if nxt == '"' || nxt == '\\' || nxt == '$' || nxt == '`' {
				i++
				b.WriteByte(nxt)
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// evalWord evaluates a syntax.Word into an unquoted static string, or flags
// variable expansion (Dynamic=true). Command/process/arithmetic substitutions
// return a hard error string so every gate fails closed.
func evalWord(w *syntax.Word) (parsedWord, string) {
	if w == nil {
		return parsedWord{}, ""
	}
	var b strings.Builder
	hasParamExp := false
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(unescapeUnquotedLit(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				return parsedWord{}, "ANSI-C quoting is not allowed"
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return parsedWord{}, "localized quoting is not allowed"
			}
			for _, dp := range p.Parts {
				switch d := dp.(type) {
				case *syntax.Lit:
					b.WriteString(unescapeDblQuotedLit(d.Value))
				case *syntax.ParamExp:
					hasParamExp = true
				case *syntax.CmdSubst:
					return parsedWord{}, "command substitution is not allowed"
				case *syntax.ArithmExp:
					return parsedWord{}, "arithmetic expansion is not allowed"
				default:
					return parsedWord{}, "unsupported shell expansion is not allowed"
				}
			}
		case *syntax.ParamExp:
			hasParamExp = true
		case *syntax.CmdSubst:
			return parsedWord{}, "command substitution is not allowed"
		case *syntax.ArithmExp:
			return parsedWord{}, "arithmetic expansion is not allowed"
		case *syntax.ProcSubst:
			return parsedWord{}, "process substitution is not allowed"
		default:
			return parsedWord{}, "unsupported shell expansion is not allowed"
		}
	}
	if hasParamExp {
		return parsedWord{Dynamic: true, Reason: "variable expansion"}, ""
	}
	return parsedWord{Value: b.String()}, ""
}

func extractRedirs(redirs []*syntax.Redirect) ([]parsedRedir, string) {
	if len(redirs) == 0 {
		return nil, ""
	}
	out := make([]parsedRedir, 0, len(redirs))
	for _, r := range redirs {
		pr := parsedRedir{Op: r.Op.String()}
		if r.Word != nil {
			pw, errWhy := evalWord(r.Word)
			if errWhy != "" {
				return nil, errWhy
			}
			pr.Target = pw.Value
			pr.Dynamic = pw.Dynamic
			pr.Reason = pw.Reason
		}
		if r.Hdoc != nil {
			pw, errWhy := evalWord(r.Hdoc)
			if errWhy != "" {
				return nil, errWhy
			}
			if pw.Dynamic {
				pr.Dynamic = true
				pr.Reason = pw.Reason
			}
		}
		out = append(out, pr)
	}
	return out, ""
}

func collectStmt(stmt *syntax.Stmt, out *[]parsedCmd) string {
	if stmt == nil {
		return ""
	}
	redirs, errWhy := extractRedirs(stmt.Redirs)
	if errWhy != "" {
		return errWhy
	}
	if stmt.Cmd == nil {
		if len(redirs) > 0 {
			*out = append(*out, parsedCmd{Redirs: redirs})
		}
		return ""
	}
	switch c := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		pc := parsedCmd{Redirs: redirs}
		for _, a := range c.Assigns {
			if a.Name == nil {
				return "unsupported assignment syntax"
			}
			if a.Array != nil {
				return "array assignment is not allowed"
			}
			pa := parsedAssign{Name: a.Name.Value}
			if a.Value != nil {
				pw, why := evalWord(a.Value)
				if why != "" {
					return why
				}
				pa.Value = pw.Value
				pa.Dynamic = pw.Dynamic
				pa.Reason = pw.Reason
			}
			pc.Assigns = append(pc.Assigns, pa)
		}
		for _, arg := range c.Args {
			pw, why := evalWord(arg)
			if why != "" {
				return why
			}
			pc.Args = append(pc.Args, pw)
		}
		*out = append(*out, pc)
		return ""
	case *syntax.BinaryCmd:
		switch c.Op {
		case syntax.AndStmt, syntax.OrStmt, syntax.Pipe:
			if why := collectStmt(c.X, out); why != "" {
				return why
			}
			if why := collectStmt(c.Y, out); why != "" {
				return why
			}
			if len(redirs) > 0 {
				*out = append(*out, parsedCmd{Redirs: redirs})
			}
			return ""
		default:
			return fmt.Sprintf("unsupported shell operator %q", c.Op.String())
		}
	case *syntax.Subshell:
		return "subshell is not allowed"
	case *syntax.FuncDecl:
		return "function definition is not allowed"
	case *syntax.Block:
		return "command group block is not allowed"
	default:
		return "unsupported compound shell syntax is not allowed"
	}
}

// parseShellCommands parses a POSIX shell command string into structured
// commands. Returns a non-empty reason string on parse failure or unsupported
// dynamic shell constructs so callers fail closed.
func parseShellCommands(command string) ([]parsedCmd, string) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangPOSIX))
	file, err := parser.Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, fmt.Sprintf("unparseable shell command: %v", err)
	}
	var cmds []parsedCmd
	for _, stmt := range file.Stmts {
		if why := collectStmt(stmt, &cmds); why != "" {
			return nil, why
		}
	}
	return cmds, ""
}

// Segments parses a POSIX shell command into unquoted argument slices per
// simple command. Returns nil if the command fails to parse or contains
// unsupported syntax.
func Segments(command string) [][]string {
	cmds, why := parseShellCommands(command)
	if why != "" {
		return nil
	}
	out := make([][]string, 0, len(cmds))
	for _, cmd := range cmds {
		if len(cmd.Args) == 0 {
			continue
		}
		words := make([]string, len(cmd.Args))
		for i, a := range cmd.Args {
			words[i] = a.Value
		}
		out = append(out, words)
	}
	return out
}

var dangerousEnvVars = map[string]bool{
	"PATH": true, "IFS": true, "ENV": true, "BASH_ENV": true,
	"CDPATH": true, "GLOBIGNORE": true, "SHELLOPTS": true, "BASHOPTS": true,
	"PROMPT_COMMAND": true, "PYTHONPATH": true, "NODE_OPTIONS": true,
	"PERL5OPT": true, "RUBYOPT": true, "GIT_SSH": true, "GIT_SSH_COMMAND": true,
	"GIT_EXEC_PATH": true, "GIT_PAGER": true, "GIT_EXTERNAL_DIFF": true,
	"GIT_EDITOR": true, "EDITOR": true, "VISUAL": true, "PAGER": true,
	"LD_PRELOAD": true, "LD_LIBRARY_PATH": true,
	"DYLD_INSERT_LIBRARIES": true, "DYLD_LIBRARY_PATH": true, "DYLD_FRAMEWORK_PATH": true,
}

func isDangerousEnv(name string) bool {
	if dangerousEnvVars[name] {
		return true
	}
	return strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_")
}

// globalValueFlags lists global flags that consume the following argument
// token before the subcommand for flag-bearing tools.
var globalValueFlags = map[string]map[string]bool{
	"git": {
		"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		"--namespace": true, "--exec-path": true, "--super-prefix": true,
		"--config-env": true,
	},
	"npm": {
		"--prefix": true, "-C": true, "--userconfig": true, "--globalconfig": true,
		"--cache": true, "--registry": true, "--loglevel": true,
		"--workspace": true, "-w": true, "--location": true,
	},
	"bun": {
		"--cwd": true, "-c": true, "--config": true, "--env-file": true,
		"--preload": true, "-r": true, "--conditions": true, "--define": true,
		"-d": true, "--loader": true, "--main-fields": true, "--tsconfig-override": true,
	},
	"yarn": {
		"--cwd": true, "--modules-folder": true, "--cache-folder": true,
		"--preferred-cache-folder": true, "--global-folder": true,
		"--registry": true, "--network-timeout": true, "--mutex": true,
		"--use-yarnrc": true, "--emoji": true,
	},
	"pnpm": {
		"-C": true, "--dir": true, "--filter": true, "-F": true,
		"--workspace-concurrency": true, "--loglevel": true,
		"--reporter": true, "--store-dir": true, "--registry": true,
	},
	"cargo": {
		"-C": true, "--color": true, "--config": true, "-Z": true,
		"--target-dir": true, "--manifest-path": true, "-j": true, "--jobs": true,
	},
	"go": {
		"-C": true,
	},
	"pip": {
		"--python": true, "--proxy": true, "--retries": true, "--timeout": true,
		"--exists-action": true, "--trusted-host": true, "--cert": true,
		"--client-cert": true, "--cache-dir": true, "--log": true,
		"--keyring-provider": true,
	},
	"pip3": {
		"--python": true, "--proxy": true, "--retries": true, "--timeout": true,
		"--exists-action": true, "--trusted-host": true, "--cert": true,
		"--client-cert": true, "--cache-dir": true, "--log": true,
		"--keyring-provider": true,
	},
	"gem": {
		"--config-file": true,
	},
	"defaults": {
		"-currentHost": false,
	},
}

// resolveSubcommand finds the real subcommand for flag-bearing tools by
// skipping known global flags (and cargo +toolchain selectors). It also
// returns the index of the subcommand in args (-1 if none) and whether a
// dynamic word was encountered before/at the subcommand.
func resolveSubcommand(verb string, args []parsedWord) (subcmd string, subIdx int, dynamic bool) {
	if len(args) <= 1 {
		return "", -1, false
	}
	valFlags, isTool := globalValueFlags[verb]
	if !isTool {
		if args[1].Dynamic {
			return "", 1, true
		}
		return args[1].Value, 1, false
	}
	for i := 1; i < len(args); i++ {
		if args[i].Dynamic {
			return "", i, true
		}
		w := args[i].Value
		if w == "--" {
			if i+1 < len(args) {
				if args[i+1].Dynamic {
					return "", i + 1, true
				}
				return args[i+1].Value, i + 1, false
			}
			return "", -1, false
		}
		if verb == "cargo" && strings.HasPrefix(w, "+") {
			continue
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			return w, i, false
		}
		if strings.Contains(w, "=") {
			continue
		}
		if valFlags[w] {
			i++ // skip flag's value argument
			continue
		}
		// Attached short value flag like -C/tmp or -cfoo=bar.
		if len(w) > 2 && w[1] != '-' && valFlags[w[:2]] {
			continue
		}
	}
	return "", -1, false
}

// unwrapForMacBuild strips transparent command wrappers (env, command, nohup,
// nice, time, exec) so MacBuildWhy still catches builds hidden behind them in
// every mode, including dangerous.
func unwrapForMacBuild(args []parsedWord) ([]parsedWord, bool) {
	cur := args
	for len(cur) > 0 {
		if cur[0].Dynamic {
			return cur, true
		}
		verb := filepath.Base(cur[0].Value)
		switch verb {
		case "env":
			i := 1
			for i < len(cur) {
				if cur[i].Dynamic {
					return cur[i:], true
				}
				w := cur[i].Value
				if w == "--" {
					i++
					break
				}
				if w == "-u" || w == "--unset" || w == "-C" || w == "--chdir" || w == "-S" || w == "--split-string" {
					i += 2
					continue
				}
				if strings.HasPrefix(w, "-") {
					i++
					continue
				}
				if strings.Contains(w, "=") {
					i++
					continue
				}
				break
			}
			cur = cur[i:]
		case "command":
			i := 1
			for i < len(cur) && !cur[i].Dynamic && strings.HasPrefix(cur[i].Value, "-") {
				if cur[i].Value == "--" {
					i++
					break
				}
				i++
			}
			cur = cur[i:]
		case "nohup":
			cur = cur[1:]
		case "nice":
			i := 1
			for i < len(cur) && !cur[i].Dynamic && strings.HasPrefix(cur[i].Value, "-") {
				w := cur[i].Value
				if w == "-n" || w == "--adjustment" {
					i += 2
					continue
				}
				i++
			}
			cur = cur[i:]
		case "time":
			i := 1
			for i < len(cur) && !cur[i].Dynamic && strings.HasPrefix(cur[i].Value, "-") {
				i++
			}
			cur = cur[i:]
		case "exec":
			i := 1
			for i < len(cur) && !cur[i].Dynamic && strings.HasPrefix(cur[i].Value, "-") {
				w := cur[i].Value
				if w == "-a" {
					i += 2
					continue
				}
				if w == "--" {
					i++
					break
				}
				i++
			}
			cur = cur[i:]
		default:
			return cur, false
		}
	}
	return cur, false
}

func looksLikePath(word string) bool {
	return strings.HasPrefix(word, "/") || strings.HasPrefix(word, "~") ||
		strings.Contains(word, "/") || word == "." || word == ".." || strings.HasPrefix(word, "../")
}

// extractPathCandidates returns path-like argument values from a command,
// including values attached to flags via '=' or git path flags (-C, --git-dir,
// --work-tree, --exec-path).
func extractPathCandidates(verb string, args []parsedWord) []string {
	var paths []string
	expectPath := false
	for _, a := range args[1:] {
		if a.Dynamic {
			continue
		}
		w := a.Value
		if expectPath {
			paths = append(paths, w)
			expectPath = false
			continue
		}
		if verb == "git" {
			if w == "-C" || w == "--git-dir" || w == "--work-tree" || w == "--exec-path" {
				expectPath = true
				continue
			}
			if strings.HasPrefix(w, "-C") && len(w) > 2 {
				paths = append(paths, w[2:])
				continue
			}
			for _, prefix := range []string{"--git-dir=", "--work-tree=", "--exec-path="} {
				if strings.HasPrefix(w, prefix) {
					paths = append(paths, strings.TrimPrefix(w, prefix))
					break
				}
			}
		}
		if strings.HasPrefix(w, "-") {
			if _, rhs, ok := strings.Cut(w, "="); ok && looksLikePath(rhs) {
				paths = append(paths, rhs)
			} else if len(w) > 2 && w[1] != '-' {
				if rest := w[2:]; looksLikePath(rest) {
					paths = append(paths, rest)
				}
			}
			continue
		}
		if looksLikePath(w) {
			paths = append(paths, w)
		}
	}
	return paths
}

// ---- what a command is allowed to be ----------------------------------------

var safeVerbs = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "grep": true,
	"rg": true, "find": true, "echo": true, "pwd": true, "date": true, "which": true,
	"file": true, "du": true, "df": true, "sort": true, "uniq": true, "cut": true,
	"tr": true, "jq": true, "tree": true, "stat": true, "basename": true,
	"dirname": true, "realpath": true, "diff": true, "comm": true, "nl": true,
}

var safeGit = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "branch": true,
	"remote": true, "rev-parse": true, "ls-files": true, "blame": true,
	"describe": true, "shortlog": true, "config": true,
}

// Refused in every mode but dangerous, matched on the verb a chained piece
// actually runs.
var denyVerbs = map[string]bool{
	"rm": true, "rmdir": true, "mv": true, "truncate": true, "shred": true,
	"sudo": true, "su": true, "chmod": true, "chown": true, "chgrp": true,
	"mkfs": true, "dd": true, "fdisk": true, "diskutil": true, "shutdown": true,
	"reboot": true, "launchctl": true, "killall": true, "pkill": true,
	"kill": true, "brew": true, "security": true, "open": true, "osascript": true,
	"crontab": true, "at": true, "ssh": true, "scp": true, "rsync": true,
	"tee": true, "install": true,
	// Shell and command wrappers.
	"env": true, "command": true, "builtin": true, "exec": true, "eval": true,
	"nohup": true, "nice": true, "time": true, "xargs": true, "sh": true,
	"bash": true, "zsh": true, "dash": true, "fish": true, "ksh": true,
	"source": true, ".": true,
	// Inline code interpreters.
	"python": true, "python3": true, "node": true, "bun": true,
	"perl": true, "ruby": true, "php": true, "awk": true, "sed": true,
}

var denyGit = map[string]bool{
	"push": true, "commit": true, "add": true, "merge": true, "rebase": true,
	"reset": true, "clean": true, "checkout": true, "switch": true, "stash": true,
	"tag": true, "config": true,
}

var denyPairs = map[[2]string]bool{
	{"pip", "install"}: true, {"pip3", "install"}: true, {"npm", "i"}: true,
	{"npm", "install"}: true, {"yarn", "add"}: true, {"cargo", "install"}: true,
	{"go", "install"}: true, {"gem", "install"}: true, {"defaults", "write"}: true,
	{"curl", "-o"}: true, {"curl", "-O"}: true,
}

// MacBuildVerbs run on a compute box, never this Mac (rule 23), in every
// mode including dangerous.
var macBuildVerbs = map[string]bool{
	"godot": true, "godot4": true, "flutter": true, "dart": true,
	"xcodebuild": true, "gradle": true, "gradlew": true, "pod": true,
	"swift": true, "clang": true, "gcc": true, "g++": true, "make": true,
	"cmake": true, "pytest": true, "javac": true, "tsc": true,
}

var macBuildPairs = map[[2]string]bool{
	{"cargo", "build"}: true, {"cargo", "test"}: true, {"cargo", "run"}: true,
	{"cargo", "check"}: true, {"bun", "install"}: true, {"bun", "add"}: true,
	{"bun", "run"}: true, {"bun", "test"}: true, {"bun", "build"}: true,
	{"npm", "install"}: true, {"npm", "i"}: true, {"npm", "test"}: true,
	{"npm", "run"}: true, {"npm", "ci"}: true, {"yarn", "install"}: true,
	{"yarn", "add"}: true, {"yarn", "build"}: true, {"pnpm", "install"}: true,
	{"go", "build"}: true, {"go", "test"}: true, {"pip", "install"}: true,
	{"pip3", "install"}: true,
}

var macBuildPairVerbs = map[string]bool{
	"cargo": true, "bun": true, "npm": true, "yarn": true,
	"pnpm": true, "go": true, "pip": true, "pip3": true,
}

// Boxes is the list the one door to a compute box accepts, loaded from
// HANDCIUM_BOXES (comma-separated). Empty by default so installs ship no
// private hostnames.
var Boxes = envBoxes()

func envBoxes() []string {
	raw := strings.TrimSpace(os.Getenv("HANDCIUM_BOXES"))
	if raw == "" {
		return nil
	}
	var out []string
	for _, name := range strings.Split(raw, ",") {
		if n := strings.TrimSpace(name); n != "" {
			out = append(out, n)
		}
	}
	return out
}

var boxAllow = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "grep": true,
	"find": true, "ps": true, "df": true, "du": true, "uname": true, "nproc": true,
	"free": true, "uptime": true, "which": true, "pwd": true, "date": true,
	"echo": true, "cd": true, "test": true, "sleep": true, "mkdir": true,
	"cp": true, "tar": true, "unzip": true, "git": true, "godot": true,
	"godot4": true,
}

func hasCurlOutputFlag(args []parsedWord) string {
	for _, a := range args[1:] {
		w := a.Value
		if w == "-o" || w == "-O" || w == "--output" || w == "--remote-name" || w == "--remote-name-all" ||
			strings.HasPrefix(w, "--output=") || (strings.HasPrefix(w, "-o") && len(w) > 2) {
			return w
		}
	}
	return ""
}

// dangerousExecFlagWhy checks for flags on allowlisted verbs that execute
// arbitrary commands or delete/modify files (blocked in safe, trusted, and box).
func dangerousExecFlagWhy(verb, subcmd string, subIdx int, args []parsedWord) string {
	switch verb {
	case "rg":
		for _, a := range args[1:] {
			w := a.Value
			if w == "--pre" || strings.HasPrefix(w, "--pre=") ||
				w == "--pre-glob" || strings.HasPrefix(w, "--pre-glob=") {
				return fmt.Sprintf("rg %q is refused: it executes a preprocessor command", w)
			}
		}
	case "find":
		for _, a := range args[1:] {
			switch a.Value {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete",
				"-fprint", "-fprint0", "-fprintf", "-fls":
				return fmt.Sprintf("find %q is refused: it writes or executes commands", a.Value)
			}
		}
	case "git":
		limit := len(args)
		if subIdx > 0 {
			limit = subIdx
		}
		for i := 1; i < limit; i++ {
			w := args[i].Value
			if w == "-c" || strings.HasPrefix(w, "-c") && len(w) > 2 ||
				w == "--config-env" || strings.HasPrefix(w, "--config-env=") ||
				w == "--exec-path" || strings.HasPrefix(w, "--exec-path=") {
				return fmt.Sprintf("git %q is refused: it can execute arbitrary commands", w)
			}
		}
		if subcmd == "config" && subIdx > 0 {
			posArgs := 0
			for _, a := range args[subIdx+1:] {
				w := a.Value
				if w == "--add" || w == "--unset" || w == "--unset-all" ||
					w == "--replace-all" || w == "--rename-section" ||
					w == "--remove-section" || w == "--edit" || w == "-e" ||
					w == "--global" || w == "--system" || w == "--local" || w == "--file" || w == "-f" {
					return fmt.Sprintf("git config %q is refused", w)
				}
				if !strings.HasPrefix(w, "-") {
					posArgs++
				}
			}
			if posArgs >= 2 {
				return "git config write is refused"
			}
		}
	case "tar":
		for _, a := range args[1:] {
			w := a.Value
			if w == "--to-command" || strings.HasPrefix(w, "--to-command=") ||
				w == "--checkpoint-action" || strings.HasPrefix(w, "--checkpoint-action=") ||
				w == "--use-compress-program" || strings.HasPrefix(w, "--use-compress-program=") ||
				w == "-I" {
				return fmt.Sprintf("tar %q is refused: it executes commands", w)
			}
		}
	}
	return ""
}

// safeModeFlagWhy checks additional write flags on read-only verbs in safe mode.
func safeModeFlagWhy(verb, subcmd string, subIdx int, args []parsedWord) string {
	switch verb {
	case "sort":
		for _, a := range args[1:] {
			w := a.Value
			if w == "-o" || w == "--output" || strings.HasPrefix(w, "--output=") ||
				(strings.HasPrefix(w, "-o") && len(w) > 2) {
				return fmt.Sprintf("sort %q is refused in safe mode: it writes to a file", w)
			}
		}
	case "git":
		if subIdx <= 0 {
			return ""
		}
		subArgs := args[subIdx+1:]
		for _, a := range subArgs {
			w := a.Value
			if w == "--output" || strings.HasPrefix(w, "--output=") || w == "--ext-diff" {
				return fmt.Sprintf("git %s %q is refused in safe mode", subcmd, w)
			}
		}
		switch subcmd {
		case "branch":
			for _, a := range subArgs {
				switch a.Value {
				case "-d", "-D", "-m", "-M", "-c", "-C", "--delete", "--move", "--copy",
					"--set-upstream-to", "--unset-upstream", "--edit-description":
					return fmt.Sprintf("git branch %q is refused in safe mode", a.Value)
				}
			}
		case "remote":
			for _, a := range subArgs {
				switch a.Value {
				case "add", "remove", "rm", "rename", "set-url", "set-head", "set-branches", "prune":
					return fmt.Sprintf("git remote %q is refused in safe mode", a.Value)
				}
			}
		}
	}
	return ""
}

// Gate is why this command may not run in this mode, or "" when it may.
func Gate(ctx context.Context, command string) string {
	if Mode == "dangerous" {
		return ""
	}
	if Mode == "work" && runtimeGOOS == "darwin" {
		return workGate(ctx, command)
	}
	mode := Mode
	if mode == "work" {
		// On systems other than macOS work mode has no sandbox and behaves as
		// trusted mode.
		mode = "trusted"
	}
	cmds, errWhy := parseShellCommands(command)
	if errWhy != "" {
		return fmt.Sprintf("%s in %s mode", errWhy, mode)
	}
	for _, cmd := range cmds {
		for _, a := range cmd.Assigns {
			if a.Dynamic {
				return fmt.Sprintf("%s in environment assignment is refused in %s mode", a.Reason, mode)
			}
			if isDangerousEnv(a.Name) {
				return fmt.Sprintf("environment override %q is refused in %s mode", a.Name, mode)
			}
		}
		for _, r := range cmd.Redirs {
			if r.Dynamic {
				return fmt.Sprintf("%s in redirection is refused in %s mode", r.Reason, mode)
			}
			if r.Target != "" {
				candidate := expandUser(r.Target)
				if !filepath.IsAbs(candidate) {
					if wd, werr := WorkingDir(ctx); werr == nil {
						candidate = filepath.Join(wd, candidate)
					}
				}
				if IsProtectedPath(candidate) {
					return fmt.Sprintf("%q is a protected control path", r.Target)
				}
			}
		}
		for _, w := range cmd.Args {
			if w.Dynamic {
				return fmt.Sprintf("%s is refused in %s mode", w.Reason, mode)
			}
		}
		if len(cmd.Args) == 0 {
			if mode == "safe" && (len(cmd.Assigns) > 0 || len(cmd.Redirs) > 0) {
				return "bare assignment or redirection is refused in safe mode"
			}
			continue
		}
		verb := filepath.Base(cmd.Args[0].Value)
		if verb == "export" {
			for _, a := range cmd.Args[1:] {
				name, _, _ := strings.Cut(a.Value, "=")
				if isDangerousEnv(name) {
					return fmt.Sprintf("environment override %q is refused in %s mode", name, mode)
				}
			}
		}
		if denyVerbs[verb] {
			return fmt.Sprintf("%q is refused in %s mode", verb, mode)
		}
		subcmd, subIdx, _ := resolveSubcommand(verb, cmd.Args)
		if verb == "curl" {
			if bad := hasCurlOutputFlag(cmd.Args); bad != "" {
				return fmt.Sprintf("curl %s is refused in %s mode", bad, mode)
			}
		}
		if denyPairs[[2]string{verb, subcmd}] {
			return fmt.Sprintf("%s %s is refused in %s mode", verb, subcmd, mode)
		}
		if verb == "git" && denyGit[subcmd] {
			return fmt.Sprintf("'git %s' is refused in %s mode", subcmd, mode)
		}
		if why := dangerousExecFlagWhy(verb, subcmd, subIdx, cmd.Args); why != "" {
			return why
		}
		for _, p := range extractPathCandidates(verb, cmd.Args) {
			if _, err := Resolve(ctx, p); err != nil {
				if _, ok := err.(*OutsideFolder); ok {
					return fmt.Sprintf("%q is outside the session directory", p)
				}
				if _, ok := err.(*ProtectedPathError); ok {
					return fmt.Sprintf("%q is a protected control path", p)
				}
			}
			if globReachesProtectedPath(ctx, p) {
				return fmt.Sprintf("%q is a protected control path", p)
			}
		}
		if mode != "safe" {
			continue
		}
		if why := safeModeUnauditableReadWhy(verb, cmd.Args); why != "" {
			return why
		}
		// git diff prints whatever changed in the worktree; the gate checks
		// the words, the tree holds the paths. Safe mode looks at the changed
		// paths first and refuses when a protected file would be printed.
		if verb == "git" && subcmd == "diff" {
			if why := gitChangedProtectedWhy(ctx, gitWorkdirFromArgs(ctx, cmd.Args, subIdx)); why != "" {
				return "'git diff' is refused in safe mode: " + why
			}
		}
		if len(cmd.Redirs) > 0 {
			return fmt.Sprintf("redirection %q is refused in safe mode: it writes or runs something else", cmd.Redirs[0].Op)
		}
		if verb == "git" {
			if !safeGit[subcmd] {
				return fmt.Sprintf("'git %s' is not a read-only git command", subcmd)
			}
		} else if !safeVerbs[verb] {
			return fmt.Sprintf("%q is not a read-only verb", verb)
		}
		if why := safeModeFlagWhy(verb, subcmd, subIdx, cmd.Args); why != "" {
			return why
		}
	}
	return ""
}

// MacBuildWhy is why this command is compute, or "" when it is not.
func MacBuildWhy(command string) string {
	cmds, errWhy := parseShellCommands(command)
	if errWhy != "" {
		return errWhy
	}
	for _, cmd := range cmds {
		if len(cmd.Args) == 0 {
			continue
		}
		args, dynVerb := unwrapForMacBuild(cmd.Args)
		if dynVerb {
			return "dynamic command verb"
		}
		if len(args) == 0 {
			continue
		}
		verb := filepath.Base(args[0].Value)
		if macBuildVerbs[verb] {
			return verb
		}
		subcmd, _, dynSub := resolveSubcommand(verb, args)
		if dynSub && macBuildPairVerbs[verb] {
			return verb + " <dynamic>"
		}
		if macBuildPairs[[2]string{verb, subcmd}] {
			return verb + " " + subcmd
		}
	}
	return ""
}

// BoxGate is why this command may not run on a box, or "" when it may.
func BoxGate(command string) string {
	cmds, errWhy := parseShellCommands(command)
	if errWhy != "" {
		return fmt.Sprintf("%s; not allowed in a box command", errWhy)
	}
	for _, cmd := range cmds {
		if len(cmd.Redirs) > 0 {
			return fmt.Sprintf("%q is not allowed in a box command; one verb per segment", cmd.Redirs[0].Op)
		}
		if len(cmd.Assigns) > 0 {
			return fmt.Sprintf("environment prefix %q is not allowed in a box command", cmd.Assigns[0].Name)
		}
		if len(cmd.Args) == 0 {
			return "empty command is not allowed on a box"
		}
		for _, w := range cmd.Args {
			if w.Dynamic {
				return fmt.Sprintf("%s is not allowed in a box command", w.Reason)
			}
		}
		verb := filepath.Base(cmd.Args[0].Value)
		if denyVerbs[verb] {
			return fmt.Sprintf("%q is refused on a box too", verb)
		}
		subcmd, subIdx, _ := resolveSubcommand(verb, cmd.Args)
		if verb == "curl" {
			if bad := hasCurlOutputFlag(cmd.Args); bad != "" {
				return fmt.Sprintf("curl %s is refused on a box too", bad)
			}
		}
		if denyPairs[[2]string{verb, subcmd}] {
			return fmt.Sprintf("%s %s is refused on a box too", verb, subcmd)
		}
		if verb == "git" && denyGit[subcmd] {
			return fmt.Sprintf("'git %s' is refused on a box too", subcmd)
		}
		if !boxAllow[verb] {
			return fmt.Sprintf("%q is not one of the allowed box verbs", verb)
		}
		if why := dangerousExecFlagWhy(verb, subcmd, subIdx, cmd.Args); why != "" {
			return why
		}
	}
	return ""
}
