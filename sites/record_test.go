package sites

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Runs the real ChatGPT record script on a conversation shaped like one seen on
// 27 Dec 2026: tools, a remark on the way, then two final messages.
func TestChatGPTRecordReadsTheWholeAnswer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	const page = `
const m = (role, text, more = {}) => ({author: {role}, recipient: 'all', status: 'finished_successfully',
  content: {content_type: 'text', parts: [text]}, ...more});
const list = [m('user', 'old question'), m('assistant', 'old answer', {channel: 'final', end_turn: true}), m('user', 'question'),
  m('assistant', '', {recipient: 'web.run'}), Object.assign(m('tool', ''), {metadata: {search_result_groups: [{entries: [{url: 'https://a.b/c', ref_id: {turn_index: 5, ref_type: 'search', ref_index: 2}}]}]}}), m('assistant', 'I will search.', {channel: 'commentary'}),
  m('assistant', 'Main part', {channel: 'final', end_turn: true}), m('assistant', 'part', {channel: 'final', end_turn: true}), m('assistant', 'Correction', {channel: 'final', end_turn: true, id: 'last'})];
const mapping = {}; list.forEach((x, i) => mapping['n' + i] = {message: x, parent: i ? 'n' + (i - 1) : null});
mapping.other = {message: m('assistant', 'another branch', {channel: 'final', create_time: 9e9}), parent: 'n2'};
globalThis.location = {pathname: '/c/12345678'};
globalThis.document = {querySelectorAll: () => BUSY ? [{getAttribute: () => 'Stop', getBoundingClientRect: () => ({width: 30})}] : []};
globalThis.fetch = async (url) => ({ok: true, json: async () => url.includes('session') ? {accessToken: 't'} : {current_node: 'n8', mapping}});
(SCRIPT).then(console.log);`
	for _, busy := range []string{"false", "true"} {
		js := strings.NewReplacer("BUSY", busy, "SCRIPT", ChatGPTRecord).Replace(page)
		out, err := exec.Command(node, "-e", js).Output()
		var got map[string]any
		if err != nil || json.Unmarshal(out, &got) != nil {
			t.Fatalf("script: %v %s", err, out)
		}
		if got["text"] != "Main part\n\nCorrection" || got["messageId"] != "last" {
			t.Fatalf("record = %v, want both final messages of this turn", got)
		}
		if refs, _ := got["refs"].(map[string]any); refs["turn5search2"] != "https://a.b/c" {
			t.Fatalf("refs = %v", got["refs"])
		}
		if done := ChatGPT.Normalise(got)["done"]; done != (busy == "false") {
			t.Fatalf("busy=%s: done = %v", busy, done)
		}
	}
}
