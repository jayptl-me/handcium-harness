package hands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServerConfig binds a hands MCP server process to one session ID and one
// canonical project directory.
type ServerConfig struct {
	SessionID string
	CWD       string
}

// ResolveServerConfig validates and canonicalizes a session ID and working
// directory for a bound hands server or grant command.
func ResolveServerConfig(sessionID, cwd string) (ServerConfig, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ServerConfig{}, fmt.Errorf("missing session ID: pass --session <id> or set HANDCIUM_SESSION_ID")
	}
	rawCWD := strings.TrimSpace(cwd)
	if rawCWD == "" {
		return ServerConfig{}, fmt.Errorf("missing working directory: pass --cwd <dir> or set HANDCIUM_CWD")
	}
	resolved, err := realPath(expandUser(rawCWD))
	if err != nil {
		return ServerConfig{}, fmt.Errorf("invalid working directory %q: %w", rawCWD, err)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return ServerConfig{}, fmt.Errorf("working directory %q does not exist: %w", rawCWD, err)
		}
		return ServerConfig{}, fmt.Errorf("working directory %q is not a directory: %w", rawCWD, err)
	}
	_ = root.Close()
	return ServerConfig{SessionID: sessionID, CWD: resolved}, nil
}

// NewServer builds the handcium-hands MCP server bound to cfg: the same tools, names
// and result shapes as Python's hand-rolled stdio server, on the official SDK.
// Each handler attaches WithContext(ctx, cfg.CWD, cfg.SessionID) and runs
// CallTool viaTunnel=true, so workspace confinement and tunnel grants apply.
// Differences the SDK owns: results also carry structuredContent (the same
// map), and a request missing a required argument is rejected by schema
// validation instead of arriving as an isError text.
func NewServer(cfg ServerConfig) (*mcp.Server, error) {
	bound, err := ResolveServerConfig(cfg.SessionID, cfg.CWD)
	if err != nil {
		return nil, err
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: ServerVersion}, nil)

	add(srv, bound, "read_file", "Read a text file.",
		toolAnn(true, false, false),
		func(ctx context.Context, in readFileIn) (map[string]any, error) {
			return CallTool(ctx, "read_file", toArgs(in), true)
		})
	add(srv, bound, "write_file", "Write a text file, creating folders.",
		toolAnn(false, true, false),
		func(ctx context.Context, in writeFileIn) (map[string]any, error) {
			return CallTool(ctx, "write_file", toArgs(in), true)
		})
	add(srv, bound, "edit_file", "Replace exact text in a file.",
		toolAnn(false, true, false),
		func(ctx context.Context, in editFileIn) (map[string]any, error) {
			return CallTool(ctx, "edit_file", toArgs(in), true)
		})
	add(srv, bound, "list_dir", "List a folder.",
		toolAnn(true, false, false),
		func(ctx context.Context, in listDirIn) (map[string]any, error) {
			return CallTool(ctx, "list_dir", toArgs(in), true)
		})
	add(srv, bound, "run_command", "Run a shell command; long ones become background jobs.",
		toolAnn(false, true, true),
		func(ctx context.Context, in runCommandIn) (map[string]any, error) {
			return CallTool(ctx, "run_command", toArgs(in), true)
		})
	add(srv, bound, "job_output", "Read a background job's output.",
		toolAnn(true, false, false),
		func(ctx context.Context, in jobOutputIn) (map[string]any, error) {
			return CallTool(ctx, "job_output", toArgs(in), true)
		})
	add(srv, bound, "box", "Run one command on a compute box.",
		toolAnn(false, true, true),
		func(ctx context.Context, in boxIn) (map[string]any, error) {
			return CallTool(ctx, "box", toArgs(in), true)
		})
	add(srv, bound, "git_status", "Git status.",
		toolAnn(true, false, false),
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "git_status", toArgs(in), true)
		})
	add(srv, bound, "git_diff", "Git diff.",
		toolAnn(true, false, false),
		func(ctx context.Context, in gitDiffIn) (map[string]any, error) {
			return CallTool(ctx, "git_diff", toArgs(in), true)
		})
	add(srv, bound, "git_log", "Recent git commits.",
		toolAnn(true, false, false),
		func(ctx context.Context, in gitLogIn) (map[string]any, error) {
			return CallTool(ctx, "git_log", toArgs(in), true)
		})
	add(srv, bound, "list_skills", "List skill notes.",
		toolAnn(true, false, false),
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "list_skills", toArgs(in), true)
		})
	add(srv, bound, "read_skill", "Read one skill note.",
		toolAnn(true, false, false),
		func(ctx context.Context, in readSkillIn) (map[string]any, error) {
			return CallTool(ctx, "read_skill", toArgs(in), true)
		})
	add(srv, bound, "why_stuck", "Why the last turn stopped.",
		toolAnn(true, false, false),
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "why_stuck", toArgs(in), true)
		})
	add(srv, bound, "related", "List extra read-only folders.",
		toolAnn(true, false, false),
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "related", toArgs(in), true)
		})
	add(srv, bound, "step_for_you", "Ask the user to run a step; never runs it.",
		toolAnn(false, false, false),
		func(ctx context.Context, in stepForYouIn) (map[string]any, error) {
			return CallTool(ctx, "step_for_you", toArgs(in), true)
		})
	add(srv, bound, "step_done", "Mark a user step done or failed.",
		toolAnn(false, false, false),
		func(ctx context.Context, in stepDoneIn) (map[string]any, error) {
			return CallTool(ctx, "step_done", toArgs(in), true)
		})
	add(srv, bound, "waiting_steps", "List waiting user steps.",
		toolAnn(true, false, false),
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "waiting_steps", toArgs(in), true)
		})
	if NotifySend != nil {
		add(srv, bound, "notify_phone", "Send one short line to the user's phone.",
			toolAnn(false, false, true),
			func(ctx context.Context, in notifyPhoneIn) (map[string]any, error) {
				return CallTool(ctx, "notify_phone", toArgs(in), true)
			})
	}
	if LanesImpl != nil {
		add(srv, bound, "spawn_lane", "Start a second chat for one self-contained question.",
			toolAnn(false, true, true),
			func(ctx context.Context, in spawnLaneIn) (map[string]any, error) {
				return CallTool(ctx, "spawn_lane", toArgs(in), true)
			})
		add(srv, bound, "lanes", "List lanes and how they ended.",
			toolAnn(true, false, false),
			func(ctx context.Context, in emptyIn) (map[string]any, error) {
				return CallTool(ctx, "lanes", toArgs(in), true)
			})
		add(srv, bound, "lane_read", "Read one lane's answer.",
			toolAnn(true, false, false),
			func(ctx context.Context, in laneReadIn) (map[string]any, error) {
				return CallTool(ctx, "lane_read", toArgs(in), true)
			})
		add(srv, bound, "lane_wait", "Wait for one lane, then return its answer.",
			toolAnn(true, false, false),
			func(ctx context.Context, in laneWaitIn) (map[string]any, error) {
				return CallTool(ctx, "lane_wait", toArgs(in), true)
			})
	}
	return srv, nil
}

// Serve runs the bound MCP server on stdio until ctx is done or stdin closes.
func Serve(ctx context.Context, cfg ServerConfig) error {
	srv, err := NewServer(cfg)
	if err != nil {
		return err
	}
	defer StopRunning()
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func toolAnn(readOnly, destructive, openWorld bool) *mcp.ToolAnnotations {
	d, o := destructive, openWorld
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    readOnly,
		DestructiveHint: &d,
		OpenWorldHint:   &o,
	}
}

func add[In any](srv *mcp.Server, cfg ServerConfig, name, description string,
	annotations *mcp.ToolAnnotations,
	fn func(ctx context.Context, in In) (map[string]any, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description, Annotations: annotations},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, map[string]any, error) {
			boundCtx := WithContext(ctx, cfg.CWD, cfg.SessionID)
			result, err := fn(boundCtx, in)
			if err != nil {
				logLine(fmt.Sprintf("%s failed reason=%s", name, reasonOfErr(err)))
				msg := fmt.Sprintf("%s failed: %v", name, err)
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: msg}},
					IsError: true,
				}, map[string]any{"ok": false, "error": err.Error()}, nil
			}
			ok, _ := result["ok"].(bool)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: Clip(jsonIndent(result))}},
				IsError: !ok,
			}, result, nil
		})
}

func jsonIndent(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	_ = enc.Encode(v)
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

func toArgs(in any) map[string]any {
	data, err := json.Marshal(in)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return map[string]any{}
	}
	return m
}

type emptyIn struct{}

type readFileIn struct {
	Path      string `json:"path" jsonschema:"Path relative to the project root"`
	StartLine *int   `json:"start_line,omitempty" jsonschema:"default 1"`
	MaxLines  *int   `json:"max_lines,omitempty" jsonschema:"default 2000"`
}

type writeFileIn struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type editFileIn struct {
	Path string `json:"path"`
	Old  string `json:"old" jsonschema:"The exact text to replace."`
	New  string `json:"new" jsonschema:"What it becomes."`
}

type listDirIn struct {
	Path *string `json:"path,omitempty" jsonschema:"default is the project root"`
}

type runCommandIn struct {
	Command string   `json:"command"`
	Timeout *float64 `json:"timeout_s,omitempty" jsonschema:"Seconds to wait before backgrounding. Max 100."`
}

type jobOutputIn struct {
	JobID     string `json:"job_id"`
	TailLines *int   `json:"tail_lines,omitempty" jsonschema:"default 400"`
}

type boxIn struct {
	Name    string  `json:"name" jsonschema:"Box name from the configured boxes (HANDCIUM_BOXES)."`
	Command *string `json:"command,omitempty" jsonschema:"The command e.g. godot --headless --import"`
	Action  *string `json:"action,omitempty" jsonschema:"sh runs the command and health checks the box"`
}

type askT3In struct {
	What   string  `json:"what" jsonschema:"One line naming the job"`
	Detail *string `json:"detail,omitempty" jsonschema:"Anything T3 needs to get it right the first time."`
}

type gitDiffIn struct {
	Path   *string `json:"path,omitempty"`
	Staged *bool   `json:"staged,omitempty"`
}

type gitLogIn struct {
	Limit *int `json:"limit,omitempty"`
}

type readSkillIn struct {
	Name     string `json:"name" jsonschema:"A folder name from list_skills."`
	MaxChars *int   `json:"max_chars,omitempty"`
}

type notifyPhoneIn struct {
	Text string  `json:"text" jsonschema:"The line itself. Short."`
	Why  *string `json:"why,omitempty" jsonschema:"One clause of context"`
}

type addRelatedIn struct {
	Path string  `json:"path" jsonschema:"The folder absolute or tilde-relative"`
	Why  *string `json:"why,omitempty" jsonschema:"One clause: what you need from it."`
}

type dropRelatedIn struct {
	Path string `json:"path"`
}

type stepForYouIn struct {
	Command string  `json:"command" jsonschema:"The exact command (or click) the user should perform."`
	Folder  *string `json:"folder,omitempty" jsonschema:"Where to run it. Defaults to the working folder."`
	Expect  string  `json:"expect" jsonschema:"What they should see when it worked. Required."`
	Why     *string `json:"why,omitempty" jsonschema:"Why this needs a human rather than a tool."`
}

type stepDoneIn struct {
	StepID string  `json:"step_id" jsonschema:"The id step_for_you returned."`
	Result *string `json:"result,omitempty" jsonschema:"What it printed or what they saw."`
	Failed *bool   `json:"failed,omitempty"`
}

type spawnLaneIn struct {
	Task string  `json:"task" jsonschema:"The whole question with everything it needs"`
	Site *string `json:"site,omitempty" jsonschema:"Leave empty for the default site."`
}

type laneReadIn struct {
	Lane string `json:"lane" jsonschema:"The lane id spawn_lane returned."`
}

type laneWaitIn struct {
	Lane    string   `json:"lane"`
	Timeout *float64 `json:"timeout_s,omitempty" jsonschema:"Seconds to wait before handing control back. Two minutes is the house limit; call again for longer."`
}
