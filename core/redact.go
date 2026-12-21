package core

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Redaction: secret-shaped runs become "<redacted: family>", never a prefix
// of the value. Behind the named families sits one generic backstop — any
// 32+ char URL-safe run mixing letters and digits — which over-redacts on
// purpose: a redacted digest is recoverable, a printed credential is not.
// Go's RE2 has no lookahead or lookbehind, so the two Python patterns that
// used them (openai sk- negative lookahead, path-span lookbehinds) are
// spelled with explicit checks below, same matches.

// PEM blocks first: multi-line, so the body is not picked apart first.
var pemRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

var urlUserinfoRe = regexp.MustCompile("([A-Za-z][A-Za-z0-9+.\\-]*://)([^/\\s?#@<>\"'`]+)@")

var urlParamRe = regexp.MustCompile(`(?i)([?&;](?:token|access_token|refresh_token|api_key|apikey|key|secret|client_secret|password|passwd|auth|sig|signature|x-amz-signature)=)([A-Za-z0-9_\-+/=]{16,})`)

var prefixedRes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"anthropic-key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{16,}`)},
	{"openai-key", regexp.MustCompile(`sk-[A-Za-z0-9_\-]{20,}`)},
	{"github-token", regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)},
	{"slack-token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9\-]{10,}`)},
	{"google-api-key", regexp.MustCompile(`AIza[A-Za-z0-9_\-]{30,}`)},
	{"aws-key", regexp.MustCompile(`(?:AKIA|ASIA)[A-Z0-9]{16}`)},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`)},
}

var genericRunRe = regexp.MustCompile(`[A-Za-z0-9_\-+/=]{32,}`)

var urlSpanRes = []*regexp.Regexp{
	regexp.MustCompile("[A-Za-z][A-Za-z0-9+.\\-]*://(?:<redacted: [a-z0-9\\-]+>|[^\\s<>\"'`])+"),
	regexp.MustCompile("\\bwww\\.(?:<redacted: [a-z0-9\\-]+>|[^\\s<>\"'`])+"),
}

// Path spans, without Python's lookbehind; prev-char checks replace it.
var absPathRe = regexp.MustCompile(`(?:~|\.{1,2})?(?:/[A-Za-z0-9._+@%\-]+){2,}/?`)
var relPathRe = regexp.MustCompile(`(?:[A-Za-z0-9._\-]+/){2,}[A-Za-z0-9._\-]*`)

var markerRe = regexp.MustCompile(`<redacted: ([a-z0-9\-]+)>`)

func isWordByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func mixedRun(run string) bool {
	hasLetter, hasDigit := false, false
	for _, r := range run {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
		}
		if r >= '0' && r <= '9' {
			hasDigit = true
		}
	}
	return hasLetter && hasDigit
}

func hasUpperLowerDigit(s string) bool {
	var hasUpper, hasLower, hasDigit bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= '0' && c <= '9':
			hasDigit = true
		}
	}
	return hasUpper && hasLower && hasDigit
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	n := float64(len(s))
	entropy := 0.0
	for _, c := range freq {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		entropy -= p * math.Log2(p)
	}
	return entropy
}

func isHighEntropyURLSecret(seg string) bool {
	if len(seg) < 24 || !hasUpperLowerDigit(seg) {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '+' || c == '='
		if !ok {
			return false
		}
	}
	return shannonEntropy(seg) >= 3.5
}

func looksLikeBase64WithSlash(s string) bool {
	if len(s) < 32 || !hasUpperLowerDigit(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '='
		if !ok {
			return false
		}
	}
	for _, part := range strings.Split(s, "/") {
		if hasUpperLowerDigit(part) {
			return true
		}
	}
	return shannonEntropy(s) >= 4.2
}

func isURLSep(c byte) bool {
	switch c {
	case '/', '?', '&', ';', '#', '=', ':':
		return true
	}
	return false
}

func redactURLTail(tail string) string {
	var out strings.Builder
	changed := false
	for i := 0; i < len(tail); {
		if strings.HasPrefix(tail[i:], "<redacted: ") {
			if end := strings.IndexByte(tail[i:], '>'); end > 0 {
				out.WriteString(tail[i : i+end+1])
				i += end + 1
				continue
			}
		}
		if isURLSep(tail[i]) {
			out.WriteByte(tail[i])
			i++
			continue
		}
		start := i
		for i < len(tail) && !isURLSep(tail[i]) && !strings.HasPrefix(tail[i:], "<redacted: ") {
			i++
		}
		seg := tail[start:i]
		trimmed := strings.TrimRight(seg, ".,);!]")
		if isHighEntropyURLSecret(trimmed) {
			out.WriteString("<redacted: long-token>")
			out.WriteString(seg[len(trimmed):])
			changed = true
		} else {
			out.WriteString(seg)
		}
	}
	if !changed {
		return tail
	}
	return out.String()
}

func redactURLSecrets(text string) string {
	out := text
	for _, re := range urlSpanRes {
		out = re.ReplaceAllStringFunc(out, func(u string) string {
			searchFrom := 0
			if idx := strings.Index(u, "://"); idx >= 0 {
				searchFrom = idx + 3
			}
			rel := strings.IndexAny(u[searchFrom:], "/?#")
			if rel < 0 {
				return u
			}
			splitAt := searchFrom + rel
			return u[:splitAt] + redactURLTail(u[splitAt:])
		})
	}
	return out
}

func overlapsSpan(spans [][2]int, start, end int) bool {
	for _, span := range spans {
		if start < span[1] && span[0] < end {
			return true
		}
	}
	return false
}

func redactGeneric(text string) string {
	spans := [][2]int{}
	for _, re := range urlSpanRes {
		for _, m := range re.FindAllStringIndex(text, -1) {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	for _, m := range absPathRe.FindAllStringIndex(text, -1) {
		if m[0] > 0 && (isWordByte(text[m[0]-1]) || text[m[0]-1] == '/' || text[m[0]-1] == '+' || text[m[0]-1] == '=') {
			continue // Python: (?<![\w/])
		}
		if m[1] < len(text) && (text[m[1]] == '+' || text[m[1]] == '=') {
			continue
		}
		if looksLikeBase64WithSlash(text[m[0]:m[1]]) {
			continue
		}
		spans = append(spans, [2]int{m[0], m[1]})
	}
	for _, m := range relPathRe.FindAllStringIndex(text, -1) {
		if m[0] > 0 && (isWordByte(text[m[0]-1]) || text[m[0]-1] == '/' || text[m[0]-1] == '.' || text[m[0]-1] == '+' || text[m[0]-1] == '=') {
			continue // Python: (?<![\w/.])
		}
		if m[1] < len(text) && (text[m[1]] == '+' || text[m[1]] == '=') {
			continue
		}
		if looksLikeBase64WithSlash(text[m[0]:m[1]]) {
			continue
		}
		spans = append(spans, [2]int{m[0], m[1]})
	}

	var out strings.Builder
	cursor := 0
	changed := false
	for _, m := range genericRunRe.FindAllStringIndex(text, -1) {
		run := text[m[0]:m[1]]
		if !mixedRun(run) || overlapsSpan(spans, m[0], m[1]) {
			continue
		}
		out.WriteString(text[cursor:m[0]])
		out.WriteString("<redacted: long-token>")
		cursor = m[1]
		changed = true
	}
	if !changed {
		return text
	}
	out.WriteString(text[cursor:])
	return out.String()
}

// Redact returns text with every secret-shaped run replaced by a marker.
func Redact(text string) string {
	if text == "" {
		return text
	}
	out := pemRe.ReplaceAllString(text, "<redacted: private-key-block>")
	out = urlUserinfoRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := urlUserinfoRe.FindStringSubmatch(m)
		return sub[1] + "<redacted: url-credentials>@"
	})
	out = urlParamRe.ReplaceAllStringFunc(out, func(m string) string {
		sub := urlParamRe.FindStringSubmatch(m)
		return sub[1] + "<redacted: long-token>"
	})
	for _, family := range prefixedRes {
		if family.name == "openai-key" {
			// Python: sk-(?!ant-)... — never relabel an anthropic key.
			out = family.re.ReplaceAllStringFunc(out, func(m string) string {
				if strings.HasPrefix(m, "sk-ant-") {
					return m
				}
				return "<redacted: openai-key>"
			})
			continue
		}
		out = family.re.ReplaceAllString(out, "<redacted: "+family.name+">")
	}
	out = redactURLSecrets(out)
	return redactGeneric(out)
}

// Snippet redacts, then cuts to n characters (ellipsis only when cut).
// Redact first: a cap first can slice a key in half and hide its prefix.
func Snippet(text string, n int) string {
	if text == "" {
		return text
	}
	out := Redact(text)
	runes := []rune(out)
	if len(runes) <= n {
		return out
	}
	if n < 0 {
		n = 0
	}
	return string(runes[:n]) + "..."
}

// LooksLikeSecret reports whether Redact would change text.
func LooksLikeSecret(text string) bool { return Redact(text) != text }

func markerCounts(text string) map[string]int {
	counts := map[string]int{}
	for _, name := range markerRe.FindAllStringSubmatch(text, -1) {
		counts[name[1]]++
	}
	return counts
}

func markerSummary(counts map[string]int) string {
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%d %s", counts[name], name))
	}
	return strings.Join(parts, ", ")
}

// RedactMain is the filter: redacted text on stdout, or --check's exit code
// (1 dirty, 0 clean, 2 bad option). args exclude the program name.
func RedactMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	check := false
	path := ""
	for _, arg := range args {
		switch {
		case arg == "--check":
			check = true
		case arg == "-h" || arg == "--help":
			fmt.Fprint(stdout, redactUsage)
			return 0
		case strings.HasPrefix(arg, "-") && arg != "-":
			fmt.Fprintf(stderr, "redact: unknown option %s\n", arg)
			return 2
		default:
			path = arg
		}
	}
	var text string
	if path != "" && path != "-" {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(stderr, "redact: %v\n", err)
			return 2
		}
		text = string(data)
	} else {
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
		var b strings.Builder
		for scanner.Scan() {
			b.WriteString(scanner.Text())
			b.WriteByte('\n')
		}
		text = b.String()
	}
	out := Redact(text)
	counts := markerCounts(out)
	if len(counts) > 0 {
		fmt.Fprintf(stderr, "redacted: %s\n", markerSummary(counts))
	}
	if check {
		if len(counts) > 0 {
			return 1
		}
		return 0
	}
	fmt.Fprint(stdout, out)
	if out != "" && !strings.HasSuffix(out, "\n") {
		fmt.Fprint(stdout, "\n")
	}
	return 0
}

const redactUsage = "usage: redact [--check] [path]\n" +
	"Redacted text on stdout; --check exits 1 if anything would be redacted, 0 if clean.\n"
