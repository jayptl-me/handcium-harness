package sites

import "strings"

// The page keeps the previous turn's composer in the DOM, hidden, so the
// composer is always the visible one.
// A dot is an agent the person talks to, not a chat to drive: on its page there
// is no composer for us, so nothing can be cleared, typed or sent there.
const chatgptComposer = "(/^\\/dots(\\/|$)/.test(location.pathname) ? null :" +
	" (([...document.querySelectorAll('div.ProseMirror')]" +
	".find(e => e.getBoundingClientRect().width > 0))" +
	" || document.querySelector('#prompt-textarea')))"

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
  // One answer can be several messages (a main part, then a correction), each
  // marked as final. It is everything visible since the last user message.
  const said = [];
  for (let id = j.current_node, g = 0; id && g < 500; g++) {
    const node = (j.mapping || {})[id] || {};
    const msg = node.message || {}, role = (msg.author || {}).role, content = msg.content || {};
    if (role === 'user') break;
    if (role === 'assistant' && content.content_type === 'text' && (!msg.recipient || msg.recipient === 'all') &&
        (!msg.channel || msg.channel === 'final')) {
      const text = (content.parts || []).filter(p => typeof p === 'string').join('\n');
      if (text.trim()) said.unshift({msg, text});
    }
    id = node.parent;
  }
  if (!said.length) return JSON.stringify({ok: false, why: 'no assistant text yet'});
  const last = said[said.length - 1].msg;
  // A later message can repeat the end of an earlier one word for word.
  const text = said.reduce((all, s) => all.includes(s.text.trim()) ? all : (all ? all + '\n\n' : '') + s.text, '');
  const best = {id: last.id, text: text, status: last.status || null,
                endTurn: last.end_turn === undefined ? null : last.end_turn};
  // Where the answer's source marks lead: turn1search0 -> address.
  const refs = {};
  for (const node of Object.values(j.mapping || {})) {
    for (const group of ((node.message || {}).metadata || {}).search_result_groups || []) {
      for (const e of group.entries || []) {
        const r = e.ref_id;
        if (r && e.url) refs['turn' + r.turn_index + r.ref_type + r.ref_index] = e.url;
      }
    }
  }
  // A finished message is not a finished turn while the page can still be stopped.
  const busy = [...document.querySelectorAll('button')].some(b =>
    b.getAttribute('aria-label') === 'Stop' && b.getBoundingClientRect().width > 0);
  return JSON.stringify({ok: true, conversationId: m[1], messageId: best.id,
                         text: best.text, status: best.status, endTurn: best.endTurn, busy: busy, refs: refs});
})()`

var ChatGPTRecord = strings.Replace(chatgptRecordRaw, "%s", chatgptToken, 1)

const chatgptDelete = `(async () => {
  %s
  const url = '/backend-api/conversation/' + encodeURIComponent(__CHAT__);
  const r = await fetch(url, {headers: h});
  if (r.status === 404) return JSON.stringify({ok: true});
  if (!r.ok) return JSON.stringify({ok: false, why: 'record ' + r.status});
  const j = await r.json();
  const bare = (s) => (s || '').replace(/[^\p{L}\p{N}]+/gu, '');
  const first = Object.values(j.mapping || {}).map(n => n.message)
    .filter(m => m && m.author && m.author.role === 'user')
    .sort((a, b) => (a.create_time || 0) - (b.create_time || 0))[0];
  const said = first ? ((first.content || {}).parts || []).filter(p => typeof p === 'string').join(' ') : '';
  if (!bare(__SENT__) || !bare(said).startsWith(bare(__SENT__)))
    return JSON.stringify({ok: false, why: 'that chat does not begin with our message'});
  const made = j.create_time;
  const at = typeof made === 'number' ? made : Date.parse(made) / 1000;
  if (!(at >= __AFTER__)) return JSON.stringify({ok: false, why: 'that chat is older than this session'});
  const d = await fetch(url, {method: 'PATCH', headers: h, body: JSON.stringify({is_visible: false})});
  return JSON.stringify(d.ok ? {ok: true} : {ok: false, why: 'delete ' + d.status});
})()`

// ChatGPTModel answers which model wrote the last reply of __CHAT__, by the chat's own record.
var ChatGPTModel = strings.Replace(`(async () => {
  %s
  const r = await fetch('/backend-api/conversation/' + encodeURIComponent(__CHAT__), {headers: h});
  if (!r.ok) return '';
  const all = Object.values((await r.json()).mapping || {}).map(n => n.message)
    .filter(m => m && m.author && m.author.role === 'assistant' && m.metadata && m.metadata.model_slug)
    .sort((a, b) => (a.create_time || 0) - (b.create_time || 0));
  return all.length ? all[all.length - 1].metadata.model_slug : '';
})()`, "%s", chatgptToken, 1)

func chatgptDone(record map[string]any) bool {
	if busy, _ := record["busy"].(bool); busy {
		return false
	}
	if record["status"] != "finished_successfully" {
		return false
	}
	endTurn, isBool := record["endTurn"].(bool)
	return !isBool || endTurn
}

// ChatGPT is the measured default site.
var ChatGPT = &Site{
	ID: "chatgpt",
	// The bare address forwards to a dot on accounts that have one.
	Home:              "https://chatgpt.com/?model=auto",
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
	Delete:           strings.Replace(chatgptDelete, "%s", chatgptToken, 1),
	StatesCompletion: true,
	DoneFunc:         chatgptDone,
}
