package sites

import (
	"strings"
	"testing"
)

// Ported cases from dia-agent tests/test_model_catalogs.py (Gemini site)
// and test_probe_sites.py (site resolution), plus descriptor basics.

func TestGetDefaultsAndUnknown(t *testing.T) {
	t.Setenv("DIA_SITE", "")
	got, err := Get("")
	if err != nil || got.ID != "chatgpt" {
		t.Fatalf("Get(\"\") = %v, %v; want chatgpt", got, err)
	}
	got, err = Get("CLAUDE")
	if err != nil || got.ID != "claude" {
		t.Fatalf("Get(CLAUDE) = %v, %v", got, err)
	}
	if _, err := Get("nosuchsite"); err == nil ||
		!strings.Contains(err.Error(), "chatgpt") || !strings.Contains(err.Error(), "gemini") {
		t.Fatalf("unknown site error = %v, want it naming the known sites", err)
	}
	t.Setenv("DIA_SITE", "mistral")
	got, err = Get("")
	if err != nil || got.ID != "mistral" {
		t.Fatalf("DIA_SITE mistral: %v %v", got, err)
	}
}

func TestEnabledGating(t *testing.T) {
	t.Setenv("DIA_SITES", "")
	ids := []string{}
	for _, s := range Enabled() {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, ",") != "chatgpt" {
		t.Fatalf("enabled by default = %v, want [chatgpt]", ids)
	}
	t.Setenv("DIA_SITES", "claude, gemini, nosuch, chatgpt")
	ids = ids[:0]
	for _, s := range Enabled() {
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, ",") != "chatgpt,claude,gemini" {
		t.Fatalf("enabled = %v, want [chatgpt claude gemini]", ids)
	}
}

func TestGeminiSite(t *testing.T) {
	got, err := Get("gemini")
	if err != nil || got.ID != "gemini" {
		t.Fatalf("gemini: %v %v", got, err)
	}
	if !RecordCoherent(Gemini) {
		t.Fatal("gemini must be coherent: no record, no kind")
	}
	if Gemini.StatesCompletion {
		t.Fatal("gemini states no completion (no record script)")
	}
	if Gemini.Record != "" || Gemini.RecordKind != "" {
		t.Fatal("gemini has no record script by design")
	}
}

func TestDescriptorBasics(t *testing.T) {
	for _, id := range []string{"chatgpt", "claude", "mistral", "gemini"} {
		s := Sites[id]
		if s == nil {
			t.Fatalf("missing site %s", id)
		}
		if !RecordCoherent(s) {
			t.Fatalf("%s record half-declared", id)
		}
		for name, script := range map[string]string{
			"Composer": s.Composer, "Sample": s.Sample, "Type": s.Type,
			"Send": s.Send, "Stop": s.Stop, "Clear": s.Clear,
		} {
			if script == "" {
				t.Fatalf("%s %s script empty", id, name)
			}
			if strings.Contains(script, "__STOP__") || strings.Contains(script, "__SEND__") {
				t.Fatalf("%s %s script still has a placeholder", id, name)
			}
		}
		if s.Sample == ChatGPT.Sample && id != "chatgpt" {
			t.Fatalf("%s sample identical to chatgpt's", id)
		}
	}
	if got := ChatGPT.Host(); got != "chatgpt.com" {
		t.Fatalf("chatgpt host = %q", got)
	}
	if got := ChatGPT.Description(); got != "chatgpt (chatgpt.com)" {
		t.Fatalf("description = %q", got)
	}
	if got := ChatGPT.ConversationIn("https://chatgpt.com/c/6b0a126d-1234-abcd"); got != "6b0a126d-1234-abcd" {
		t.Fatalf("conversation = %q", got)
	}
	if got := Claude.ConversationIn("https://claude.ai/chat/abcdef01-2345"); got != "abcdef01-2345" {
		t.Fatalf("claude conversation = %q", got)
	}
	if got := Gemini.ConversationIn("https://gemini.google.com/app/abcdef01"); got != "abcdef01" {
		t.Fatalf("gemini conversation = %q", got)
	}
	if got := Claude.StripTitle("My chat - Claude"); got != "My chat" {
		t.Fatalf("strip title = %q", got)
	}
}

func TestNormalise(t *testing.T) {
	got := ChatGPT.Normalise(map[string]any{
		"ok": true, "status": "finished_successfully", "endTurn": true, "text": "hi",
	})
	if got["done"] != true || got["completion"] != "stated" {
		t.Fatalf("chatgpt finished: %v", got)
	}
	got = ChatGPT.Normalise(map[string]any{
		"ok": true, "status": "finished_successfully", "endTurn": false,
	})
	if got["done"] != false {
		t.Fatalf("chatgpt endTurn false must not be done: %v", got)
	}
	got = Claude.Normalise(map[string]any{
		"ok": true, "status": "end_turn", "text": "answer", "streaming": true,
	})
	if got["done"] != false {
		t.Fatalf("claude streaming must not be done: %v", got)
	}
	got = Claude.Normalise(map[string]any{
		"ok": true, "status": "end_turn", "text": "answer",
	})
	if got["done"] != true {
		t.Fatalf("claude end_turn with text must be done: %v", got)
	}
	got = Mistral.Normalise(map[string]any{"ok": true, "text": "salut"})
	if got["done"] != true || got["completion"] != "unstated" {
		t.Fatalf("mistral page-gated done: %v", got)
	}
	got = Mistral.Normalise(map[string]any{
		"ok": true, "text": "salut", "flag": map[string]any{"key": "status"},
	})
	if got["done"] != false {
		t.Fatalf("mistral flag must never read as finished: %v", got)
	}
	got = ChatGPT.Normalise(nil)
	if got["ok"] != false || got["done"] != false || got["completion"] != "stated" {
		t.Fatalf("nil record refusal: %v", got)
	}
	if why, _ := got["why"].(string); !strings.Contains(why, "not an object") {
		t.Fatalf("nil record why = %v", got["why"])
	}
}

func TestSharedProseMirrorScripts(t *testing.T) {
	for _, s := range []*Site{ChatGPT, Claude, Gemini, Mistral} {
		if s.Type != proseMirrorType {
			t.Errorf("%s.Type does not match shared proseMirrorType", s.ID)
		}
		if s.Clear != proseMirrorClear {
			t.Errorf("%s.Clear does not match shared proseMirrorClear", s.ID)
		}
		if !strings.Contains(s.Type, "__COMPOSER__") || !strings.Contains(s.Type, "__TEXT__") {
			t.Errorf("%s.Type missing runtime placeholders", s.ID)
		}
		if !strings.Contains(s.Clear, "__COMPOSER__") {
			t.Errorf("%s.Clear missing __COMPOSER__ placeholder", s.ID)
		}
	}
	if Claude.Composer != proseMirrorComposer || Mistral.Composer != proseMirrorComposer {
		t.Error("claude and mistral must share proseMirrorComposer")
	}
	if ChatGPT.Composer == proseMirrorComposer || !strings.Contains(ChatGPT.Composer, "#prompt-textarea") {
		t.Errorf("chatgpt composer must remain unchanged: %s", ChatGPT.Composer)
	}
	if Gemini.Composer == proseMirrorComposer || !strings.Contains(Gemini.Composer, "Enter a prompt for Gemini") {
		t.Errorf("gemini composer must remain unchanged: %s", Gemini.Composer)
	}
}

func TestSampleScriptPayloadAndExports(t *testing.T) {
	if Claude.Sample != ClaudeSample {
		t.Error("Claude.Sample must match exported ClaudeSample")
	}
	if Gemini.Sample != GeminiSample {
		t.Error("Gemini.Sample must match exported GeminiSample")
	}
	if Mistral.Sample != MistralSample {
		t.Error("Mistral.Sample must match exported MistralSample")
	}
	if ChatGPT.Record != ChatGPTRecord {
		t.Error("ChatGPT.Record must match exported ChatGPTRecord")
	}

	requiredTokens := []string{
		"window.__diaBeat",
		"MutationObserver",
		"__COMPOSER__",
		"__BEFORE__",
		"url: location.href,",
		"title: (document.title || '').replace(",
		"composer: !!c,",
		"draft: c ? (c.innerText || '') : '',",
		"stop: ",
		"send: ",
		"assistants: asst.length,",
		"fresh: asst.length > before,",
		"still: Math.round((Date.now() - window.__diaBeat.at) / 1000),",
		"text: ",
	}
	for _, s := range []*Site{ChatGPT, Claude, Gemini, Mistral} {
		for _, tok := range requiredTokens {
			if !strings.Contains(s.Sample, tok) {
				t.Errorf("%s.Sample missing %q", s.ID, tok)
			}
		}
		hasStreaming := strings.Contains(s.Sample, "streaming: !!document.querySelector('[data-is-streaming=\"true\"]')")
		if s.ID == "claude" && !hasStreaming {
			t.Error("claude.Sample must include streaming field")
		}
		if s.ID != "claude" && hasStreaming {
			t.Errorf("%s.Sample must not include claude-only streaming field", s.ID)
		}
	}
	if !strings.Contains(ChatGPT.Sample, "labels.includes('Stop')") || !strings.Contains(ChatGPT.Sample, "labels.includes('Send')") {
		t.Error("chatgpt.Sample must check exact-case form button labels")
	}
	if !strings.Contains(Mistral.Sample, "clean(e.innerText)") || !strings.Contains(Mistral.Sample, `button[type="submit"]`) {
		t.Error("mistral.Sample must preserve timestamp cleaner and submitReady check")
	}
}

func TestSendScriptConfirmation(t *testing.T) {
	// Insight 74963e77: the post-click confirmation must be evidence-based,
	// not a static pathname match. A pathname check is already true on any
	// follow-up turn (you are already in /chat/...), so the send script
	// returned ok:true even when the click did nothing. The fix captures
	// pre-click state (composer text length, stop-button presence, URL) and
	// passes only when a post-click read shows a delta.
	asyncSites := []*Site{Claude, Gemini, Mistral}
	for _, s := range asyncSites {
		for _, tok := range []string{
			"(async () => {",
			"__COMPOSER__",
			"setTimeout(r, 350)",
			// Pre-click state capture:
			"const before = (c.innerText || '').length;",
			"const stopBefore =",
			"const urlBefore = location.href;",
			// Post-click delta evidence:
			"const cleared = before > 0 && (c.innerText || '').length < before;",
			"const newStop = stopAfter && !stopBefore;",
			"const urlChanged = location.href !== urlBefore;",
			// The confirmation condition uses deltas, not a static pathname:
			"if (cleared || newStop || urlChanged",
			"return JSON.stringify({ok: false, why: 'the click did not take yet'});",
		} {
			if !strings.Contains(s.Send, tok) {
				t.Errorf("%s.Send missing %q", s.ID, tok)
			}
		}
		// The old static pathname match must NOT appear as a confirmation
		// condition. These expressions are already true on follow-up turns.
		for _, stale := range []string{
			"const moved =",
			"if (moved || stopping || cleared)",
			"location.pathname !== '/new'",
			`/^\/chat\//.test(location.pathname)`,
			`/^\/app\/[0-9a-f-]{8,}/.test(location.pathname)`,
			`/^\/work\/[0-9a-f-]{8,}/.test(location.pathname)`,
		} {
			if strings.Contains(s.Send, stale) {
				t.Errorf("%s.Send still has static pathname check %q", s.ID, stale)
			}
		}
	}
	// Claude supplies a per-site hook: its streaming indicator is additional
	// evidence the send took effect.
	if !strings.Contains(Claude.Send, "data-is-streaming") {
		t.Error("claude.Send must include its streaming indicator as per-site evidence")
	}
	if strings.Contains(ChatGPT.Send, "async") || strings.Contains(ChatGPT.Send, "setTimeout") {
		t.Error("chatgpt.Send must stay synchronous without a 350ms wait")
	}
	if !strings.Contains(ChatGPT.Send, "=== 'Send'") {
		t.Error("chatgpt.Send must match exact-case 'Send'")
	}
}

// TestConfirmSendBlockEvidenceBased verifies the shared confirmSendBlock
// generates pre/post delta checks, not a static pathname match. This is the
// unit-level guard for insight 74963e77.
func TestConfirmSendBlockEvidenceBased(t *testing.T) {
	block := confirmSendBlock("")
	for _, tok := range []string{
		"const before = (c.innerText || '').length;",
		"const stopBefore =",
		"const urlBefore = location.href;",
		"send.click();",
		"setTimeout(r, 350)",
		"const cleared = before > 0 && (c.innerText || '').length < before;",
		"const stopAfter =",
		"const newStop = stopAfter && !stopBefore;",
		"const urlChanged = location.href !== urlBefore;",
		"if (cleared || newStop || urlChanged) return JSON.stringify({ok: true});",
		"return JSON.stringify({ok: false, why: 'the click did not take yet'});",
	} {
		if !strings.Contains(block, tok) {
			t.Errorf("confirmSendBlock(\"\") missing %q", tok)
		}
	}
	// No static pathname match:
	if strings.Contains(block, "const moved =") || strings.Contains(block, "location.pathname") {
		t.Error("confirmSendBlock(\"\") must not contain a static pathname check")
	}

	// With a per-site hook, the hook appears as additional evidence:
	block2 := confirmSendBlock(`!!document.querySelector('[data-is-streaming="true"]')`)
	if !strings.Contains(block2, `const extra = !!document.querySelector('[data-is-streaming="true"]');`) {
		t.Error("confirmSendBlock with hook must declare the extra evidence")
	}
	if !strings.Contains(block2, "if (cleared || newStop || urlChanged || extra) return JSON.stringify({ok: true});") {
		t.Error("confirmSendBlock with hook must include extra in the condition")
	}
}

func TestStopScriptMissingButtonResponses(t *testing.T) {
	if !strings.Contains(Gemini.Stop, "if (!stop) return JSON.stringify({ok: true});") {
		t.Error("gemini.Stop must return ok:true when no stop button exists")
	}
	if !strings.Contains(Gemini.Stop, "getBoundingClientRect().width > 0") {
		t.Error("gemini.Stop must filter for visible buttons")
	}
	for _, s := range []*Site{Claude, Mistral} {
		if !strings.Contains(s.Stop, "if (!stop) return JSON.stringify({ok: false, why: 'no stop control'});") {
			t.Errorf("%s.Stop must return no stop control error when missing", s.ID)
		}
		if !strings.Contains(s.Stop, "getBoundingClientRect().width > 0") {
			t.Errorf("%s.Stop must filter for visible buttons", s.ID)
		}
	}
	for _, label := range []string{`"stop generation"`, `"stop"`, `"cancel"`, `"arrêter"`, `"annuler"`} {
		if !strings.Contains(Mistral.Stop, label) {
			t.Errorf("mistral.Stop missing label %s", label)
		}
	}
	if !strings.Contains(ChatGPT.Stop, "if (!stop) return JSON.stringify({ok: false, why: 'no stop control'});") {
		t.Error("chatgpt.Stop must return no stop control error when missing")
	}
	if !strings.Contains(ChatGPT.Stop, "=== 'Stop'") {
		t.Error("chatgpt.Stop must match exact-case 'Stop'")
	}
	if strings.Contains(ChatGPT.Stop, "getBoundingClientRect") {
		t.Error("chatgpt.Stop must not add a visibility filter")
	}
}

// The read-old / write-new contract for the two site names.
func TestNewSiteEnvNamesAreHonoured(t *testing.T) {
	t.Setenv("DIA_SITE", "")
	t.Setenv("HANDCIUM_SITE", "mistral")
	if got := siteID(t); got != "mistral" {
		t.Fatalf("HANDCIUM_SITE: Get(\"\") = %q, want mistral", got)
	}
	t.Setenv("DIA_SITE", "claude")
	if got := siteID(t); got != "mistral" {
		t.Fatalf("HANDCIUM_SITE must win over DIA_SITE: got %q, want mistral", got)
	}
	t.Setenv("HANDCIUM_SITE", "")
	if got := siteID(t); got != "claude" {
		t.Fatalf("DIA_SITE claude must keep working: got %q", got)
	}

	t.Setenv("DIA_SITES", "")
	t.Setenv("HANDCIUM_SITES", "gemini")
	if ids := enabledIDs(); !ids["gemini"] {
		t.Fatalf("HANDCIUM_SITES gemini not enabled: %v", ids)
	}
	t.Setenv("DIA_SITES", "claude")
	if ids := enabledIDs(); !ids["gemini"] || ids["claude"] {
		t.Fatalf("HANDCIUM_SITES must win over DIA_SITES: %v", ids)
	}
	t.Setenv("HANDCIUM_SITES", "")
	if ids := enabledIDs(); !ids["claude"] || ids["gemini"] {
		t.Fatalf("DIA_SITES claude must keep working alone: %v", ids)
	}
}

func siteID(t *testing.T) string {
	t.Helper()
	s, err := Get("")
	if err != nil {
		t.Fatalf("Get(\"\") error: %v", err)
	}
	return s.ID
}

func enabledIDs() map[string]bool {
	out := map[string]bool{}
	for _, s := range Enabled() {
		out[s.ID] = true
	}
	return out
}
