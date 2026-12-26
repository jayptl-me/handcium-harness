package sites

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ChatGPT writes answers for its own page: Markdown mixed with components such
// as <card>, <Link url={turn1search0.url.uri}> or <Cite refs=…/>, and even small
// loops. A client that shows Markdown would print them raw. Present turns such
// an answer into plain Markdown and keeps what a reader needs: the words, the
// numbers and the sources. Code is never touched.
func Present(text string, refs map[string]string) string {
	var out strings.Builder
	for i, part := range split(fenceRe, text) {
		if i%2 == 1 || !genuiRe.MatchString(part) {
			out.WriteString(part)
			continue
		}
		for k, p := range split(inlineRe, tickAttr.ReplaceAllString(part, "=\"\"")) {
			if k%2 == 0 {
				p = presentProse(p, refs)
			}
			out.WriteString(p)
		}
	}
	return out.String()
}

const attrs = `(?:"[^"]*"|'[^']*'|\{(?:[^{}]|\{(?:[^{}]|\{[^{}]*\})*\})*\}|[^<>"'{}])*`

var (
	fenceRe   = regexp.MustCompile("(?s)```.*?(?:```|$)|~~~.*?(?:~~~|$)")
	inlineRe  = regexp.MustCompile("`[^`\n]+`")
	tickAttr  = regexp.MustCompile("=\\{`[^`]*`\\}") // width={`…`}: a value, not code
	eachRe    = regexp.MustCompile(`(?s)\{#each\s+(\[.*?\])\s+as\s+(\w+)[^}]*\}(.*?)\{/each\}`)
	blockRe   = regexp.MustCompile(`\{[#:/](?:each|if|else|key|await|then|catch)\b[^{}]*\}`)
	citeRe    = regexp.MustCompile(`(?s)[ \t]*<Cite\b` + attrs + `(?:/>|>\s*</Cite>)`)
	markRe    = regexp.MustCompile("[ \t]*\uE200cite((?:\uE202[a-z0-9]+)+)\uE201")
	turnRe    = regexp.MustCompile(`turn\d+[a-z]+\d+`)
	linkRe    = regexp.MustCompile(`(?s)<(?:Link|link|a)\s+(` + attrs + `)>(.*?)</(?:Link|link|a)>`)
	urlRe     = regexp.MustCompile(`(?:url|href|to)=(?:\{?["']([^"']+)["']\}?|\{(turn\d+[a-z]+\d+)[^}]*\})`)
	buttonRe  = regexp.MustCompile(`(?s)<[Bb]utton\b(` + attrs + `)>(.*?)</[Bb]utton>`)
	openRe    = regexp.MustCompile(`https?://[^"'\s)]+`)
	imageRe   = regexp.MustCompile(`(?s)<(?:image|Image)\s+(` + attrs + `)/?>(?:</(?:image|Image)>)?`)
	srcRe     = regexp.MustCompile(`src=\{?["'](https?://[^"']+)["']`)
	altRe     = regexp.MustCompile(`alt=\{?["']([^"']*)["']`)
	titleRe   = regexp.MustCompile(`(?s)<title\b` + attrs + `>\s*(.*?)\s*</title>`)
	lineRe    = regexp.MustCompile(`(?s)<(row|grid-item|list-item)\b` + attrs + `>(.*?)</(?:row|grid-item|list-item)>`)
	spacerRe  = regexp.MustCompile(`\s*<spacer\b` + attrs + `/?>\s*`)
	knownRe   = regexp.MustCompile(`</?(?:card|grid|grid-item|row|col|column|columns|box|stack|flex|section|spacer|divider|icon|badge|text|title|caption|label|list|list-item|avatar|progress|tooltip|tabs|tab|image|chart|button)\b` + attrs + `/?>`)
	jsxRe     = regexp.MustCompile(`<([A-Z]\w*)\b(` + attrs + `)(/?)>`)
	stringRe  = regexp.MustCompile(`\{\s*"([^"{}]*)"\s*\}|\{\s*'([^'{}]*)'\s*\}`)
	keyRe     = regexp.MustCompile(`([{,]\s*)([A-Za-z_]\w*)\s*:`)
	newlineRe = regexp.MustCompile(`\n[ \t]*(?:\n[ \t]*)+`)
	genuiRe   = regexp.MustCompile("<(?:Cite|Link|card|grid|row|box|text|title|caption|button|Button|image|Image|icon|badge|divider)\\b|\\{#each|\uE200cite")
)

// split returns prose, code, prose, … so every odd part is code.
func split(code *regexp.Regexp, text string) []string {
	parts, at := []string{}, 0
	for _, m := range code.FindAllStringIndex(text, -1) {
		parts = append(parts, text[at:m[0]], text[m[0]:m[1]])
		at = m[1]
	}
	return append(parts, text[at:])
}

func presentProse(s string, refs map[string]string) string {
	if !genuiRe.MatchString(s) {
		return s
	}
	s = eachRe.ReplaceAllStringFunc(s, unrollEach)
	s = blockRe.ReplaceAllString(s, "")
	cite := func(m string) string { return sources(turnRe.FindAllString(m, -1), refs) }
	s = citeRe.ReplaceAllStringFunc(s, cite)
	s = markRe.ReplaceAllStringFunc(s, cite)
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		g := linkRe.FindStringSubmatch(m)
		u := urlRe.FindStringSubmatch(g[1])
		if u == nil {
			return g[2]
		}
		return link(g[2], first(u[1], refs[u[2]]))
	})
	s = buttonRe.ReplaceAllStringFunc(s, func(m string) string {
		g := buttonRe.FindStringSubmatch(m)
		return "\n" + link(knownRe.ReplaceAllString(g[2], ""), openRe.FindString(g[1]))
	})
	s = imageRe.ReplaceAllStringFunc(s, func(m string) string {
		src, alt := srcRe.FindStringSubmatch(m), altRe.FindStringSubmatch(m)
		if src == nil {
			return ""
		}
		return fmt.Sprintf("![%s](%s)", first(append(alt, "", "")[1], "picture"), src[1])
	})
	s = titleRe.ReplaceAllStringFunc(s, func(m string) string {
		t := titleRe.FindStringSubmatch(m)[1]
		if t == "" || strings.Contains(t, "**") {
			return t
		}
		return "**" + t + "**"
	})
	s = lineRe.ReplaceAllStringFunc(s, func(m string) string {
		g := lineRe.FindStringSubmatch(m)
		body := knownRe.ReplaceAllString(spacerRe.ReplaceAllString(g[2], ": "), "")
		body = strings.Join(strings.Fields(body), " ")
		if g[1] != "row" && body != "" {
			body = "- " + body
		}
		return body
	})
	s = undent(s)
	s = knownRe.ReplaceAllString(s, "")
	s = dropJSX(s)
	s = stringRe.ReplaceAllString(s, "$1$2")
	return newlineRe.ReplaceAllString(s, "\n\n")
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func link(label, target string) string {
	label = strings.Join(strings.Fields(label), " ")
	if target == "" || label == "" {
		return label
	}
	return "[" + label + "](" + cleanURL(target) + ")"
}

// cleanURL drops the marker the site adds to every address it hands out.
func cleanURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if !q.Has("utm_source") {
		return raw
	}
	q.Del("utm_source")
	u.RawQuery = q.Encode()
	return u.String()
}

// sources is " ([gumroad.com](…), [polar.sh](…))" for the known ones, one per
// address, and nothing for a reference whose address was not in the record.
func sources(keys []string, refs map[string]string) string {
	seen, links := map[string]bool{}, []string{}
	for _, k := range keys {
		u := cleanURL(refs[k])
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		name := u
		if p, err := url.Parse(u); err == nil && p.Host != "" {
			name = strings.TrimPrefix(p.Host, "www.")
		}
		links = append(links, "["+name+"]("+u+")")
	}
	if len(links) == 0 {
		return ""
	}
	return " (" + strings.Join(links, ", ") + ")"
}

// unrollEach writes a loop over a literal list out, one list line per item. It
// only fills in names and numbers; it never runs what the model wrote.
func unrollEach(m string) string {
	g := eachRe.FindStringSubmatch(m)
	var items []any
	literal := keyRe.ReplaceAllString(strings.ReplaceAll(g[1], "'", `"`), `$1"$2":`)
	if json.Unmarshal([]byte(literal), &items) != nil {
		return g[3]
	}
	expr := regexp.MustCompile(`\{\s*` + regexp.QuoteMeta(g[2]) + `(?:\.(\w+))?(?:\.toFixed\((\d)\)|\.toLocaleString\([^)]*\))?\s*\}`)
	var out strings.Builder
	for _, item := range items {
		// Boxes in a loop are drawn bars: their numbers are only widths.
		body := knownRe.ReplaceAllStringFunc(g[3], func(tag string) string {
			if strings.HasPrefix(tag, "<box") || strings.HasPrefix(tag, "</box") {
				return ""
			}
			return tag
		})
		body = expr.ReplaceAllStringFunc(body, func(e string) string {
			p := expr.FindStringSubmatch(e)
			v := item
			if p[1] != "" {
				fields, _ := item.(map[string]any)
				v = fields[p[1]]
			}
			n, isNumber := v.(float64)
			switch {
			case v == nil:
				return ""
			case isNumber && p[2] != "":
				digits, _ := strconv.Atoi(p[2])
				return strconv.FormatFloat(n, 'f', digits, 64)
			case isNumber:
				return strconv.FormatFloat(n, 'f', -1, 64)
			}
			return fmt.Sprint(v)
		})
		body = knownRe.ReplaceAllString(spacerRe.ReplaceAllString(body, ": "), "")
		out.WriteString("\n- " + strings.Join(strings.Fields(body), " "))
	}
	return out.String() + "\n\n"
}

var containerRe = regexp.MustCompile(`<(/?)(?:card|grid|col|column|columns|box|stack|flex|section|tabs|tab|list)\b` + attrs + `(/?)>`)

// undent removes the indentation inside components: four spaces would make a
// Markdown reader show the text as code.
func undent(s string) string {
	depth, lines := 0, strings.Split(s, "\n")
	for i, l := range lines {
		inside := depth > 0
		for _, m := range containerRe.FindAllStringSubmatch(l, -1) {
			switch {
			case m[1] == "/":
				depth = max(0, depth-1)
			case m[2] == "":
				depth++
			}
		}
		if inside {
			lines[i] = strings.TrimLeft(l, " \t")
		}
	}
	return strings.Join(lines, "\n")
}

// dropJSX removes unknown components, and only what surely is one: List<String>
// in a sentence stays.
func dropJSX(s string) string {
	closed := map[string]bool{}
	s = jsxRe.ReplaceAllStringFunc(s, func(m string) string {
		g := jsxRe.FindStringSubmatch(m)
		pair := strings.Contains(s, "</"+g[1]+">")
		if g[3] == "/" || strings.Contains(g[2], "=") || pair {
			closed[g[1]] = pair
			return ""
		}
		return m
	})
	for name, pair := range closed {
		if pair {
			s = strings.ReplaceAll(s, "</"+name+">", "")
		}
	}
	return s
}
