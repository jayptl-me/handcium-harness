package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

const mine = "aaaa1111-0000"

// page is a small web chat: it knows the scripts by their names.
type page struct {
	sent, address  bool
	noAddress      bool
	refuse         bool
	answer         string
	never          bool
	deleteFails    int
	deleted        []string
	closed         bool
	onSent         func()
	noteWhenTyping string
	notes          string
}

func (p *page) ID() int                      { return 7 }
func (p *page) Close() error                 { p.closed = true; return nil }
func (p *page) Reload(context.Context) error { return nil }
func (p *page) CDP(context.Context, string, map[string]any) (any, error) {
	return map[string]any{}, nil
}
func (p *page) Eval(ctx context.Context, s string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	url := "https://site.test/"
	if p.sent && !p.noAddress {
		url += "c/" + mine
	}
	switch {
	case strings.HasPrefix(s, "SAMPLE"):
		n := 0
		text := ""
		if p.sent && !p.never {
			n, text = 1, p.answer
		}
		return fmt.Sprintf(`{"composer":true,"stop":%v,"assistants":%d,"still":9,"url":%q,"text":%q,"user":"x"}`, p.sent && p.never, n, url, text), nil
	case strings.HasPrefix(s, "TYPE"):
		files, _ := filepath.Glob(filepath.Join(p.notes, "*.json"))
		if len(files) == 1 {
			b, _ := os.ReadFile(files[0])
			p.noteWhenTyping = string(b)
		}
		if p.refuse {
			return `{"ok":false,"why":"no"}`, nil
		}
		var text string
		_ = json.Unmarshal([]byte(strings.TrimPrefix(s, "TYPE ")), &text)
		b, _ := json.Marshal(map[string]any{"ok": true, "draft": text})
		return string(b), nil
	case strings.HasPrefix(s, "SEND"):
		p.sent = true
		if p.onSent != nil {
			p.onSent()
		}
		return `{"ok":true}`, nil
	case strings.HasPrefix(s, "RECORD"):
		if !p.sent {
			return `{"ok":false}`, nil
		}
		return fmt.Sprintf(`{"ok":true,"messageId":"m1","text":%q,"status":"finished_successfully","done":%v,"busy":%v}`, p.answer, !p.never, p.never), nil
	case strings.HasPrefix(s, "DELETE"):
		if p.deleteFails > 0 {
			p.deleteFails--
			return `{"ok":false,"why":"delete 500"}`, nil
		}
		p.deleted = append(p.deleted, s)
		return `{"ok":true}`, nil
	}
	return `{}`, nil
}

type driver struct{ p *page }

func (d driver) EnsureWindow(context.Context) (int, error) { return 3, nil }
func (d driver) Claim(context.Context, string, bool, int) (turn.Tab, int, error) {
	return d.p, 3, nil
}
func (d driver) ActivateTab(context.Context, int) error        { return nil }
func (d driver) Attach(context.Context, int) (turn.Tab, error) { return d.p, nil }
func (d driver) CloseTab(context.Context, int) error           { return nil }
func (d driver) TidyWindows(context.Context) error             { return nil }

func setup(t *testing.T, p *page) (Options, *[]string) {
	t.Helper()
	a, b, c := cleanupTime, pause, tries
	one, pollers := 1, turn.BridgePollers
	turn.BridgePollers = func() *int { return &one }
	t.Setenv("HANDCIUM_RECEIPTS_DIR", t.TempDir())
	cleanupTime, pause, tries = 5*time.Second, time.Millisecond, 3
	t.Cleanup(func() { cleanupTime, pause, tries, turn.BridgePollers = a, b, c, pollers })
	p.notes = filepath.Join(t.TempDir(), "notes")
	logs := &[]string{}
	return Options{Driver: driver{p}, Profile: "Work", Question: "What is the capital of France?", Notes: p.notes, LimitS: 20,
		Site: &sites.Site{ID: "test", Home: "https://site.test/", ConvPattern: `/c/([0-9a-f-]{8,})`, Composer: "x",
			Sample: "SAMPLE", Type: "TYPE __TEXT__", Send: "SEND", Record: "RECORD", RecordKind: "rest", StatesCompletion: true,
			Delete: "DELETE __CHAT__ __SENT__ __AFTER__", LimitPatterns: []string{"reached .{0,40}limit"},
			DoneFunc: func(r map[string]any) bool { d, _ := r["done"].(bool); return d }},
		Log:   func(f string, a ...any) { *logs = append(*logs, fmt.Sprintf(f, a...)) },
		Alive: func(pid int) bool { return pid == 1 }}, logs
}

func left(t *testing.T, dir string) int {
	t.Helper()
	f, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	return len(f)
}

func TestAnswerComesAndTheChatGoes(t *testing.T) {
	p := &page{answer: "Paris [source](https://example.com)"}
	o, _ := setup(t, p)
	got, err := Run(context.Background(), o)
	if err != nil || !strings.Contains(got.Text, "Paris") {
		t.Fatalf("got %+v, %v", got, err)
	}
	if len(p.deleted) != 1 || !strings.Contains(p.deleted[0], mine) || !strings.Contains(p.deleted[0], "capital of France") {
		t.Fatalf("deleted %v", p.deleted)
	}
	if !p.closed || left(t, o.Notes) != 0 {
		t.Fatalf("closed %v, notes left %d", p.closed, left(t, o.Notes))
	}
	if !strings.Contains(p.noteWhenTyping, "capital of France") {
		t.Fatal("nothing was noted before the question was typed")
	}
}

func TestCutOffInTheMiddleStillDeletes(t *testing.T) {
	p := &page{never: true}
	o, _ := setup(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	p.onSent = func() { time.AfterFunc(300*time.Millisecond, cancel) }
	_, err := Run(ctx, o)
	if err == nil || !strings.Contains(err.Error(), "cut off") || errors.Is(err, ErrLeft) {
		t.Fatalf("err %v", err)
	}
	if len(p.deleted) != 1 || left(t, o.Notes) != 0 || !p.closed {
		t.Fatalf("deleted %v, notes %d", p.deleted, left(t, o.Notes))
	}
}

func TestAChatThatWillNotGoKeepsItsNoteAndTheNextRunTakesIt(t *testing.T) {
	p := &page{answer: "yes", deleteFails: 3}
	o, _ := setup(t, p)
	got, err := Run(context.Background(), o)
	if !errors.Is(err, ErrLeft) || got.Text != "yes" || left(t, o.Notes) != 1 {
		t.Fatalf("got %+v, %v, notes %d", got, err, left(t, o.Notes))
	}
	// The note names this living process; the next run may only take a dead one's.
	next := &page{answer: "two", notes: o.Notes}
	o.Driver, o.Alive = driver{next}, func(int) bool { return true }
	if _, err := Run(context.Background(), o); err != nil || len(next.deleted) != 1 {
		t.Fatalf("a living run's chat was touched: %v %v", err, next.deleted)
	}
	next = &page{answer: "two", notes: o.Notes}
	o.Driver, o.Alive = driver{next}, func(int) bool { return false }
	if _, err := Run(context.Background(), o); err != nil || len(next.deleted) != 2 || left(t, o.Notes) != 0 {
		t.Fatalf("%v, deleted %v, notes %d", err, next.deleted, left(t, o.Notes))
	}
}

func TestAnotherAccountsNoteIsLeftAlone(t *testing.T) {
	p := &page{answer: "yes"}
	o, _ := setup(t, p)
	_ = os.MkdirAll(o.Notes, 0o700)
	other, _ := json.Marshal(Note{Site: "test", Profile: "Home", Chat: "bbbb2222-0000", Sent: "x", OpenedAt: 1, PID: 2})
	_ = os.WriteFile(filepath.Join(o.Notes, "ask_other.json"), other, 0o600)
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(p.deleted) != 1 || strings.Contains(p.deleted[0], "bbbb2222") || left(t, o.Notes) != 1 {
		t.Fatalf("deleted %v, notes %d", p.deleted, left(t, o.Notes))
	}
}

func TestNothingSentLeavesNothing(t *testing.T) {
	p := &page{refuse: true}
	o, _ := setup(t, p)
	_, err := Run(context.Background(), o)
	if err == nil || errors.Is(err, ErrLeft) || len(p.deleted) != 0 || left(t, o.Notes) != 0 {
		t.Fatalf("%v, deleted %v, notes %d", err, p.deleted, left(t, o.Notes))
	}
}

func TestAChatWithoutAnAddressIsReportedNotForgotten(t *testing.T) {
	p := &page{answer: "yes", noAddress: true}
	o, _ := setup(t, p)
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrLeft) || left(t, o.Notes) != 1 {
		t.Fatalf("%v, notes %d", err, left(t, o.Notes))
	}
}

func TestALimitIsNamedAndTheChatStillGoes(t *testing.T) {
	p := &page{answer: "You've reached your limit. Try again later."}
	o, _ := setup(t, p)
	old := turn.Pacer
	turn.Pacer = limitPacer{}
	defer func() { turn.Pacer = old }()
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrLimit) || len(p.deleted) != 1 {
		t.Fatalf("%v, deleted %v", err, p.deleted)
	}
}

type limitPacer struct{}

func (limitPacer) Blocked(string) string         { return "" }
func (limitPacer) Record(string, string)         {}
func (limitPacer) NoteLimit(text, _ string) bool { return strings.Contains(text, "limit") }
