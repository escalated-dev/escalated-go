package email

import (
	"bytes"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Quoted history on emailed replies.
//
// The cut is made at the earliest of:
//
//  1. the marker line every notification carries while agent replies or
//     requester stripping are on: "##- Reply above this line -##" (any line
//     between "##-" and "-##" counts, so a translated marker works too);
//  2. a "-----Original Message-----" line (Outlook desktop, Lotus);
//  3. an "On <date>, <name> wrote:" line (Gmail, Apple Mail, Thunderbird),
//     also when a client wraps it over two or three lines or quotes it
//     with ">";
//  4. an Outlook header block: a "From:" line followed within four lines
//     by "Sent:" or "Date:", together with the "____" rule above it.
//
// Lines 2 to 4 are also matched in German, French, Spanish, Dutch and
// Italian. Text above the cut is kept as written. If nothing is left above
// the cut (someone replied below the quote), the body is kept whole when
// keepWholeIfEmpty is set, rather than losing what they wrote.
//
// HTML bodies are cut in the parsed document: at the first quote container
// Gmail, Apple Mail or Outlook writes (gmail_quote, blockquote type=cite,
// divRplyFwdMsg, the Outlook border-top header div) or the first text
// matching the lines above. The markup above the cut keeps its formatting.
//
// Agent replies pass keepWholeIfEmpty false, so a reply with nothing above
// the quote comes back empty and is rejected instead of posting the quoted
// notification back to the customer.

// ReplyMarkerText is the marker line put at the top of notifications while
// agent replies or requester stripping are on.
const ReplyMarkerText = "##- Reply above this line -##"

var (
	quoteMarkerPattern   = regexp.MustCompile(`^[\s>\x{FEFF}\x{200B}]*##-.*-##\s*$`)
	quoteOriginalPattern = regexp.MustCompile(`(?i)^[\s>]*-{2,}\s*(Original Message|Ursprüngliche Nachricht|Message d'origine|Mensaje original|Oorspronkelijk bericht|Messaggio originale)\s*-{2,}\s*$`)
	quoteWrotePattern    = regexp.MustCompile(`(?i)^[\s>]*(On|Am|Le|El|Op|Il)\s.+(wrote|schrieb|a écrit|escribió|schreef|ha scritto)\s*:\s*$`)
	quoteWroteStart      = regexp.MustCompile(`(?i)^[\s>]*(On|Am|Le|El|Op|Il)\s.+`)
	quoteWroteEnd        = regexp.MustCompile(`(?i)(wrote|schrieb|a écrit|escribió|schreef|ha scritto)\s*:\s*$`)
	quoteHeaderFrom      = regexp.MustCompile(`(?i)^[\s>]*\*?(From|Von|De|Van|Da)\s*:\*?\s*\S`)
	quoteHeaderSent      = regexp.MustCompile(`(?i)^[\s>]*\*?(Sent|Date|Gesendet|Datum|Envoyé|Enviado|Fecha|Verzonden|Inviato|Data)\s*:\*?\s*\S`)
	quoteRulePattern     = regexp.MustCompile(`^[\s>]*_{8,}\s*$`)
	lineBreakPattern     = regexp.MustCompile(`\r\n|\r|\n`)
)

// phpTrimChars are the characters PHP's trim() removes, which the
// reference implementation uses.
const phpTrimChars = " \t\n\r\x00\x0B"

// StripQuotedText cuts quoted history from a plain-text body.
func StripQuotedText(text string, keepWholeIfEmpty bool) string {
	lines := lineBreakPattern.Split(text, -1)
	cut, ok := quoteCutLine(lines)
	if !ok {
		return text
	}
	kept := strings.TrimRight(strings.Join(lines[:cut], "\n"), phpTrimChars)
	if strings.Trim(kept, phpTrimChars) == "" {
		if keepWholeIfEmpty {
			return text
		}
		return ""
	}
	return kept
}

// StripQuotedHTML cuts quoted history from an HTML body. A full document
// is cut inside its <body>; what is kept is that body's markup.
func StripQuotedHTML(body string, keepWholeIfEmpty bool) string {
	if strings.TrimSpace(body) == "" {
		return body
	}
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return body
	}
	root := findElement(doc, atom.Body)
	if root == nil {
		return body
	}
	start := firstQuoteNode(root)
	if start == nil {
		return body
	}
	removeFrom(start, root)

	var buf bytes.Buffer
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return body
		}
	}
	kept := strings.TrimRight(buf.String(), phpTrimChars)
	if strings.TrimSpace(htmlText(root)) == "" {
		if keepWholeIfEmpty {
			return body
		}
		return ""
	}
	return kept
}

// quoteCutLine returns the index of the first line of quoted history.
func quoteCutLine(lines []string) (int, bool) {
	count := len(lines)
	for i, line := range lines {
		if quoteMarkerPattern.MatchString(line) || quoteOriginalPattern.MatchString(line) {
			return includeRuleAbove(lines, i), true
		}
		if quoteWrotePattern.MatchString(line) {
			return i, true
		}
		// Gmail wraps a long attribution: "On ..., Name <" / "address> wrote:".
		if quoteWroteStart.MatchString(line) {
			for j := i + 1; j <= min(i+2, count-1); j++ {
				if strings.Trim(lines[j], phpTrimChars) == "" {
					break
				}
				if quoteWroteEnd.MatchString(lines[j]) {
					return i, true
				}
			}
		}
		if quoteHeaderFrom.MatchString(line) {
			for j := i + 1; j <= min(i+4, count-1); j++ {
				if quoteHeaderSent.MatchString(lines[j]) {
					return includeRuleAbove(lines, i), true
				}
			}
		}
	}
	return 0, false
}

// includeRuleAbove moves a cut up to an Outlook "________" rule just above
// it, skipping blank lines between them.
func includeRuleAbove(lines []string, index int) int {
	for k := index - 1; k >= 0; k-- {
		if strings.Trim(lines[k], phpTrimChars) == "" {
			continue
		}
		if quoteRulePattern.MatchString(lines[k]) {
			return k
		}
		return index
	}
	return index
}

func findElement(n *html.Node, a atom.Atom) *html.Node {
	if n.Type == html.ElementNode && n.DataAtom == a {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findElement(c, a); found != nil {
			return found
		}
	}
	return nil
}

// firstQuoteNode walks the tree in document order and returns the first
// quote container or text node that starts the quoted history.
func firstQuoteNode(root *html.Node) *html.Node {
	var found *html.Node
	var walk func(n *html.Node) bool
	walk = func(n *html.Node) bool {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && isQuoteContainer(c) {
				found = c
				return true
			}
			if c.Type == html.TextNode {
				for _, line := range lineBreakPattern.Split(c.Data, -1) {
					if quoteMarkerPattern.MatchString(line) || quoteOriginalPattern.MatchString(line) || quoteWrotePattern.MatchString(line) {
						found = c
						return true
					}
				}
			}
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(root)
	return found
}

var whitespacePattern = regexp.MustCompile(`\s+`)

func isQuoteContainer(n *html.Node) bool {
	tag := strings.ToLower(n.Data)
	class := " " + strings.ToLower(attr(n, "class")) + " "
	id := strings.ToLower(attr(n, "id"))
	style := strings.ToLower(whitespacePattern.ReplaceAllString(attr(n, "style"), ""))
	return strings.Contains(class, " gmail_quote ") || // Gmail
		(tag == "blockquote" && strings.EqualFold(attr(n, "type"), "cite")) || // Apple Mail, Thunderbird
		strings.Contains(class, " moz-cite-prefix ") || // Thunderbird attribution
		id == "divrplyfwdmsg" || id == "appendonsend" || // Outlook on the web / new Outlook
		strings.Contains(class, " outlookmessageheader ") ||
		(tag == "div" && strings.Contains(style, "border:none;border-top:solid")) // Outlook desktop header block
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// removeFrom removes a node and everything after it in document order, up
// to the root.
func removeFrom(node, root *html.Node) {
	current := node
	for current != nil && current != root {
		parent := current.Parent
		for current.NextSibling != nil {
			parent.RemoveChild(current.NextSibling)
		}
		if current == node {
			parent.RemoveChild(current)
		}
		current = parent
	}
}

// htmlText is the text of a node and its descendants.
func htmlText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}
