package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
)

// RecoveriesDir holds one row per session. Set before use in tests.
var RecoveriesDir string

// KeepS drops a stale row on write after this long (6 hours).
const KeepS = 6 * 60 * 60

func stuckPath(session string) string {
	safe := ""
	for _, r := range session {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			safe += string(r)
		}
	}
	if len(safe) > 64 {
		safe = string([]rune(safe)[:64])
	}
	if safe == "" {
		safe = "tunnel"
	}
	return filepath.Join(RecoveriesDir, safe+".json")
}

func readStuck(session string) map[string]any {
	data, err := os.ReadFile(stuckPath(session))
	if err != nil {
		return map[string]any{}
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil || row == nil {
		return map[string]any{}
	}
	return row
}

func writeStuck(session string, data map[string]any) {
	encoded, err := json.MarshalIndent(data, "", " ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(RecoveriesDir, 0o755); err != nil {
		return
	}
	writeJSONAtomic(stuckPath(session), encoded)
}

func nowFloat() float64 { return float64(nowFunc().UnixNano()) / 1e9 }

// Note records one recovery step, as it happens. Never fails the turn.
func Note(session, what string, ok bool, detail string) map[string]any {
	now := nowFloat()
	data := readStuck(session)
	if since, has := data["since"].(float64); has && now-since > KeepS {
		data = map[string]any{}
	}
	if _, has := data["since"]; !has {
		data["since"] = now
	}
	if _, has := data["status"]; !has {
		data["status"] = "recovering"
	}
	steps, _ := data["steps"].([]any)
	steps = append(steps, map[string]any{
		"t": now, "what": sysutil.TruncateRunes(what, 120), "ok": ok,
		"detail": sysutil.TruncateRunes(detail, 200),
	})
	data["steps"] = steps
	data["attempts"] = len(steps)
	data["lastAt"] = now
	writeStuck(session, data)
	return data
}

// GiveUp marks the turn stuck, with a reason, until a turn completes.
func GiveUp(session, why string) map[string]any {
	now := nowFloat()
	data := readStuck(session)
	if _, has := data["since"]; !has {
		data["since"] = now
	}
	if _, has := data["steps"]; !has {
		data["steps"] = []any{}
	}
	if steps, isList := data["steps"].([]any); isList {
		data["attempts"] = len(steps)
	} else {
		data["attempts"] = 0
	}
	data["status"] = "stuck"
	if why == "" {
		why = "gave up"
	}
	data["why"] = sysutil.TruncateRunes(why, 300)
	data["stoppedAt"] = now
	writeStuck(session, data)
	return data
}

// Clear is called when the turn finished. A stuck row is kept as done for
// a while so the person looking can still see why it had stopped.
func Clear(session string) {
	data := readStuck(session)
	if len(data) == 0 {
		return
	}
	if data["status"] != "stuck" {
		_ = os.Remove(stuckPath(session))
		return
	}
	data["status"] = "done"
	data["doneAt"] = nowFloat()
	writeStuck(session, data)
}

// Row is the row ready to print: none when the session never had trouble.
func Row(session string) map[string]any {
	data := readStuck(session)
	if len(data) == 0 {
		return map[string]any{"status": "none", "attempts": 0, "since": nil, "steps": []any{}}
	}
	if _, has := data["status"]; !has {
		data["status"] = "recovering"
	}
	if steps, isList := data["steps"].([]any); isList {
		data["attempts"] = len(steps)
	} else {
		data["attempts"] = 0
	}
	return data
}

// AgeS is how long the row has been open, in seconds.
func AgeS(data map[string]any) int {
	since, has := data["since"].(float64)
	if !has || since == 0 {
		return 0
	}
	end := nowFloat()
	if v, ok := data["stoppedAt"].(float64); ok && v != 0 {
		end = v
	} else if v, ok := data["doneAt"].(float64); ok && v != 0 {
		end = v
	}
	age := int(end - since)
	if age < 0 {
		return 0
	}
	return age
}

// Text renders one plain row: since when, how many tries, each step.
func Text(data map[string]any) string {
	status, _ := data["status"].(string)
	if status == "" {
		status = "none"
	}
	if status == "none" {
		return "No recovery was needed."
	}
	mark := map[string]string{
		"recovering": "still trying", "stuck": "STOPPED", "done": "recovered",
	}[status]
	if mark == "" {
		mark = status
	}
	attempts, _ := data["attempts"].(float64)
	head := fmt.Sprintf("%s for %ds, %d attempt(s)", mark, AgeS(data), int(attempts))
	if why, has := data["why"].(string); has && why != "" {
		head += " — " + why
	}
	lines := []string{head}
	steps, _ := data["steps"].([]any)
	if len(steps) > 12 {
		steps = steps[len(steps)-12:]
	}
	for _, raw := range steps {
		step, isMap := raw.(map[string]any)
		if !isMap {
			continue
		}
		at, _ := step["t"].(float64)
		when := time.Unix(int64(at), 0).Format("15:04:05")
		okFlag := true
		if b, isBool := step["ok"].(bool); isBool {
			okFlag = b
		}
		okText := "ok"
		if !okFlag {
			okText = "failed"
		}
		what, _ := step["what"].(string)
		line := fmt.Sprintf("  %s  %s  %s", when, what, okText)
		if detail, isStr := step["detail"].(string); isStr && detail != "" {
			line += " (" + detail + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
