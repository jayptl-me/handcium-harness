package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// deleteTab is a claude page that notes every chat it was asked to delete.
type deleteTab struct {
	fakeDriverTab
	refuse  string
	deleted *[]string
}

func (d *deleteTab) Eval(ctx context.Context, js string) (string, error) {
	if !strings.Contains(js, "'DELETE'") {
		return d.fakeDriverTab.Eval(ctx, js)
	}
	for _, id := range []string{"aaaa1111", "bbbb2222", "cccc3333"} {
		if strings.Contains(js, `"`+id+`"`) {
			if id == d.refuse {
				return `{"ok":false,"why":"that chat is older than this session"}`, nil
			}
			*d.deleted = append(*d.deleted, id)
		}
	}
	return `{"ok":true}`, nil
}

func TestDeleteOwnChatsTouchesOnlyChatsThisSessionOpened(t *testing.T) {
	setup := func(t *testing.T, refuse string) (*Server, *[]string) {
		srv, _ := stubServer(t)
		srv.ResolveSite, srv.OpenConv = nil, nil // the real sites and tab path
		deleted := &[]string{}
		tab := func(id int) turn.Tab {
			return &deleteTab{fakeDriverTab: fakeDriverTab{id: id, url: "https://claude.ai/new"}, refuse: refuse, deleted: deleted}
		}
		srv.Driver = &fakeDriver{
			attachFn: func(_ context.Context, id int) (turn.Tab, error) { return tab(id), nil },
			claimFn: func(_ context.Context, _ string, _ bool, win int) (turn.Tab, int, error) {
				return tab(7), win, nil
			}}
		srv.stateUpdate("s", map[string]any{"site": "claude"}, nil)
		return srv, deleted
	}
	chat := func(id string, opened time.Time) *turn.Conversation {
		return &turn.Conversation{Site: sites.Claude, OpenedAt: opened, FirstSent: "our first words",
			Tab: &fakeDriverTab{id: 7, url: "https://claude.ai/chat/" + id}}
	}

	t.Run("own chats go, a joined chat stays", func(t *testing.T) {
		srv, deleted := setup(t, "")
		srv.rememberChat("s", chat("aaaa1111", time.Now()))
		srv.rememberChat("s", chat("aaaa1111", time.Now())) // a second turn
		srv.rememberChat("s", chat("bbbb2222", time.Now()))
		srv.rememberChat("s", chat("cccc3333", time.Time{})) // joined, not opened
		got := srv.deleteOwnChats(context.Background(), "s")
		if strings.Join(*deleted, " ") != "aaaa1111 bbbb2222" || !strings.Contains(got, "2 web chat") {
			t.Fatalf("deleted %v, said %q", *deleted, got)
		}
		if again := srv.deleteOwnChats(context.Background(), "s"); !strings.Contains(again, "no web chat of its own") {
			t.Fatalf("second run said %q", again)
		}
	})

	t.Run("a refused chat is reported and kept on the list", func(t *testing.T) {
		srv, deleted := setup(t, "bbbb2222")
		srv.rememberChat("s", chat("aaaa1111", time.Now()))
		srv.rememberChat("s", chat("bbbb2222", time.Now()))
		got := srv.deleteOwnChats(context.Background(), "s")
		if len(*deleted) != 1 || !strings.Contains(got, "1 of 2") || !strings.Contains(got, "older than this session") {
			t.Fatalf("deleted %v, said %q", *deleted, got)
		}
		if left, _ := entryOf(srv.loadState(), "s")["madeChats"].([]any); len(left) != 1 {
			t.Fatalf("left on the list: %v, want the refused one", left)
		}
	})

	t.Run("another session's chats are out of reach", func(t *testing.T) {
		srv, deleted := setup(t, "")
		srv.stateUpdate("other", map[string]any{"site": "claude"}, nil)
		srv.rememberChat("other", chat("aaaa1111", time.Now()))
		if got := srv.deleteOwnChats(context.Background(), "s"); len(*deleted) != 0 || !strings.Contains(got, "no web chat") {
			t.Fatalf("deleted %v, said %q", *deleted, got)
		}
	})
}
