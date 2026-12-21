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

	add(srv, bound, "read_file", "Read a text file in the session's project, or in a related folder, with line numbers.",
		func(ctx context.Context, in readFileIn) (map[string]any, error) {
			return CallTool(ctx, "read_file", toArgs(in), true)
		})
	add(srv, bound, "write_file", "Write a text file in the session's project, creating folders as needed.",
		func(ctx context.Context, in writeFileIn) (map[string]any, error) {
			return CallTool(ctx, "write_file", toArgs(in), true)
		})
	add(srv, bound, "edit_file", "Replace one exact piece of text in a file, leaving the rest untouched. Copy the old text from read_file exactly, whitespace included. Use this rather than write_file for a change to an existing file.",
		func(ctx context.Context, in editFileIn) (map[string]any, error) {
			return CallTool(ctx, "edit_file", toArgs(in), true)
		})
	add(srv, bound, "list_dir", "List a directory in the session's project or a related folder.",
		func(ctx context.Context, in listDirIn) (map[string]any, error) {
			return CallTool(ctx, "list_dir", toArgs(in), true)
		})
	add(srv, bound, "run_command", "Run a shell command in the project root. Hard cap 100 seconds; if it is still running after that it becomes a background job and you get a job_id to poll with job_output. Never assume a command succeeded: read its exit_code and output.",
		func(ctx context.Context, in runCommandIn) (map[string]any, error) {
			return CallTool(ctx, "run_command", toArgs(in), true)
		})
	add(srv, bound, "job_output", "Read the output of a background job started by run_command.",
		func(ctx context.Context, in jobOutputIn) (map[string]any, error) {
			return CallTool(ctx, "job_output", toArgs(in), true)
		})
	add(srv, bound, "box", "Run ONE command on a compute box from the configured box list (HANDCIUM_BOXES) instead of this machine. Use it for anything that builds, tests or installs. Allowed verbs are reads and builds only; nothing that deletes, escalates or pushes. Hard cap 100 seconds.",
		func(ctx context.Context, in boxIn) (map[string]any, error) {
			return CallTool(ctx, "box", toArgs(in), true)
		})
	add(srv, bound, "ask_t3", "Hand a job to the T3 session and end your turn. Use it when the job needs something you do not have: copying this project to a compute box, running the Godot import or a long build there, a git step, a file outside this folder. T3 does it and writes back in this chat; you then carry on.",
		func(ctx context.Context, in askT3In) (map[string]any, error) {
			return CallTool(ctx, "ask_t3", toArgs(in), true)
		})
	add(srv, bound, "git_status", "Read-only: git status for the project.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "git_status", toArgs(in), true)
		})
	add(srv, bound, "git_diff", "Read-only: git diff for the project or one path.",
		func(ctx context.Context, in gitDiffIn) (map[string]any, error) {
			return CallTool(ctx, "git_diff", toArgs(in), true)
		})
	add(srv, bound, "git_log", "Read-only: recent commits.",
		func(ctx context.Context, in gitLogIn) (map[string]any, error) {
			return CallTool(ctx, "git_log", toArgs(in), true)
		})
	add(srv, bound, "list_skills", "List the skill notes kept on this machine, one line each. Read-only.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "list_skills", toArgs(in), true)
		})
	add(srv, bound, "read_skill", "Read one skill note in full. Read-only, and always outside the project.",
		func(ctx context.Context, in readSkillIn) (map[string]any, error) {
			return CallTool(ctx, "read_skill", toArgs(in), true)
		})
	add(srv, bound, "why_stuck", "Why this thread's last turn stopped: since when, how many tries and every recovery step with its time. Read-only.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "why_stuck", toArgs(in), true)
		})
	add(srv, bound, "notify_phone", "Send one short line to the user's phone (their own bot). Outbound only, and capped per turn so it cannot become noise.",
		func(ctx context.Context, in notifyPhoneIn) (map[string]any, error) {
			return CallTool(ctx, "notify_phone", toArgs(in), true)
		})
	add(srv, bound, "add_related_folder", "Let this thread read one folder outside its project - a shared spec, a sibling repo, a design doc. Read-only: nothing here can be written or run in it. A parent of the project folder is refused.",
		func(ctx context.Context, in addRelatedIn) (map[string]any, error) {
			return CallTool(ctx, "add_related_folder", toArgs(in), true)
		})
	add(srv, bound, "related", "Read-only: the folders this thread may read outside its project.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "related", toArgs(in), true)
		})
	add(srv, bound, "drop_related_folder", "Remove one folder from this thread's related folders.",
		func(ctx context.Context, in dropRelatedIn) (map[string]any, error) {
			return CallTool(ctx, "drop_related_folder", toArgs(in), true)
		})
	add(srv, bound, "step_for_you", "Hand a step to the user that only a person may do — a sign-in, a key, a command on a machine the harness must not touch, a payment. Give the exact command, the folder and what they should see when it worked. It is NEVER run; it becomes a card and waits for them.",
		func(ctx context.Context, in stepForYouIn) (map[string]any, error) {
			return CallTool(ctx, "step_for_you", toArgs(in), true)
		})
	add(srv, bound, "step_done", "Mark a step from step_for_you done or failed, once the user says what happened.",
		func(ctx context.Context, in stepDoneIn) (map[string]any, error) {
			return CallTool(ctx, "step_done", toArgs(in), true)
		})
	add(srv, bound, "waiting_steps", "List the steps still waiting on the user. Read-only.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "waiting_steps", toArgs(in), true)
		})
	add(srv, bound, "spawn_lane", "Start a second chat on the same site, given one self-contained question. It works in its own tab with its own receipts; ask for its answer with lane_wait or lane_read. Up to 3 at once.",
		func(ctx context.Context, in spawnLaneIn) (map[string]any, error) {
			return CallTool(ctx, "spawn_lane", toArgs(in), true)
		})
	add(srv, bound, "lanes", "Read-only: every lane, what it was asked, and how it ended.",
		func(ctx context.Context, in emptyIn) (map[string]any, error) {
			return CallTool(ctx, "lanes", toArgs(in), true)
		})
	add(srv, bound, "lane_read", "Read-only: one lane's whole answer.",
		func(ctx context.Context, in laneReadIn) (map[string]any, error) {
			return CallTool(ctx, "lane_read", toArgs(in), true)
		})
	add(srv, bound, "lane_wait", "Wait for one lane to finish, then give its answer.",
		func(ctx context.Context, in laneWaitIn) (map[string]any, error) {
			return CallTool(ctx, "lane_wait", toArgs(in), true)
		})
	return srv, nil
}

// Serve runs the bound MCP server on stdio until ctx is done or stdin closes.
func Serve(ctx context.Context, cfg ServerConfig) error {
	srv, err := NewServer(cfg)
	if err != nil {
		return err
	}
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func add[In any](srv *mcp.Server, cfg ServerConfig, name, description string,
	fn func(ctx context.Context, in In) (map[string]any, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, map[string]any, error) {
			boundCtx := WithContext(ctx, cfg.CWD, cfg.SessionID)
			result, err := fn(boundCtx, in)
			if err != nil {
				msg := fmt.Sprintf("%s failed: %v", name, err)
				logLine(msg)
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
