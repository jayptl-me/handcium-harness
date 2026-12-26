package sites

import (
	"fmt"
	"strconv"
	"strings"
)

// proseMirrorComposer locates the visible ProseMirror contenteditable composer,
// falling back to any contenteditable element. Shared by Claude and Mistral.
const proseMirrorComposer = "(([...document.querySelectorAll(\"div.ProseMirror[contenteditable='true']\")]" +
	".find(e => e.getBoundingClientRect().width > 0))" +
	" || document.querySelector(\"[contenteditable='true']\"))"

// proseMirrorType replaces the contents of __COMPOSER__ with __TEXT__ via
// execCommand so ProseMirror/contenteditable editors observe the edit.
const proseMirrorType = `(() => {
  const c = __COMPOSER__;
  if (!c) return JSON.stringify({ok: false, why: 'no composer'});
  c.focus(); c.click();
  document.execCommand('selectAll');
  document.execCommand('delete');
  document.execCommand('insertText', false, __TEXT__);
  return JSON.stringify({ok: true, draft: (c.innerText || '')});
})()`

// proseMirrorClear empties __COMPOSER__ via execCommand and returns any
// remaining trimmed text.
const proseMirrorClear = `(() => {
  const c = __COMPOSER__;
  if (!c) return 'no composer';
  c.focus(); c.click();
  document.execCommand('selectAll');
  document.execCommand('delete');
  return (c.innerText || '').trim();
})()`

type sampleSpec struct {
	preamble     string // optional JS statements inserted after `const c = __COMPOSER__;`
	asstSelector string // CSS selector for assistant message elements
	titleRegex   string // JS regex literal stripped from document.title
	stopExpr     string // JS expression for the `stop` boolean field
	sendExpr     string // JS expression for the `send` boolean field
	extraFields  string // optional extra JS object property line(s), including trailing comma
	textExpr     string // JS expression for the `text` field; defaults to innerText join
}

// buildSampleScript builds a site's page-sampling IIFE with the shared
// window.__diaBeat MutationObserver heartbeat and JSON payload shape.
func buildSampleScript(spec sampleSpec) string {
	textExpr := spec.textExpr
	if textExpr == "" {
		textExpr = `mine.map(e => e.innerText || '').join('\n\n')`
	}
	var b strings.Builder
	b.WriteString(`(() => {
  if (!window.__diaBeat) {
    window.__diaBeat = { at: Date.now() };
    new MutationObserver(() => { window.__diaBeat.at = Date.now(); })
      .observe(document.body, {subtree: true, childList: true, characterData: true, attributes: true});
    // A tab that holds a lock is not put to sleep in the background.
    if (navigator.locks) navigator.locks.request('handcium-' + Math.random(), () => new Promise(() => {}));
  }
  const c = __COMPOSER__;
`)
	if spec.preamble != "" {
		b.WriteString(spec.preamble)
		if !strings.HasSuffix(spec.preamble, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, `  const asst = [...document.querySelectorAll(%s)];
  const before = __BEFORE__;
  const mine = asst.length > before ? asst.slice(before) : asst.slice(-1);
  return JSON.stringify({
    url: location.href,
    title: (document.title || '').replace(%s, '').trim(),
    composer: !!c,
    draft: c ? (c.innerText || '') : '',
    stop: %s,
    send: %s,
`, strconv.Quote(spec.asstSelector), spec.titleRegex, spec.stopExpr, spec.sendExpr)
	if spec.extraFields != "" {
		b.WriteString(spec.extraFields)
		if !strings.HasSuffix(spec.extraFields, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, `    assistants: asst.length,
    fresh: asst.length > before,
    still: Math.round((Date.now() - window.__diaBeat.at) / 1000),
    text: %s
  });
})()`, textExpr)
	return b.String()
}

// confirmSendBlock returns the shared 350ms post-click confirmation statements
// used by async Send scripts. It expects `c` (composer) and `send` (button) to
// be bound in the enclosing async IIFE.
//
// The confirmation is evidence-based (insight 74963e77): it captures the
// pre-click state, composer text length, stop-button presence, URL, and
// passes only when a post-click read shows a delta: the composer cleared, a
// stop button appeared that was not there before, or the URL changed. A static
// pathname match would pass on every follow-up turn (the conversation URL
// already matches), so the delta between pre-send and post-send reads is the
// proof. extraExpr is an optional per-site hook for additional evidence
// (e.g. Claude's streaming indicator); empty means no site-specific hook.
func confirmSendBlock(extraExpr string) string {
	extraDecl := ""
	extraCond := ""
	if extraExpr != "" {
		extraDecl = fmt.Sprintf("  const extra = %s;\n", extraExpr)
		extraCond = " || extra"
	}
	return fmt.Sprintf(`  const before = (c.innerText || '').length;
  const stopBefore = [...document.querySelectorAll('button')].some(
    b => b.getBoundingClientRect().width > 0 &&
         (b.getAttribute('aria-label') || '').toLowerCase().startsWith('stop'));
  const urlBefore = location.href;
  send.click();
  await new Promise(r => setTimeout(r, 350));
  const cleared = before > 0 && (c.innerText || '').length < before;
  const stopAfter = [...document.querySelectorAll('button')].some(
    b => b.getBoundingClientRect().width > 0 &&
         (b.getAttribute('aria-label') || '').toLowerCase().startsWith('stop'));
  const newStop = stopAfter && !stopBefore;
  const urlChanged = location.href !== urlBefore;
%s  if (cleared || newStop || urlChanged%s) return JSON.stringify({ok: true});
  return JSON.stringify({ok: false, why: 'the click did not take yet'});`, extraDecl, extraCond)
}

// stopByLabels builds a Stop script that finds the first visible button whose
// lowercased aria-label matches one of labels, clicks it, and returns JSON.
// When okWhenMissing is true, absence of a matching button still returns
// {"ok":true}; otherwise it returns {"ok":false,"why":"no stop control"}.
func stopByLabels(okWhenMissing bool, labels ...string) string {
	quoted := make([]string, len(labels))
	for i, l := range labels {
		quoted[i] = fmt.Sprintf("%q", strings.ToLower(l))
	}
	missing := `JSON.stringify({ok: false, why: 'no stop control'})`
	if okWhenMissing {
		missing = `JSON.stringify({ok: true})`
	}
	return fmt.Sprintf(`(() => {
  const stop = [...document.querySelectorAll('button')]
    .filter(b => b.getBoundingClientRect().width > 0)
    .find(b => [%s].includes(
      (b.getAttribute('aria-label') || '').toLowerCase()));
  if (!stop) return %s;
  stop.click();
  return JSON.stringify({ok: true});
})()`, strings.Join(quoted, ", "), missing)
}
