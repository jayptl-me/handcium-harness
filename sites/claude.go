package sites

import "strings"

var ClaudeSample = buildSampleScript(sampleSpec{
	asstSelector: `[data-testid="assistant-message"], .font-claude-response`,
	titleRegex:   `/\s*[-â]\s*Claude\s*$/`,
	stopExpr:     anyLabel("stop response", "stop"),
	sendExpr:     anyLabel("send message", "send"),
	extraFields:  `    streaming: !!document.querySelector('[data-is-streaming="true"]'),`,
	textExpr: `mine.map(e => {
      const m = e.querySelector('.standard-markdown, .progressive-markdown');
      if (m) return m.innerText || '';
      // No answer yet: what is there is the "thinking" status, not text.
      return document.querySelector('[data-is-streaming="true"]') ? '' : (e.innerText || '');
    }).join('\n\n')`,
})

var claudeSend = `(async () => {
  const vis = (b) => b.getBoundingClientRect().width > 0;
  const c = __COMPOSER__;
  const form = c ? c.closest('form') : null;
  const send = [...(form || document).querySelectorAll(
      'button[data-testid="chat-input-send"], button[type="submit"]')]
    .filter(b => vis(b) && !b.disabled).pop();
  if (!send) return JSON.stringify({ok: false, why: 'no enabled send button yet'});
` + confirmSendBlock(`!!document.querySelector('[data-is-streaming="true"]')`) + `
})()`

var claudeStop = stopByLabels(false, "stop response", "stop")

const claudeRecord = `(async () => {
  const path = location.pathname || '';
  const m = path.match(/\/chat\/([0-9a-f-]{8,})/);
  if (!m) return JSON.stringify({ok: false, why: 'no conversation yet'});
  const conv = m[1];
  const ck = (n) => {
    const hit = (document.cookie || '').split(';').map(s => s.trim())
      .find(s => s.startsWith(n + '='));
    return hit ? decodeURIComponent(hit.slice(n.length + 1)) : '';
  };
  let org = ck('lastActiveOrg');
  if (!org) {
    const r0 = await fetch('/api/organizations', {credentials: 'include',
                                                 headers: {accept: 'application/json'}});
    if (!r0.ok) return JSON.stringify({ok: false, why: 'organizations ' + r0.status});
    const orgs = await r0.json();
    org = (orgs && orgs[0] && (orgs[0].uuid || orgs[0].id)) || '';
  }
  if (!org) return JSON.stringify({ok: false, why: 'no organization'});
  const url = '/api/organizations/' + org + '/chat_conversations/' + conv +
              '?tree=true&rendering_mode=messages&render_all_tools=true';
  const r = await fetch(url, {credentials: 'include', headers: {accept: 'application/json'}});
  if (!r.ok) return JSON.stringify({ok: false, why: 'record ' + r.status});
  const j = await r.json();
  const all = Array.isArray(j.chat_messages) ? j.chat_messages : [];
  const byId = new Map(all.map(x => [x.uuid, x]));
  let chain = [];
  let cur = j.current_leaf_message_uuid ? byId.get(j.current_leaf_message_uuid) : null;
  for (let g = 0; cur && g < 500; g++) {
    chain.push(cur);
    cur = cur.parent_message_uuid ? byId.get(cur.parent_message_uuid) : null;
  }
  chain.reverse();
  const ordered = chain.length ? chain
    : all.slice().sort((a, b) => (a.index || 0) - (b.index || 0));
  let best = null;
  for (let i = ordered.length - 1; i >= 0; i--) {
    const msg = ordered[i];
    if (!msg || msg.sender !== 'assistant') continue;
    const blocks = Array.isArray(msg.content) ? msg.content : [];
    const text = blocks.filter(b => b && b.type === 'text' && typeof b.text === 'string')
                      .map(b => b.text).join('\n\n');
    const body = text || (typeof msg.text === 'string' ? msg.text : '');
    if (!body.trim()) continue;
    best = {id: msg.uuid, text: body,
            status: msg.stop_reason === undefined ? null : msg.stop_reason,
            truncated: msg.truncated === true};
    break;
  }
  if (!best) return JSON.stringify({ok: false, why: 'no assistant text yet',
                                   conversationId: conv});
  return JSON.stringify({
    ok: true,
    conversationId: conv,
    messageId: best.id,
    text: best.text,
    status: best.status,
    truncated: best.truncated,
    streaming: !!document.querySelector('[data-is-streaming="true"]'),
    messages: ordered.length,
    assistants: ordered.filter(x => x && x.sender === 'assistant').length
  });
})()`

const claudeDelete = `(async () => {
  const hit = (document.cookie || '').split(';').map(s => s.trim()).find(s => s.startsWith('lastActiveOrg='));
  if (!hit) return JSON.stringify({ok: false, why: 'no organization'});
  const url = '/api/organizations/' + decodeURIComponent(hit.slice(14)) + '/chat_conversations/' + encodeURIComponent(__CHAT__);
  const opt = {credentials: 'include', headers: {accept: 'application/json'}};
  const r = await fetch(url + '?tree=true&rendering_mode=messages', opt);
  if (r.status === 404) return JSON.stringify({ok: true});
  if (!r.ok) return JSON.stringify({ok: false, why: 'record ' + r.status});
  const j = await r.json();
  const bare = (s) => (s || '').replace(/[^\p{L}\p{N}]+/gu, '');
  const first = (j.chat_messages || []).filter(m => m.sender === 'human').sort((a, b) => (a.index || 0) - (b.index || 0))[0];
  const said = first ? ((first.content || []).filter(b => b && b.type === 'text').map(b => b.text).join(' ') || first.text) : '';
  if (!bare(__SENT__) || !bare(said).startsWith(bare(__SENT__)))
    return JSON.stringify({ok: false, why: 'that chat does not begin with our message'});
  const at = Date.parse(j.created_at) / 1000;
  if (!(at >= __AFTER__)) return JSON.stringify({ok: false, why: 'that chat is older than this session'});
  const d = await fetch(url, {...opt, method: 'DELETE'});
  return JSON.stringify(d.ok ? {ok: true} : {ok: false, why: 'delete ' + d.status});
})()`

func claudeDone(record map[string]any) bool {
	if record["status"] != "end_turn" {
		return false
	}
	if truncated, _ := record["truncated"].(bool); truncated {
		return false
	}
	if streaming, _ := record["streaming"].(bool); streaming {
		return false
	}
	text, _ := record["text"].(string)
	return strings.TrimSpace(text) != ""
}

// Claude is measured on a real tab (composer, send, stop, record above).
var Claude = &Site{
	ID:                "claude",
	Home:              "https://claude.ai/new",
	ConvPattern:       `/chat/([0-9a-f-]{8,})`,
	TitleStripPattern: `\s*[-â]\s*Claude\s*$`,
	LimitPatterns: []string{
		`you(?:'ve| have) reached .{0,40}limit`,
		`you(?:'ve|’ve| have) hit .{0,40}limit`,
		`message limit`,
		`usage limit`,
		`try again (in|at) `,
		`limit (will )?reset`,
	},
	Composer:         proseMirrorComposer,
	Sample:           ClaudeSample,
	Type:             proseMirrorType,
	Send:             claudeSend,
	Stop:             claudeStop,
	Clear:            proseMirrorClear,
	Record:           claudeRecord,
	RecordKind:       "rest",
	Delete:           claudeDelete,
	StatesCompletion: true,
	DoneFunc:         claudeDone,
}
