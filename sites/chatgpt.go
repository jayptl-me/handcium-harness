package sites

import "strings"

// The page keeps the previous turn's composer in the DOM, hidden, so the
// composer is always the visible one.
const chatgptComposer = "(([...document.querySelectorAll('div.ProseMirror')]" +
	".find(e => e.getBoundingClientRect().width > 0))" +
	" || document.querySelector('#prompt-textarea'))"

var chatgptSample = buildSampleScript(sampleSpec{
	preamble: `  const form = c && c.closest('form');
  const labels = form ? [...form.querySelectorAll('button')].map(b => b.getAttribute('aria-label') || '') : [];`,
	asstSelector: `[data-markdown-text-style="assistant-message"]`,
	titleRegex:   `/^ChatGPT\s*[-–|]?\s*/`,
	stopExpr:     `labels.includes('Stop')`,
	sendExpr:     `labels.includes('Send')`,
})

const chatgptSend = `(() => {
  const send = [...document.querySelectorAll('button')]
    .find(b => (b.getAttribute('aria-label') || '') === 'Send');
  if (!send) return JSON.stringify({ok: false, why: 'no send button yet'});
  send.click();
  return JSON.stringify({ok: true});
})()`

const chatgptStop = `(() => {
  const stop = [...document.querySelectorAll('button')]
    .find(b => (b.getAttribute('aria-label') || '') === 'Stop');
  if (!stop) return JSON.stringify({ok: false, why: 'no stop control'});
  stop.click();
  return JSON.stringify({ok: true});
})()`

const chatgptToken = "const tok = (await (await fetch('/api/auth/session')).json()).accessToken;" +
	" const h = {'Authorization': 'Bearer ' + tok, 'Content-Type': 'application/json'};"

const chatgptRecordRaw = `(async () => {
  %s
  const path = location.pathname || '';
  const m = path.match(/\/c\/([0-9a-f-]{8,})/);
  if (!m) return JSON.stringify({ok: false, why: 'no conversation yet'});
  const r = await fetch('/backend-api/conversation/' + m[1], {headers: h});
  if (!r.ok) return JSON.stringify({ok: false, why: 'record ' + r.status});
  const j = await r.json();
  let best = null;
  for (const node of Object.values(j.mapping || {})) {
    const msg = node.message || {};
    const author = msg.author || {};
    const content = msg.content || {};
    if (author.role !== 'assistant') continue;
    if (content.content_type !== 'text') continue;
    if (msg.recipient && msg.recipient !== 'all') continue;
    const parts = (content.parts || []).filter(p => typeof p === 'string');
    if (!parts.length) continue;
    const at = msg.create_time || 0;
    if (!best || at > best.at) {
      best = {at: at, id: msg.id, text: parts.join('\n'),
              status: msg.status || null, endTurn: msg.end_turn === undefined ? null : msg.end_turn};
    }
  }
  if (!best) return JSON.stringify({ok: false, why: 'no assistant text yet'});
  return JSON.stringify({ok: true, conversationId: m[1], messageId: best.id,
                         text: best.text, status: best.status, endTurn: best.endTurn});
})()`

var ChatGPTRecord = strings.Replace(chatgptRecordRaw, "%s", chatgptToken, 1)

func chatgptDone(record map[string]any) bool {
	if record["status"] != "finished_successfully" {
		return false
	}
	endTurn, isBool := record["endTurn"].(bool)
	return !isBool || endTurn
}

// ChatGPT is the measured default site.
var ChatGPT = &Site{
	ID:                "chatgpt",
	Home:              "https://chatgpt.com/",
	ConvPattern:       `/c/([0-9a-f-]{8,})`,
	TitleStripPattern: `^ChatGPT\s*[-–|]?\s*`,
	LimitPatterns: []string{
		`you've reached .{0,40}limit`,
		`you have reached .{0,40}limit`,
		`usage limit`,
		`rate limit`,
		`too many requests`,
		`try again (in|at) `,
		`limit (will )?reset`,
	},
	Composer:         chatgptComposer,
	Sample:           chatgptSample,
	Type:             proseMirrorType,
	Send:             chatgptSend,
	Stop:             chatgptStop,
	Clear:            proseMirrorClear,
	Record:           ChatGPTRecord,
	RecordKind:       "rest",
	StatesCompletion: true,
	DoneFunc:         chatgptDone,
}
