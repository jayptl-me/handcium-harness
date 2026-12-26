package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/loop"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// turnV2 runs one protocol 2 turn and returns the reply and the updates sent.
func turnV2(t *testing.T, run func(loop.Options) (loop.Result, error)) (reply *rpcMsg, updates []map[string]any) {
	t.Helper()
	srv, buf := stubServer(t)
	srv.LoopRun = func(_ context.Context, _ loop.Conv, _ string, opts loop.Options) (loop.Result, error) {
		return run(opts)
	}
	srv.HandleLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2,"clientCapabilities":{}}}`)
	srv.HandleLine(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/tmp/proj"}}`)
	id := findID(decodeLines(t, buf), 2).Result["sessionId"].(string)
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "session/prompt", "params": map[string]any{
		"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": "hi there"}}}})
	srv.HandleLine(string(line))
	for end := time.Now().Add(5 * time.Second); !strings.Contains(buf.String(), `"state":"idle"`); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the turn never reported idle:\n%s", buf.String())
		}
	}
	msgs := decodeLines(t, buf)
	for _, m := range msgs {
		if u, ok := m.Params["update"].(map[string]any); ok {
			updates = append(updates, u)
		}
	}
	return findID(msgs, 5), updates
}

// T3 Code waited for ever on every turn: protocol 2 counts a prompt as accepted
// only when its message comes back under the id the response named.
func TestProtocol2AcknowledgesThePromptAndAnswersOnce(t *testing.T) {
	reply, updates := turnV2(t, func(o loop.Options) (loop.Result, error) {
		o.Progress("Ans")
		o.Progress("still waiting: 15s elapsed, the page has not changed")
		o.Progress("Answer, as the page draws it")
		return loop.Result{Outcome: "completed", Text: "**Answer**"}, nil
	})
	want, _ := reply.Result["messageId"].(string)
	order, answer := []string{}, ""
	for _, u := range updates {
		switch u["sessionUpdate"] {
		case "user_message":
			if want == "" || u["messageId"] != want {
				t.Fatalf("echo id = %v, the response named %q", u["messageId"], want)
			}
			if c, _ := json.Marshal(u["content"]); !strings.Contains(string(c), "hi there") {
				t.Fatalf("echo content = %s", c)
			}
			order = append(order, "echo")
		case "state_update":
			order = append(order, u["state"].(string))
			if u["state"] == "idle" && u["stopReason"] != "end_turn" {
				t.Fatalf("idle = %v, want end_turn", u)
			}
		case "agent_message_chunk":
			answer += u["content"].(map[string]any)["text"].(string)
		}
	}
	if got := strings.Join(order, " "); got != "echo running idle" {
		t.Fatalf("order = %q", got)
	}
	if answer != "**Answer**" {
		t.Fatalf("answer = %q, want the record's text once and nothing else", answer)
	}
}

func TestProtocol2ReportsAFailedTurnAsFailed(t *testing.T) {
	for name, run := range map[string]func(loop.Options) (loop.Result, error){
		"error":     func(loop.Options) (loop.Result, error) { return loop.Result{}, errors.New("key file missing") },
		"no answer": func(loop.Options) (loop.Result, error) { return loop.Result{Outcome: "stalled"}, nil },
		"limit": func(loop.Options) (loop.Result, error) {
			return loop.Result{Outcome: "completed", Text: "You have hit your limit. Resets at 5:40 AM.", Limit: true}, nil
		},
		"asleep": func(loop.Options) (loop.Result, error) { return loop.Result{Outcome: "bridge_asleep"}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			_, updates := turnV2(t, run)
			last := updates[len(updates)-1]
			failure, _ := last["error"].(map[string]any)
			if last["stopReason"] != "error" || failure["message"] == "" || failure["message"] == nil {
				t.Fatalf("last update = %v, want an error with its reason", last)
			}
		})
	}
}

// A finished thread leaves nothing in the account's side list.
func TestFinishedThreadsLeaveNoChatBehind(t *testing.T) {
	setup := func(t *testing.T) (*Server, *turn.Conversation, *[]string) {
		srv, _ := stubServer(t)
		srv.ResolveSite, srv.OpenConv = nil, nil
		deleted := &[]string{}
		page := func(id int) turn.Tab {
			return &deleteTab{fakeDriverTab: fakeDriverTab{id: id, url: "https://claude.ai/new"}, deleted: deleted}
		}
		srv.Driver = &fakeDriver{attachFn: func(_ context.Context, id int) (turn.Tab, error) { return page(id), nil }}
		return srv, &turn.Conversation{Site: sites.Claude, Tab: page(7)}, deleted
	}
	own := func(id, profile string) map[string]any {
		return map[string]any{"site": "claude", "tabId": 7.0, "touchedAt": nowUnix(), "madeChats": []any{
			map[string]any{"id": id, "site": "claude", "profile": profile, "sent": "our first words", "openedAt": nowUnix()}}}
	}

	t.Run("closed", func(t *testing.T) {
		for _, keep := range []string{"", "1"} {
			srv, _, deleted := setup(t)
			t.Setenv("HANDCIUM_KEEP_CHATS", keep)
			srv.stateUpdate("s", own("aaaa1111", ""), nil)
			srv.HandleLine(`{"jsonrpc":"2.0","id":9,"method":"session/close","params":{"sessionId":"s"}}`)
			for end := time.Now().Add(3 * time.Second); entryOf(srv.loadState(), "s") != nil && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
			if (len(*deleted) == 1) != (keep == "") {
				t.Fatalf("keep=%q: deleted %v", keep, *deleted)
			}
		}
	})

	t.Run("forgotten for a day, same account only", func(t *testing.T) {
		srv, conv, deleted := setup(t)
		t.Setenv("HANDCIUM_TARGET_PROFILE", "Personal")
		for id, e := range map[string]map[string]any{
			"old": own("aaaa1111", "Personal"), "other-account": own("bbbb2222", "Professional"), "fresh": own("cccc3333", "Personal")} {
			if id != "fresh" {
				e["touchedAt"] = nowUnix() - 25*3600
			}
			srv.stateUpdate(id, e, nil)
		}
		srv.sweepStaleChats(context.Background(), "me", conv)
		if strings.Join(*deleted, " ") != "aaaa1111" {
			t.Fatalf("deleted %v, want only the old chat of this account", *deleted)
		}
	})
}
