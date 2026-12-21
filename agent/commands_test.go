package agent

import (
	"strings"
	"testing"
)

func TestParseSlashWhitespace(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantName string
		wantArg  string
		wantOK   bool
	}{
		{name: "space separated", input: "/plan build feature", wantName: "/plan", wantArg: "build feature", wantOK: true},
		{name: "newline separated", input: "/plan\ntask", wantName: "/plan", wantArg: "task", wantOK: true},
		{name: "tab separated", input: "/goal\tclear", wantName: "/goal", wantArg: "clear", wantOK: true},
		{name: "crlf and multiline arg", input: " \t/PLAN\r\n  step 1\nstep 2  ", wantName: "/plan", wantArg: "step 1\nstep 2", wantOK: true},
		{name: "bare slash", input: "/", wantOK: false},
		{name: "slash with spaces only", input: "/   \t\n", wantOK: false},
		{name: "plain text", input: "hello world", wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotArg, gotOK := parseSlash(tc.input)
			if gotOK != tc.wantOK || gotName != tc.wantName || gotArg != tc.wantArg {
				t.Fatalf("parseSlash(%q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.input, gotName, gotArg, gotOK, tc.wantName, tc.wantArg, tc.wantOK)
			}
		})
	}
}

func TestDefaultCommandsHandleAllBranches(t *testing.T) {
	var cmds defaultCommands

	t.Run("non-slash and bare slash pass through", func(t *testing.T) {
		for _, in := range []string{"hello", "/", "/   \t\n", "/unknown arg"} {
			if got := cmds.Handle(in, "build", nil, nil, "", nil); got != nil {
				t.Fatalf("Handle(%q) = %+v, want nil", in, got)
			}
		}
	})

	t.Run("/help", func(t *testing.T) {
		res := cmds.Handle("/help", "build", nil, nil, "", nil)
		if res == nil || res.Handled != "/help" || !strings.Contains(res.Reply, "The commands this session understands:") {
			t.Fatalf("/help = %+v", res)
		}
		for _, spec := range commandSpecs {
			if !strings.Contains(res.Reply, "/"+spec.name) {
				t.Fatalf("/help missing /%s: %s", spec.name, res.Reply)
			}
		}
	})

	t.Run("/read and /build", func(t *testing.T) {
		var switched []string
		sw := func(m string) { switched = append(switched, m) }

		res := cmds.Handle("/read", "build", sw, nil, "", nil)
		if res == nil || res.Handled != "/read" || !strings.Contains(res.Reply, "Read only") {
			t.Fatalf("/read = %+v", res)
		}
		res = cmds.Handle("/build", "read", sw, nil, "", nil)
		if res == nil || res.Handled != "/build" || !strings.Contains(res.Reply, "Build") {
			t.Fatalf("/build = %+v", res)
		}
		if strings.Join(switched, ",") != "read,build" {
			t.Fatalf("switched = %v, want [read build]", switched)
		}
		// Extra argument rejected without switching.
		res = cmds.Handle("/read\textra", "build", sw, nil, "", nil)
		if res == nil || !strings.Contains(res.Reply, "takes no arguments") || !strings.Contains(res.Reply, "extra") {
			t.Fatalf("/read extra = %+v", res)
		}
		if len(switched) != 2 {
			t.Fatalf("unexpected switch on /read extra: %v", switched)
		}
	})

	t.Run("/goal show set and clear", func(t *testing.T) {
		// Show when empty.
		res := cmds.Handle("/goal", "build", nil, nil, "", nil)
		if res == nil || !strings.Contains(res.Reply, "no standing goal") {
			t.Fatalf("/goal empty = %+v", res)
		}
		// Show when set.
		res = cmds.Handle("/goal", "build", nil, nil, "ship v1", nil)
		if res == nil || !strings.Contains(res.Reply, "ship v1") {
			t.Fatalf("/goal show = %+v", res)
		}
		// Clear when empty.
		res = cmds.Handle("/goal\tclear", "build", nil, nil, "", nil)
		if res == nil || !strings.Contains(res.Reply, "no goal to clear") {
			t.Fatalf("/goal clear empty = %+v", res)
		}
		// Set goal.
		var saved string
		setGoal := func(g string) { saved = g }
		res = cmds.Handle("/goal\nkeep tests green", "build", nil, nil, "", setGoal)
		if res == nil || saved != "keep tests green" || !strings.Contains(res.Reply, "keep tests green") {
			t.Fatalf("/goal set = %+v, saved=%q", res, saved)
		}
		// Clear when set.
		res = cmds.Handle("/goal\tCLEAR", "build", nil, nil, "keep tests green", setGoal)
		if res == nil || saved != "" || !strings.Contains(res.Reply, "goal cleared") {
			t.Fatalf("/goal clear = %+v, saved=%q", res, saved)
		}
	})

	t.Run("/status", func(t *testing.T) {
		statusFn := func() string { return "_(build mode · bridge awake · no chat open yet)_" }
		res := cmds.Handle("/status", "build", nil, statusFn, "", nil)
		if res == nil || res.Reply != "_(build mode · bridge awake · no chat open yet)_" {
			t.Fatalf("/status = %+v", res)
		}
		res = cmds.Handle("/status", "build", nil, statusFn, "fix bugs", nil)
		if res == nil || res.Reply != "_(build mode · bridge awake · no chat open yet · goal: fix bugs)_" {
			t.Fatalf("/status with goal = %+v", res)
		}
	})

	t.Run("/compact", func(t *testing.T) {
		res := cmds.Handle("/compact", "build", nil, nil, "", nil)
		if res == nil || !res.Compact || res.Handled != "/compact" {
			t.Fatalf("/compact = %+v", res)
		}
		res = cmds.Handle("/compact\tnow", "build", nil, nil, "", nil)
		if res == nil || res.Compact || !strings.Contains(res.Reply, "takes no arguments") {
			t.Fatalf("/compact extra = %+v", res)
		}
	})

	t.Run("/plan", func(t *testing.T) {
		res := cmds.Handle("/plan", "build", nil, nil, "", nil)
		if res == nil || res.Prompt != "" || !strings.Contains(res.Reply, "tell me what to plan") {
			t.Fatalf("/plan empty = %+v", res)
		}
		res = cmds.Handle("/plan\nrefactor parser", "build", nil, nil, "", nil)
		if res == nil || res.Handled != "/plan" || res.Prompt != planPrefix+"refactor parser" {
			t.Fatalf("/plan task = %+v", res)
		}
	})
}
