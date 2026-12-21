package sites

const geminiComposer = "((document.querySelector('[aria-label=\"Enter a prompt for Gemini\"]'))" +
	" || ([...document.querySelectorAll('[contenteditable=\"true\"]')]" +
	".find(e => e.getBoundingClientRect().width > 0)))"

var GeminiSample = buildSampleScript(sampleSpec{
	asstSelector: `.response-container-content`,
	titleRegex:   `/\s*-\s*Google Gemini\s*$/`,
	stopExpr:     anyLabel("stop response", "stop"),
	sendExpr:     anyLabel("send message", "send"),
})

var geminiSend = `(async () => {
  const vis = (b) => b.getBoundingClientRect().width > 0;
  const c = __COMPOSER__;
  if (!c) return JSON.stringify({ok: false, why: 'no composer'});
  let box = c;
  for (let i = 0; i < 6 && box.parentElement; i++) box = box.parentElement;
  const send = [...(box || document).querySelectorAll('button')]
    .filter(b => vis(b) && !b.disabled &&
      /send/i.test(b.getAttribute('aria-label') || '')).pop();
  if (!send) return JSON.stringify({ok: false, why: 'no enabled send button yet'});
` + confirmSendBlock("") + `
})()`

// Gemini's stop script answers ok whether or not a stop control was found,
// exactly as measured in Python; preserved verbatim.
var geminiStop = stopByLabels(true, "stop response", "stop")

// Gemini has no record script: none was measured, so this site takes the
// no-record path (page text after the hard settle, completion unstated).
var Gemini = &Site{
	ID:                "gemini",
	Home:              "https://gemini.google.com/app",
	ConvPattern:       `/app/([0-9a-f-]{8,})`,
	TitleStripPattern: `\s*-\s*Google Gemini\s*$`,
	LimitPatterns: []string{
		`you(?:'ve| have) reached .{0,40}limit`,
		`usage limit`,
		`rate limit`,
		`too many requests`,
		`try again (in|at) `,
		`limit (will )?reset`,
	},
	Composer:         geminiComposer,
	Sample:           GeminiSample,
	Type:             proseMirrorType,
	Send:             geminiSend,
	Stop:             geminiStop,
	Clear:            proseMirrorClear,
	Record:           "",
	RecordKind:       "",
	StatesCompletion: false,
}
