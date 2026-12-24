package hands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ownerTestEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HANDCIUM_STATE_PATH", filepath.Join(dir, "state.json"))
	t.Setenv("HANDCIUM_ALLOW_PATH", filepath.Join(dir, "allow.json"))
	t.Setenv("HANDCIUM_RELATED_PATH", filepath.Join(dir, "related.json"))
	return dir
}

func ownerCtx(owner, dir, sessionID string) context.Context {
	return withOwner(WithContext(context.Background(), dir, sessionID), owner)
}

func TestOwnersIsolateJobs(t *testing.T) {
	withMode(t, "safe")
	ownerTestEnv(t)
	dirA := t.TempDir()
	dirB := t.TempDir()
	ctxA := ownerCtx("login-a", dirA, "sess-owner")
	ctxB := ownerCtx("login-b", dirB, "sess-owner")

	runA := RunOnce(ctxA, "printf 'SECRET-JOB-A\\n'; sleep 0.3", 0.005, true, nil)
	jobA, _ := runA["job"].(string)
	if runA["ok"] != true || jobA == "" {
		t.Fatalf("owner A job = %v, want a job", runA)
	}
	runB := RunOnce(ctxB, "printf 'SECRET-JOB-B\\n'; sleep 0.3", 0.005, true, nil)
	jobB, _ := runB["job"].(string)
	if runB["ok"] != true || jobB == "" {
		t.Fatalf("owner B job = %v, want a job", runB)
	}

	// B asking for A's job is refused as not yours and sees none of its content.
	refused := JobOutput(ctxB, jobA, 100)
	refusedRaw, _ := json.Marshal(refused)
	if refused["ok"] != false || !strings.Contains(string(refusedRaw), "not yours") {
		t.Fatalf("B job_output(A) = %v, want not yours refusal", refused)
	}
	for _, leak := range []string{"SECRET-JOB-A", dirA} {
		if strings.Contains(string(refusedRaw), leak) {
			t.Fatalf("B refusal leaked %q: %s", leak, refusedRaw)
		}
	}

	// A still reads its own output.
	deadline := time.Now().Add(5 * time.Second)
	for {
		out := JobOutput(ctxA, jobA, 100)
		if out["ok"] != true {
			t.Fatalf("A job_output(A) = %v, want ok", out)
		}
		if strings.Contains(strings.TrimSpace(out["output"].(string)), "SECRET-JOB-A") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("A never saw own job output: %v", out)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A asking for B's job is refused the same way.
	refusedA := JobOutput(ctxA, jobB, 100)
	refusedARaw, _ := json.Marshal(refusedA)
	if refusedA["ok"] != false || !strings.Contains(string(refusedARaw), "not yours") {
		t.Fatalf("A job_output(B) = %v, want not yours refusal", refusedA)
	}
	for _, leak := range []string{"SECRET-JOB-B", dirB} {
		if strings.Contains(string(refusedARaw), leak) {
			t.Fatalf("A refusal leaked %q: %s", leak, refusedARaw)
		}
	}

	// A job that never existed still reports unknown, not another owner's job.
	unknown := JobOutput(ctxA, "job_nope", 10)
	unknownRaw, _ := json.Marshal(unknown)
	if unknown["ok"] != false || strings.Contains(string(unknownRaw), "not yours") || !strings.Contains(string(unknownRaw), "unknown job") {
		t.Fatalf("JobOutput(unknown) = %v, want unknown job", unknown)
	}
}

func TestOwnersIsolateSteps(t *testing.T) {
	withMode(t, "safe")
	ownerTestEnv(t)
	dirA := t.TempDir()
	dirB := t.TempDir()
	ctxA := ownerCtx("login-a", dirA, "sess-owner")
	ctxB := ownerCtx("login-b", dirB, "sess-owner")

	resA, err := StepForYou(ctxA, "echo SECRET-STEP-A", "", "expect-A-SECRET", "why A")
	if err != nil || resA["ok"] != true {
		t.Fatalf("A step_for_you = %v err %v", resA, err)
	}
	idA, _ := resA["id"].(string)
	if idA == "" {
		t.Fatalf("A step has no id: %v", resA)
	}
	resB, err := StepForYou(ctxB, "echo SECRET-STEP-B", "", "expect-B-SECRET", "why B")
	if err != nil || resB["ok"] != true {
		t.Fatalf("B step_for_you = %v err %v", resB, err)
	}
	idB, _ := resB["id"].(string)
	if idB == "" || idA == idB {
		t.Fatalf("step ids A=%q B=%q, want two distinct ids", idA, idB)
	}

	// Step records are stamped with the caller's owner.
	var recordA map[string]any
	dataA, err := os.ReadFile(filepath.Join(stepsDir(), idA+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(dataA, &recordA); err != nil {
		t.Fatal(err)
	}
	if recordA["owner"] != "login-a" {
		t.Fatalf("A step record owner = %v, want login-a", recordA["owner"])
	}

	// A's waiting list contains A's step only, with none of B's text.
	waitA := WaitingSteps(ctxA)
	waitARaw, _ := json.Marshal(waitA)
	if waitA["count"] != 1 || !strings.Contains(string(waitARaw), idA) {
		t.Fatalf("A waiting_steps = %s, want only %s", waitARaw, idA)
	}
	for _, leak := range []string{idB, "SECRET-STEP-B", "expect-B-SECRET", "login-b"} {
		if strings.Contains(string(waitARaw), leak) {
			t.Fatalf("A waiting_steps leaked %q: %s", leak, waitARaw)
		}
	}

	// B's waiting list contains B's step only, with none of A's text.
	waitB := WaitingSteps(ctxB)
	waitBRaw, _ := json.Marshal(waitB)
	if waitB["count"] != 1 || !strings.Contains(string(waitBRaw), idB) {
		t.Fatalf("B waiting_steps = %s, want only %s", waitBRaw, idB)
	}
	for _, leak := range []string{idA, "SECRET-STEP-A", "expect-A-SECRET", "login-a"} {
		if strings.Contains(string(waitBRaw), leak) {
			t.Fatalf("B waiting_steps leaked %q: %s", leak, waitBRaw)
		}
	}

	// A cannot mark B's step done or failed, and gets no B content back.
	for _, failed := range []bool{false, true} {
		refused := StepDone(ctxA, idB, "A tampered with B", failed)
		refusedRaw, _ := json.Marshal(refused)
		if refused["ok"] != false || !strings.Contains(string(refusedRaw), "not yours") {
			t.Fatalf("A step_done(B, failed=%v) = %v, want not yours refusal", failed, refused)
		}
		for _, leak := range []string{"SECRET-STEP-B", "expect-B-SECRET", "login-b"} {
			if strings.Contains(string(refusedRaw), leak) {
				t.Fatalf("A step_done refusal leaked %q: %s", leak, refusedRaw)
			}
		}
	}
	// B's step is untouched on disk.
	var recordB map[string]any
	dataB, err := os.ReadFile(filepath.Join(stepsDir(), idB+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(dataB, &recordB); err != nil {
		t.Fatal(err)
	}
	if recordB["status"] != "waiting" || recordB["result"] != "" || recordB["owner"] != "login-b" {
		t.Fatalf("B step changed after A refusal: %v", recordB)
	}

	// B cannot mark A's step either.
	refusedB := StepDone(ctxB, idA, "B tampered with A", false)
	if refusedB["ok"] != false || !strings.Contains(jsonString(refusedB), "not yours") {
		t.Fatalf("B step_done(A) = %v, want not yours refusal", refusedB)
	}

	// A marks its own step done; B's is still waiting for B.
	doneA := StepDone(ctxA, idA, "saw A", false)
	if doneA["ok"] != true {
		t.Fatalf("A step_done(A) = %v, want ok", doneA)
	}
	if WaitingSteps(ctxA)["count"] != 0 {
		t.Fatalf("A still has waiting steps after marking own done: %v", WaitingSteps(ctxA))
	}
	if WaitingSteps(ctxB)["count"] != 1 {
		t.Fatalf("B waiting steps changed after A marked its own: %v", WaitingSteps(ctxB))
	}
	doneB := StepDone(ctxB, idB, "saw B", false)
	if doneB["ok"] != true {
		t.Fatalf("B step_done(B) = %v, want ok", doneB)
	}
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestOwnersKeepOwnWorkingFolderAndGrants(t *testing.T) {
	withMode(t, "safe")
	ownerTestEnv(t)
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirA, "id.txt"), []byte("project-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "id.txt"), []byte("project-B"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctxA := ownerCtx("login-a", dirA, "sess-owner")
	ctxB := ownerCtx("login-b", dirB, "sess-owner")

	realA, _ := realPath(dirA)
	realB, _ := realPath(dirB)
	if wd, err := WorkingDir(ctxA); err != nil || wd != realA {
		t.Fatalf("A working dir = %q err %v, want %q", wd, err, realA)
	}
	if wd, err := WorkingDir(ctxB); err != nil || wd != realB {
		t.Fatalf("B working dir = %q err %v, want %q", wd, err, realB)
	}
	if ctxSession(ctxA) != "sess-owner:login-a" || ctxSession(ctxB) != "sess-owner:login-b" {
		t.Fatalf("owner sessions A=%q B=%q, want per-owner ids", ctxSession(ctxA), ctxSession(ctxB))
	}

	// Each owner reads its own folder and gets the other folder refused.
	resA, err := CallTool(ctxA, "read_file", map[string]any{"path": "id.txt"}, true)
	if err != nil || resA["ok"] != true || !strings.Contains(jsonString(resA), "project-A") || strings.Contains(jsonString(resA), "project-B") {
		t.Fatalf("A read_file(id.txt) = %v err %v, want project-A", resA, err)
	}
	resB, err := CallTool(ctxB, "read_file", map[string]any{"path": "id.txt"}, true)
	if err != nil || resB["ok"] != true || !strings.Contains(jsonString(resB), "project-B") || strings.Contains(jsonString(resB), "project-A") {
		t.Fatalf("B read_file(id.txt) = %v err %v, want project-B", resB, err)
	}
	cross, err := CallTool(ctxA, "read_file", map[string]any{"path": filepath.Join(dirB, "id.txt")}, true)
	if err != nil || cross["ok"] != false || strings.Contains(jsonString(cross), "project-B") {
		t.Fatalf("A cross-folder read = %v err %v, want refused without content", cross, err)
	}

	// Per-owner grants: A's grant is for A in dirA only, B's for B in dirB only.
	if code := AllowMain(context.Background(), []string{"--session", "sess-owner:login-a", "--cwd", dirA, "--minutes", "15", "--write"}); code != 0 {
		t.Fatalf("AllowMain(A) = %d", code)
	}
	if code := AllowMain(context.Background(), []string{"--session", "sess-owner:login-b", "--cwd", dirB, "--minutes", "15", "--write"}); code != 0 {
		t.Fatalf("AllowMain(B) = %d", code)
	}
	if g := AllowGrants(ctxA); !g["write"] || g["run"] {
		t.Fatalf("AllowGrants(A) = %v, want write only", g)
	}
	if g := AllowGrants(ctxB); !g["write"] || g["run"] {
		t.Fatalf("AllowGrants(B) = %v, want write only", g)
	}

	// B in A's folder does not inherit A's grant or folder.
	ctxBinA := ownerCtx("login-b", dirA, "sess-owner")
	if g := AllowGrants(ctxBinA); g != nil {
		t.Fatalf("B in A folder got grants %v, want nil", g)
	}
	refused, err := CallTool(ctxBinA, "write_file", map[string]any{"path": "b-in-a.txt", "content": "nope"}, true)
	if err != nil || refused["ok"] != false || refused["needs_human"] != true {
		t.Fatalf("B write in A folder = %v err %v, want needs_human refusal", refused, err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "b-in-a.txt")); !os.IsNotExist(err) {
		t.Fatalf("B wrote into A's folder: %v", err)
	}
	// A in B's folder does not inherit B's grant either.
	ctxAinB := ownerCtx("login-a", dirB, "sess-owner")
	if g := AllowGrants(ctxAinB); g != nil {
		t.Fatalf("A in B folder got grants %v, want nil", g)
	}

	// A writes in dirA; B writes in dirB; each lands only in its own folder.
	writeA, err := CallTool(ctxA, "write_file", map[string]any{"path": "a.txt", "content": "owned-by-A"}, true)
	if err != nil || writeA["ok"] != true {
		t.Fatalf("A write_file = %v err %v, want ok", writeA, err)
	}
	writeB, err := CallTool(ctxB, "write_file", map[string]any{"path": "b.txt", "content": "owned-by-B"}, true)
	if err != nil || writeB["ok"] != true {
		t.Fatalf("B write_file = %v err %v, want ok", writeB, err)
	}
	if data, err := os.ReadFile(filepath.Join(dirA, "a.txt")); err != nil || string(data) != "owned-by-A" {
		t.Fatalf("dirA/a.txt = %q err %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("A's write landed in B's folder: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dirB, "b.txt")); err != nil || string(data) != "owned-by-B" {
		t.Fatalf("dirB/b.txt = %q err %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("B's write landed in A's folder: %v", err)
	}

	// Related folders are owner-scoped too: A adds one, B cannot read it.
	sibling := t.TempDir()
	if err := os.WriteFile(filepath.Join(sibling, "spec.txt"), []byte("related-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if add := AddRelatedFolder(ctxA, sibling, "spec"); add["ok"] != true {
		t.Fatalf("A AddRelatedFolder = %v, want ok", add)
	}
	if r, err := CallTool(ctxA, "read_file", map[string]any{"path": filepath.Join(sibling, "spec.txt")}, true); err != nil || r["ok"] != true {
		t.Fatalf("A related read = %v err %v, want ok", r, err)
	}
	if r, err := CallTool(ctxB, "read_file", map[string]any{"path": filepath.Join(sibling, "spec.txt")}, true); err != nil || r["ok"] != false || strings.Contains(jsonString(r), "related-secret") {
		t.Fatalf("B related read = %v err %v, want refused without content", r, err)
	}
}

// TestBaseDoorGrantAppliesToApprovedOwner documents the deliberate exception:
// `web on` writes one grant under the door's base session, and every approved
// OAuth owner of that door may use it. Per-owner grants never cross owners.
func TestBaseDoorGrantAppliesToApprovedOwner(t *testing.T) {
	withMode(t, "safe")
	ownerTestEnv(t)
	dir := t.TempDir()
	if code := AllowMain(context.Background(), []string{"--session", "hands-http", "--cwd", dir, "--minutes", "15", "--write", "--run"}); code != 0 {
		t.Fatalf("AllowMain(base) = %d", code)
	}
	ctxA := ownerCtx("login-a", dir, "hands-http")
	ctxB := ownerCtx("login-b", dir, "hands-http")
	if ctxSession(ctxA) != "hands-http:login-a" || ctxSession(ctxB) != "hands-http:login-b" {
		t.Fatalf("sessions A=%q B=%q, want owner-scoped", ctxSession(ctxA), ctxSession(ctxB))
	}
	for name, ctx := range map[string]context.Context{"A": ctxA, "B": ctxB} {
		g := AllowGrants(ctx)
		if !g["write"] || !g["run"] {
			t.Fatalf("owner %s grants = %v, want base door grant write+run", name, g)
		}
	}
}

// TestLocalStdioOwnerlessPathKeepsPlainSessionAndRecord pins the local stdio
// path: no OAuth owner means the plain session ID, no owner stamp on steps and
// the same single-owner behaviour as before.
func TestLocalStdioOwnerlessPathKeepsPlainSessionAndRecord(t *testing.T) {
	withMode(t, "safe")
	ctx, dir := testCtx(t)
	if got := ctxSession(ctx); got != "sess-test" {
		t.Fatalf("ownerless ctxSession = %q, want sess-test", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "id.txt"), []byte("local-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := CallTool(ctx, "read_file", map[string]any{"path": "id.txt"}, true)
	if err != nil || res["ok"] != true || !strings.Contains(jsonString(res), "local-file") {
		t.Fatalf("local read_file = %v err %v", res, err)
	}
	step, err := StepForYou(ctx, "echo hi", "", "hi shows", "")
	if err != nil || step["ok"] != true {
		t.Fatalf("local step_for_you = %v err %v", step, err)
	}
	record, _ := step["step"].(map[string]any)
	if _, has := record["owner"]; has {
		t.Fatalf("local stdio step must keep old record shape without owner: %v", record)
	}
	if WaitingSteps(ctx)["count"] != 1 {
		t.Fatalf("local waiting_steps = %v, want 1", WaitingSteps(ctx))
	}
	id, _ := step["id"].(string)
	if done := StepDone(ctx, id, "done locally", false); done["ok"] != true {
		t.Fatalf("local step_done = %v, want ok", done)
	}
	run := RunOnce(ctx, "printf 'local-job\\n'", 5, true, nil)
	if run["ok"] != true || !strings.Contains(jsonString(run), "local-job") {
		t.Fatalf("local run = %v, want output", run)
	}
}
