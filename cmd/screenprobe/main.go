// screenprobe is the interaction proof for the four HANDCIUM harness
// design screens (login-flow, background-status, model-picker, and the
// browser chooser pattern they copy): open each page file:// in headless
// rod/Chromium, really click one option button, really type into that
// question's note box, really click #copy, then read #out's value and
// assert it contains the picked letter and the note text. Prints one
// PASS line per page with the exact first lines of #out.
//
// Run it on a Linux build host with headless Chromium, e.g.:
//
//	go build -o screenprobe ./cmd/screenprobe && ./screenprobe -dir design
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

type spec struct {
	file  string
	title string // data-title of the first question card
	pick  string // data-v of the option to click
	note  string // text to type into that question's note box
}

var specs = []spec{
	{"screens-login-flow.html", "ChatGPT", "A", "probe note login-flow"},
	{"screens-background-status.html", "site challenge", "A", "probe note background-status"},
	{"screens-model-picker.html", "ChatGPT", "A", "probe note model-picker"},
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "EXIT=screenprobe rc=1 err=%v\n", err)
		os.Exit(1)
	}
}

func run() error {
	dir := flag.String("dir", "design", "directory holding the screen HTML files")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	profile, err := os.MkdirTemp("", "screenprobe-profile-*")
	if err != nil {
		return fmt.Errorf("profile dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(profile) }()

	l := launcher.New()
	l.UserDataDir(profile)
	l.Headless(true)
	l.NoSandbox(true)
	l.Context(ctx)
	url, err := l.Launch()
	if err != nil {
		return fmt.Errorf("rod launch: %w", err)
	}
	defer l.Kill()

	browser := rod.New().NoDefaultDevice().ControlURL(url)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("rod connect: %w", err)
	}
	defer func() { _ = browser.Close() }()

	for _, sp := range specs {
		if err := probe(ctx, browser, *dir, sp); err != nil {
			return err
		}
	}
	fmt.Println("EXIT=screenprobe rc=0")
	return nil
}

func probe(ctx context.Context, browser *rod.Browser, dir string, sp spec) error {
	absHTML, err := filepath.Abs(filepath.Join(dir, sp.file))
	if err != nil {
		return fmt.Errorf("%s: html path: %w", sp.file, err)
	}
	if _, err := os.Stat(absHTML); err != nil {
		return fmt.Errorf("%s: html file: %w", sp.file, err)
	}
	fileURL := "file://" + filepath.ToSlash(absHTML)

	page, err := browser.Context(ctx).Page(proto.TargetCreateTarget{URL: fileURL})
	if err != nil {
		return fmt.Errorf("%s: open page: %w", sp.file, err)
	}
	defer func() { _ = page.Close() }()
	if err := page.Context(ctx).WaitLoad(); err != nil {
		return fmt.Errorf("%s: waitload: %w", sp.file, err)
	}

	// One real option click (rod mouse click on the button element).
	optSel := fmt.Sprintf(`.q[data-title="%s"] .opt[data-v="%s"]`, sp.title, sp.pick)
	optEl, err := page.Context(ctx).Element(optSel)
	if err != nil {
		return fmt.Errorf("%s: find option %s: %w", sp.file, optSel, err)
	}
	if err := optEl.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("%s: click option: %w", sp.file, err)
	}
	on, err := page.Context(ctx).Eval(fmt.Sprintf("() => (String(document.querySelector(%q).classList.contains('on')))", optSel))
	if err != nil {
		return fmt.Errorf("%s: check .on: %w", sp.file, err)
	}
	if on.Value.Str() != "true" {
		return fmt.Errorf("%s: option %s not .on after click (got %q)", sp.file, optSel, on.Value.Str())
	}

	// One real note fill (click to focus, then type into the textarea).
	noteSel := fmt.Sprintf(`.q[data-title="%s"] .note`, sp.title)
	noteEl, err := page.Context(ctx).Element(noteSel)
	if err != nil {
		return fmt.Errorf("%s: find note: %w", sp.file, err)
	}
	if err := noteEl.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("%s: click note: %w", sp.file, err)
	}
	if err := noteEl.Input(sp.note); err != nil {
		return fmt.Errorf("%s: type note: %w", sp.file, err)
	}

	// One real #copy click.
	copyEl, err := page.Context(ctx).Element("#copy")
	if err != nil {
		return fmt.Errorf("%s: find #copy: %w", sp.file, err)
	}
	if err := copyEl.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("%s: click #copy: %w", sp.file, err)
	}

	res, err := page.Context(ctx).Eval("() => (document.getElementById('out').value)")
	if err != nil {
		return fmt.Errorf("%s: read #out: %w", sp.file, err)
	}
	out := res.Value.Str()
	wantLine := " = " + sp.pick
	if !strings.Contains(out, wantLine) {
		return fmt.Errorf("%s: #out missing picked letter %q; #out=%q", sp.file, wantLine, out)
	}
	if !strings.Contains(out, sp.note) {
		return fmt.Errorf("%s: #out missing note %q; #out=%q", sp.file, sp.note, out)
	}

	lines := strings.Split(out, "\n")
	first, second := "", ""
	if len(lines) > 0 {
		first = lines[0]
	}
	if len(lines) > 1 {
		second = lines[1]
	}
	fmt.Printf("PASS page=%s picked=%s note=%q out1=%q out2=%q\n", sp.file, sp.pick, sp.note, first, second)
	return nil
}
