package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/hands"
	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/setup"
)

const (
	webDefaultHours = 2.0
	webMaxHours     = 8.0
	webRetryTimes   = 6
	webRetryWait    = 300 * time.Millisecond
	webTimerPoll    = 30 * time.Second
	webHealthTries  = 30
	webHealthWait   = 500 * time.Millisecond
)

type webDoor struct {
	Name    string
	Label   string
	Port    int
	Session string
}

var webDoors = []webDoor{
	{Name: "tunnel", Label: "me.jayptl.handcium-tunnel", Port: 8080, Session: "handcium-tunnel"},
	{Name: "tunnel-pro", Label: "me.jayptl.handcium-tunnel-pro", Port: 8081, Session: "handcium-tunnel-pro"},
	{Name: "hands-http", Label: "me.jayptl.handcium-hands-http", Port: 9888, Session: "hands-http"},
}

var (
	webGOOS       = runtime.GOOS
	webGetuid     = os.Getuid
	webGetpid     = os.Getpid
	webNow        = time.Now
	webSleep      = time.Sleep
	webAllow      = hands.AllowMain
	webHealth     = defaultWebHealth
	webBootstrap  = defaultWebBootstrap
	webBootout    = defaultWebBootout
	webStartTimer = defaultWebStartTimer
	webKill       = defaultWebKill
	webIsTimer    = defaultWebIsTimer
	webExec       = os.Executable
	webStateDir   = defaultWebStateDir
	webFunnelStat = defaultWebFunnelStat
	webFunnelOff  = defaultWebFunnelOff
)

// The public funnel outlives the jobs it points at. Leaving it on after "off"
// publishes a dead port to the internet, so "off" has to take it down too.
func defaultWebFunnelStat(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "funnel", "status").CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return string(out), nil
}

func defaultWebFunnelOff(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "tailscale", "funnel", "--https=443", "off").CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// funnelDoorPort says which door port the 443 funnel forwards to, if any.
func funnelDoorPort(ctx context.Context) (int, bool) {
	out, err := webFunnelStat(ctx)
	if err != nil {
		return 0, false
	}
	for _, d := range webDoors {
		if strings.Contains(out, fmt.Sprintf("127.0.0.1:%d", d.Port)) {
			return d.Port, true
		}
	}
	return 0, false
}

func defaultWebStateDir() string {
	if p := os.Getenv("HANDCIUM_WEB_DIR"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "handcium-hands", "web")
}

type webState struct {
	Expires   time.Time `json:"expires"`
	Sessions  []string  `json:"sessions,omitempty"`
	PublicURL string    `json:"public_url,omitempty"`
}

type webDoorMeta struct {
	Session   string
	CWD       string
	PublicURL string
}

func runWeb(ctx context.Context, args []string) int {
	if webGOOS != "darwin" {
		fmt.Fprintf(os.Stderr, "handcium-harness web: not supported yet on %s (macOS only)\n", webGOOS)
		return 2
	}
	if len(args) == 0 {
		webUsage()
		return 2
	}
	switch args[0] {
	case "on":
		return runWebOn(ctx, args[1:])
	case "off":
		return runWebOff(ctx, args[1:])
	case "status":
		return runWebStatus(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "handcium-harness web: unknown action %q\n", args[0])
		webUsage()
		return 2
	}
}

func webUsage() {
	fmt.Fprintln(os.Stderr, "usage: handcium-harness web on [--hours N] | off | status")
}

func runWebOn(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("web on", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	hours := webDefaultHours
	fs.Float64Var(&hours, "hours", webDefaultHours, "hours to stay on (default 2, max 8)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness web on: %v\nusage: handcium-harness web on [--hours N]\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "handcium-harness web on: unexpected arguments: %s\nusage: handcium-harness web on [--hours N]\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if hours <= 0 {
		fmt.Fprintln(os.Stderr, "handcium-harness web on: --hours must be greater than 0")
		return 2
	}
	if hours > webMaxHours {
		fmt.Printf("capping --hours to %.0fh (max %.0f)\n", webMaxHours, webMaxHours)
		hours = webMaxHours
	}

	dur := time.Duration(hours * float64(time.Hour))
	end := webNow().Add(dur)
	dir := webStateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness web on: %v\n", err)
		return 1
	}

	if pid, ok := stopWebTimer(); ok {
		fmt.Printf("replaced running timer (pid %d)\n", pid)
	}

	// The auto-off timer starts before any door opens, so a crash halfway can
	// never leave a door open for good.
	pid, err := webStartTimer(end)
	if err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness web on: start auto-off timer: %v\n", err)
		return 1
	}
	if err := writeWebTimerPID(dir, pid); err != nil {
		_ = webKill(pid)
		fmt.Fprintf(os.Stderr, "handcium-harness web on: %v\n", err)
		return 1
	}

	uid := strconv.Itoa(webGetuid())
	metas := map[string]webDoorMeta{}
	started := []webDoor{}
	for _, d := range webDoors {
		plist := webPlistPath(d)
		data, err := os.ReadFile(plist)
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Printf("missing plist for %s: %s (skipped)\n", d.Label, plist)
				continue
			}
			fmt.Fprintf(os.Stderr, "handcium-harness web on: %v\n", err)
			performWebOff(ctx, true)
			return 1
		}
		metas[d.Label] = parseWebPlist(string(data), d)

		_ = webBootout(ctx, uid, d.Label)
		if err := webBootstrapWithRetry(ctx, uid, plist); err != nil {
			fmt.Fprintf(os.Stderr, "handcium-harness web on: start %s: %v\n", d.Label, err)
			performWebOff(ctx, true)
			return 1
		}
		fmt.Printf("started job %s\n", d.Label)
		started = append(started, d)
	}

	sessions := []string{}
	publicURL := ""
	for _, d := range started {
		m := metas[d.Label]
		argv := []string{
			"--session", m.Session,
			"--cwd", m.CWD,
			"--minutes", strconv.FormatFloat(dur.Minutes(), 'f', -1, 64),
			"--write", "--run",
		}
		if webAllow(ctx, argv) != 0 {
			fmt.Fprintf(os.Stderr, "handcium-harness web on: could not grant access for %s\n", d.Name)
			performWebOff(ctx, true)
			return 1
		}
		fmt.Printf("granted write+run for %s (session %s) for %s\n", d.Name, m.Session, formatWebRemaining(dur))
		sessions = append(sessions, m.Session)
		if m.PublicURL != "" && (publicURL == "" || d.Name == "hands-http") {
			publicURL = m.PublicURL
		}
	}

	st := webState{Expires: end, Sessions: sessions, PublicURL: publicURL}
	if err := writeWebState(dir, st); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness web on: %v\n", err)
		performWebOff(ctx, true)
		return 1
	}
	// The doors need a few seconds to come up; do not call them off too early.
	for try := 0; try < webHealthTries; try++ {
		up := 0
		for _, d := range started {
			if webHealth(d.Port) {
				up++
			}
		}
		if up == len(started) {
			break
		}
		webSleep(webHealthWait)
	}
	if ctx.Err() != nil {
		performWebOff(ctx, true)
		return 1
	}

	fmt.Printf("web on for %s until %s\n", formatWebRemaining(dur), end.Local().Format("2006-01-02 15:04:05 MST"))
	for _, d := range webDoors {
		if webHealth(d.Port) {
			fmt.Printf("%s (%d): on\n", d.Name, d.Port)
		} else {
			fmt.Printf("%s (%d): off\n", d.Name, d.Port)
		}
	}
	return 0
}

func runWebOff(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("web off", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var atRaw string
	fs.StringVar(&atRaw, "at", "", "internal: wait until this time, then turn off")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "handcium-harness web off: %v\nusage: handcium-harness web off [--at <time>]\n", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "handcium-harness web off: unexpected arguments: %s\nusage: handcium-harness web off [--at <time>]\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if atRaw != "" {
		at, err := parseWebAt(atRaw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "handcium-harness web off: %v\n", err)
			return 2
		}
		if err := waitWebUntil(ctx, at); err != nil {
			fmt.Fprintf(os.Stderr, "handcium-harness web off: %v\n", err)
			return 1
		}
	}
	performWebOff(ctx, true)
	return 0
}

func runWebStatus(args []string) int {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, "handcium-harness web status: unexpected arguments: %s\nusage: handcium-harness web status\n", strings.Join(args, " "))
		return 2
	}
	for _, d := range webDoors {
		state := "off"
		if webHealth(d.Port) {
			state = "on"
		}
		fmt.Printf("%s (%d): %s\n", d.Name, d.Port, state)
	}
	st, ok := readWebState()
	var left time.Duration
	url := ""
	if ok {
		left = st.Expires.Sub(webNow())
		if left < 0 {
			left = 0
		}
		url = st.PublicURL
	}
	if url == "" {
		url = plistPublicURL()
	}
	if url == "" {
		url = "none"
	}
	fmt.Printf("time left: %s\n", formatWebRemaining(left))
	fmt.Printf("public address: %s\n", url)
	return 0
}

func webBootstrapWithRetry(ctx context.Context, uid, plistPath string) error {
	var lastErr error
	for attempt := 0; attempt < webRetryTimes; attempt++ {
		if attempt > 0 {
			webSleep(webRetryWait)
		}
		err := webBootstrap(ctx, uid, plistPath)
		if err == nil {
			return nil
		}
		lastErr = err
		low := strings.ToLower(err.Error())
		if !strings.Contains(low, "bootstrap failed: 5") &&
			!strings.Contains(low, "input/output error") {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("launchctl bootstrap failed")
	}
	return lastErr
}

func performWebOff(ctx context.Context, printDetails bool) {
	// Ctrl+C during "on" cancels ctx; turning off must still finish.
	ctx = context.WithoutCancel(ctx)
	dir := webStateDir()
	sessions := webDoorSessions(dir)
	stoppedTimerPID, hadTimer := stopWebTimer()
	uid := strconv.Itoa(webGetuid())
	for _, d := range webDoors {
		err := webBootout(ctx, uid, d.Label)
		if !printDetails {
			continue
		}
		if err == nil {
			fmt.Printf("stopped job %s\n", d.Label)
		} else {
			fmt.Printf("job %s not running\n", d.Label)
		}
	}
	if port, ok := funnelDoorPort(ctx); ok {
		err := webFunnelOff(ctx)
		if printDetails {
			switch {
			case err != nil:
				fmt.Printf("public funnel still on: %v\n", err)
			default:
				fmt.Printf("turned off the public funnel (was port %d)\n", port)
			}
		}
	} else if printDetails {
		fmt.Println("no public funnel to turn off")
	}
	removed := removeWebGrants(sessions)
	if printDetails {
		if len(removed) == 0 {
			fmt.Println("no door grants to remove")
		} else {
			for _, s := range removed {
				fmt.Printf("removed grant %s\n", s)
			}
		}
	}
	// Turning the door off has to cancel the logins it granted as well: an
	// approval that outlives the door lets a client back in the next time it
	// opens, without the passphrase.
	cancelled, revokeErr := revokeDoorLogins()
	if printDetails {
		switch {
		case revokeErr != nil:
			fmt.Printf("stored logins left in place: %v\n", revokeErr)
		case cancelled > 0:
			fmt.Printf("cancelled %d stored login(s); each client reconnects next time\n", cancelled)
		default:
			fmt.Println("no stored logins to cancel")
		}
	}
	if printDetails {
		if hadTimer {
			fmt.Printf("stopped timer (pid %d)\n", stoppedTimerPID)
		} else {
			fmt.Println("no timer running")
		}
	}
	_ = os.Remove(filepath.Join(dir, "state.json"))
}

// revokeDoorLogins cancels every stored OAuth login the door handed out, so
// "off" means off. The client registrations stay, so reconnecting is one click;
// the tokens themselves are gone.
func revokeDoorLogins() (int, error) {
	logins, err := hands.ListLogins()
	if err != nil {
		return 0, err
	}
	var cancelled int
	for _, l := range logins {
		if err := hands.RevokeLogin(l.ID); err != nil {
			return cancelled, err
		}
		cancelled++
	}
	return cancelled, nil
}

func webDoorSessions(dir string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	if st, ok := readWebState(); ok {
		for _, s := range st.Sessions {
			add(s)
		}
	}
	for _, d := range webDoors {
		if data, err := os.ReadFile(webPlistPath(d)); err == nil {
			add(parseWebPlist(string(data), d).Session)
		} else {
			add(d.Session)
		}
	}
	return out
}

func removeWebGrants(sessions []string) []string {
	path := hands.AllowPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var table map[string]json.RawMessage
	if err := json.Unmarshal(data, &table); err != nil || table == nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, s := range sessions {
		wanted[strings.TrimSpace(s)] = true
	}
	removed := []string{}
	for id := range table {
		if wanted[id] {
			delete(table, id)
			removed = append(removed, id)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	sort.Strings(removed)
	out, err := json.MarshalIndent(table, "", " ")
	if err != nil {
		return nil
	}
	if err := sysutil.WriteFileAtomic(path, out, 0o600); err != nil {
		return nil
	}
	return removed
}

func stopWebTimer() (int, bool) {
	dir := webStateDir()
	pid, ok := readWebTimerPID(dir)
	if !ok {
		return 0, false
	}
	// After a restart the number may belong to something else entirely.
	if pid != webGetpid() && webIsTimer(pid) {
		_ = webKill(pid)
	}
	_ = os.Remove(filepath.Join(dir, "timer.pid"))
	return pid, true
}

func readWebTimerPID(dir string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "timer.pid"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func writeWebTimerPID(dir string, pid int) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(filepath.Join(dir, "timer.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

func readWebState() (webState, bool) {
	var st webState
	b, err := os.ReadFile(filepath.Join(webStateDir(), "state.json"))
	if err != nil {
		return st, false
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return webState{}, false
	}
	return st, true
}

func writeWebState(dir string, st webState) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(filepath.Join(dir, "state.json"), data, 0o600)
}

func webPlistPath(d webDoor) string {
	return filepath.Join(webStateDir(), d.Label+".plist")
}

func parseWebPlist(data string, d webDoor) webDoorMeta {
	cfg := setup.ParseLaunchAgentConfig(data)
	m := webDoorMeta{
		Session:   cfg.SessionID,
		CWD:       cfg.CWD,
		PublicURL: cfg.PublicURL,
	}
	if m.Session == "" {
		m.Session = webPlistString(data, "HANDCIUM_SESSION_ID")
	}
	if m.Session == "" {
		m.Session = d.Session
	}
	if m.CWD == "" {
		m.CWD = webPlistString(data, "HANDCIUM_CWD")
	}
	if m.CWD == "" {
		m.CWD = webPlistString(data, "WorkingDirectory")
	}
	if m.CWD == "" {
		home, _ := os.UserHomeDir()
		m.CWD = home
	}
	if m.CWD == "" {
		m.CWD = "."
	}
	return m
}

func webPlistString(data, key string) string {
	marker := "<key>" + key + "</key>"
	idx := strings.Index(data, marker)
	if idx < 0 {
		return ""
	}
	rest := data[idx+len(marker):]
	s := strings.Index(rest, "<string>")
	if s < 0 {
		return ""
	}
	rest = rest[s+len("<string>"):]
	e := strings.Index(rest, "</string>")
	if e < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:e])
}

func plistPublicURL() string {
	for i := len(webDoors) - 1; i >= 0; i-- {
		d := webDoors[i]
		data, err := os.ReadFile(webPlistPath(d))
		if err != nil {
			continue
		}
		if u := parseWebPlist(string(data), d).PublicURL; u != "" {
			return u
		}
	}
	return ""
}

func parseWebAt(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	return time.Time{}, fmt.Errorf("invalid --at time %q", raw)
}

func waitWebUntil(ctx context.Context, at time.Time) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := webNow()
		if !now.Before(at) {
			return nil
		}
		d := at.Sub(now)
		if d > webTimerPoll {
			d = webTimerPoll
		}
		if d <= 0 {
			return nil
		}
		webSleep(d)
	}
}

func formatWebRemaining(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d >= time.Hour {
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m > 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	if d >= time.Minute {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s > 0 {
			return fmt.Sprintf("%dm%ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

func defaultWebHealth(port int) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func defaultWebBootstrap(ctx context.Context, uid, plistPath string) error {
	out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", "gui/"+uid, plistPath).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

func defaultWebBootout(ctx context.Context, uid, label string) error {
	out, err := exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+uid+"/"+label).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

func defaultWebStartTimer(at time.Time) (int, error) {
	exe, err := webExec()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(exe, "web", "off", "--at", at.UTC().Format(time.RFC3339Nano))
	sysutil.DetachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

func defaultWebIsTimer(pid int) bool {
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), " web off --at ")
}

func defaultWebKill(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
