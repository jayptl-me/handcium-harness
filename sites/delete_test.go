package sites

import (
	"os/exec"
	"strings"
	"testing"
)

// Runs the real delete scripts against a pretend account: only the chat that
// begins with our own message and is young enough may be removed.
func TestDeleteScriptsRemoveOnlyOurOwnChat(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs node")
	}
	const page = `
const made = MADE, first = FIRST, status = STATUS; const calls = [];
globalThis.document = {cookie: 'lastActiveOrg=org1'};
globalThis.fetch = async (url, o = {}) => {
  if (url.includes('/api/auth/session')) return {ok: true, json: async () => ({accessToken: 't'})};
  if (o.method) { calls.push(o.method); return {ok: true, status: 200}; }
  return {ok: status === 200, status, json: async () => ({create_time: made, created_at: new Date(made * 1000).toISOString(),
    mapping: {b: {message: {author: {role: 'user'}, create_time: 2, content: {parts: ['later words']}}},
              a: {message: {author: {role: 'user'}, create_time: 1, content: {parts: [first]}}}},
    chat_messages: [{sender: 'human', index: 0, content: [{type: 'text', text: first}]}, {sender: 'human', index: 2, content: [{type: 'text', text: 'later words'}]}]})};
};
(SCRIPT).then(r => console.log(calls.length + ' ' + JSON.parse(r).ok));`
	for name, tc := range map[string]struct{ made, first, status, want string }{
		"ours":               {"1000", "'Our first\\n**words**, and more'", "200", "1 true"},
		"a person's chat":    {"1000", "'Plan my trip'", "200", "0 false"},
		"ours only later on": {"1000", "'Hello. Our first words'", "200", "0 false"},
		"older":              {"10", "'Our first words'", "200", "0 false"},
		"already gone":       {"1000", "''", "404", "0 true"},
		"account refuses":    {"1000", "'Our first words'", "403", "0 false"},
	} {
		for _, site := range []*Site{ChatGPT, Claude} {
			script := strings.NewReplacer("__CHAT__", `"id/1"`, "__SENT__", `"Our first words"`, "__AFTER__", "500").Replace(site.Delete)
			js := strings.NewReplacer("MADE", tc.made, "FIRST", tc.first, "STATUS", tc.status, "SCRIPT", script).Replace(page)
			out, err := exec.Command(node, "-e", js).CombinedOutput()
			if got := strings.TrimSpace(string(out)); err != nil || got != tc.want {
				t.Errorf("%s, %s: %q (%v), want %q", site.ID, name, got, err, tc.want)
			}
		}
	}
}
