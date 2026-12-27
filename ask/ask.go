// Package ask puts one question into one new web chat and takes the chat away again.
//
// The caller gets the answer; the account gets no leftover. The chat is noted on disk before
// anything is typed and with its address as soon as it has one, so a run that is cut off
// deletes it on the way out, and one that is killed outright leaves a note the next run acts on.
// Only a chat from such a note is ever deleted, and the site checks once more that it begins
// with our own question and is not older than the note.
package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jayptl-me/handcium-harness/internal/sysutil"
	"github.com/jayptl-me/handcium-harness/sites"
	"github.com/jayptl-me/handcium-harness/turn"
)

// Note is one chat we opened and have not deleted yet.
type Note struct {
	Site     string `json:"site"`
	Profile  string `json:"profile"`
	Chat     string `json:"chat"`
	Sent     string `json:"sent"`
	OpenedAt int64  `json:"openedAt"`
	PID      int    `json:"pid"`
}

// Options is one question.
type Options struct {
	Driver   turn.Driver
	Site     *sites.Site
	Profile  string
	Question string
	Notes    string // folder of the notes
	LimitS   float64
	Log      func(format string, args ...any)
	Alive    func(pid int) bool
}

// Answer is what came back.
type Answer struct{ Text, Model string }

// ErrLimit: the account takes no more questions now. Another account may.
var ErrLimit = errors.New("the account is at its limit")

// ErrLeft: a chat of ours could not be deleted. Its note stays for the next run.
var ErrLeft = errors.New("the chat is still there")

// How long the way out may take, and how often it tries. Tests shorten them.
var (
	cleanupTime = 75 * time.Second
	pause       = time.Second
	tries       = 12
)

// Run asks once. The chat is gone when it returns, or the error says ErrLeft.
func Run(ctx context.Context, o Options) (ans Answer, err error) {
	if why := turn.Pacer.Blocked(o.Site.ID); why != "" {
		return ans, fmt.Errorf("%w: %s", ErrLimit, why)
	}
	session := "ask_" + sysutil.RandHex(8)
	conv, err := turn.Open(ctx, o.Driver, o.Site, session, false)
	if err != nil {
		return ans, fmt.Errorf("no chat was opened: %w", err)
	}
	r := &run{o: o, conv: conv, path: filepath.Join(o.Notes, session+".json"), note: Note{
		Site: o.Site.ID, Profile: o.Profile, Sent: sysutil.TruncateRunes(turn.Flat(o.Question), 160),
		OpenedAt: conv.OpenedAt.Unix(), PID: os.Getpid()}}
	defer func() {
		// The caller may be gone already; the chat must go all the same.
		out, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTime)
		defer cancel()
		if left := r.leave(out, ctx.Err() != nil, err != nil); left != nil {
			err = errors.Join(err, left)
		}
		turn.ReceiptClear(o.Site.ID, session)
		conv.Close(out)
	}()
	r.sweep(ctx)
	if err := r.write(); err != nil {
		return ans, fmt.Errorf("nothing was asked, the chat could not be noted: %w", err)
	}
	res, err := conv.Ask(ctx, o.Question, o.LimitS, nil, func() bool {
		r.learn(ctx) // asked at every look at the page, so the address is noted within a second or two
		return false
	})
	r.sent = conv.FirstSent != ""
	switch {
	case ctx.Err() != nil:
		return ans, errors.New("cut off before the answer was finished")
	case err != nil:
		return ans, err
	case res.Limit:
		return ans, fmt.Errorf("%w: %s", ErrLimit, sysutil.TruncateRunes(turn.Flat(res.Text), 200))
	case res.Outcome != "completed" || strings.TrimSpace(res.Text) == "":
		return ans, fmt.Errorf("no finished answer: the page reported %q after %.0f s %s", res.Outcome, res.Seconds, res.Note)
	}
	r.learn(ctx)
	ans.Text = strings.TrimSpace(conv.Present(res.Text))
	if o.Site.ID == "chatgpt" && r.note.Chat != "" {
		quoted, _ := json.Marshal(r.note.Chat)
		if model, merr := conv.Tab.Eval(ctx, strings.ReplaceAll(sites.ChatGPTModel, "__CHAT__", string(quoted))); merr == nil {
			ans.Model = strings.TrimSpace(model)
		}
	}
	return ans, nil
}

type run struct {
	o    Options
	conv *turn.Conversation
	path string
	note Note
	sent bool
}

func (r *run) write() error {
	if err := os.MkdirAll(r.o.Notes, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(r.note)
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(r.path, data, 0o600)
}

// learn notes the chat's address once the page has one.
func (r *run) learn(ctx context.Context) {
	if r.note.Chat != "" {
		return
	}
	now, err := r.conv.Settled(ctx)
	if err != nil {
		return
	}
	if r.note.Chat = r.o.Site.ConversationIn(now.URL); r.note.Chat == "" {
		return
	}
	if err := r.write(); err != nil {
		r.o.Log("the chat's address could not be noted: %v", err)
	}
}

// leave deletes the chat. nil means nothing of ours is left.
func (r *run) leave(ctx context.Context, cut, failed bool) error {
	if cut {
		r.conv.Stop(ctx)
	}
	for i := 0; i < tries && r.note.Chat == ""; i++ {
		if r.learn(ctx); r.note.Chat == "" {
			_ = wait(ctx, pause)
		}
	}
	if r.note.Chat == "" {
		if failed && !r.sent {
			_ = os.Remove(r.path) // the page never made a chat: nothing was sent
			return nil
		}
		return fmt.Errorf("%w: it never showed an address (note %s)", ErrLeft, r.path)
	}
	var err error
	for i := 0; i < 3; i++ {
		if err = r.conv.DeleteChat(ctx, r.note.Chat, r.note.Sent, time.Unix(r.note.OpenedAt, 0)); err == nil {
			_ = os.Remove(r.path)
			r.o.Log("chat %s deleted", r.note.Chat)
			return nil
		}
		_ = wait(ctx, 2*pause)
	}
	return fmt.Errorf("%w: %s (%v); the next run tries again", ErrLeft, r.note.Chat, err)
}

// sweep deletes what killed runs of this account left behind.
func (r *run) sweep(ctx context.Context) {
	files, _ := filepath.Glob(filepath.Join(r.o.Notes, "ask_*.json"))
	for _, f := range files {
		data, err := os.ReadFile(f) // #nosec G304 -- our own notes folder
		var n Note
		if err != nil || json.Unmarshal(data, &n) != nil || n.Site != r.o.Site.ID || n.Profile != r.o.Profile ||
			(r.o.Alive != nil && r.o.Alive(n.PID)) {
			continue
		}
		if n.Chat == "" {
			r.o.Log("an earlier run was killed before its chat had an address; look for one that begins %q (note %s)",
				sysutil.TruncateRunes(n.Sent, 60), f)
			continue
		}
		if err := r.conv.DeleteChat(ctx, n.Chat, n.Sent, time.Unix(n.OpenedAt, 0)); err != nil {
			r.o.Log("chat %s of an earlier run is still there: %v", n.Chat, err)
			continue
		}
		_ = os.Remove(f)
		r.o.Log("chat %s of an earlier, killed run deleted", n.Chat)
	}
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
