package email

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Incoming HTML email is untrusted. It is made safe in two independent layers:
//
//  1. SanitizeEmailHTML (this file) rebuilds the document from an allowlist of
//     elements and attributes. Scripts, event handlers, forms, frames, embedded
//     objects, SVG/MathML, <meta>/<base>/<link> and dangerous URLs are removed.
//  2. The sanitized document is only ever served with a Content-Security-Policy
//     that sandboxes it (no scripts, opaque origin, no forms) and blocks every
//     network request except, when the reader opts in, remote images.
//
// Either layer alone stops scripts from running; together they keep opening an
// email safe even if a browser or this sanitizer has a bug.

// InlineImage is an attachment that an HTML email references through cid:.
type InlineImage struct {
	ContentID string
	MIMEType  string
	Data      []byte
}

// SanitizedEmail is the safe document plus what the reader UI needs to know.
type SanitizedEmail struct {
	HTML            string
	HasRemoteImages bool
}

const (
	maxInlineImageBytes      = 5 << 20
	maxInlineImagesTotalSize = 15 << 20
)

// Elements removed together with everything inside them.
var droppedElements = map[atom.Atom]bool{
	atom.Script: true, atom.Noscript: true, atom.Iframe: true, atom.Frame: true,
	atom.Frameset: true, atom.Noframes: true, atom.Object: true, atom.Embed: true,
	atom.Applet: true, atom.Param: true, atom.Base: true, atom.Meta: true,
	atom.Link: true, atom.Title: true, atom.Svg: true, atom.Math: true,
	atom.Template: true, atom.Input: true, atom.Textarea: true, atom.Select: true,
	atom.Option: true, atom.Optgroup: true, atom.Button: true, atom.Datalist: true,
	atom.Keygen: true, atom.Output: true, atom.Audio: true, atom.Video: true,
	atom.Source: true, atom.Track: true, atom.Canvas: true, atom.Dialog: true,
	atom.Xmp: true, atom.Plaintext: true, atom.Listing: true,
}

// Elements kept as they are (with filtered attributes).
var allowedElements = map[atom.Atom]bool{
	atom.A: true, atom.Abbr: true, atom.Address: true, atom.Article: true,
	atom.Aside: true, atom.B: true, atom.Bdi: true, atom.Bdo: true, atom.Big: true,
	atom.Blockquote: true, atom.Br: true, atom.Caption: true, atom.Center: true,
	atom.Cite: true, atom.Code: true, atom.Col: true, atom.Colgroup: true,
	atom.Dd: true, atom.Del: true, atom.Details: true, atom.Dfn: true, atom.Div: true,
	atom.Dl: true, atom.Dt: true, atom.Em: true, atom.Figcaption: true,
	atom.Figure: true, atom.Font: true, atom.Footer: true, atom.H1: true, atom.H2: true,
	atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true, atom.Header: true,
	atom.Hr: true, atom.I: true, atom.Img: true, atom.Ins: true, atom.Kbd: true,
	atom.Li: true, atom.Main: true, atom.Mark: true, atom.Nav: true, atom.Ol: true,
	atom.P: true, atom.Pre: true, atom.Q: true, atom.Rp: true, atom.Rt: true,
	atom.Ruby: true, atom.S: true, atom.Samp: true, atom.Section: true,
	atom.Small: true, atom.Span: true, atom.Strike: true, atom.Strong: true,
	atom.Style: true, atom.Sub: true, atom.Summary: true, atom.Sup: true,
	atom.Table: true, atom.Tbody: true, atom.Td: true, atom.Tfoot: true, atom.Th: true,
	atom.Thead: true, atom.Time: true, atom.Tr: true, atom.Tt: true, atom.U: true,
	atom.Ul: true, atom.Var: true, atom.Wbr: true, atom.Label: true,
	atom.Html: true, atom.Head: true, atom.Body: true,
}

// Presentational attributes common in email markup. URL-bearing attributes are
// handled separately and are never in this list.
var allowedAttributes = map[string]bool{
	"style": true, "class": true, "id": true, "dir": true, "lang": true,
	"title": true, "align": true, "valign": true, "bgcolor": true, "width": true,
	"height": true, "border": true, "cellpadding": true, "cellspacing": true,
	"color": true, "face": true, "size": true, "colspan": true, "rowspan": true,
	"nowrap": true, "alt": true, "start": true, "type": true, "span": true,
	"scope": true, "headers": true, "abbr": true, "datetime": true, "hspace": true,
	"vspace": true, "frame": true, "rules": true, "clear": true, "text": true,
	"link": true, "vlink": true, "alink": true, "role": true, "aria-label": true,
	"aria-hidden": true, "reversed": true, "open": true, "char": true,
	"charoff": true, "axis": true, "noshade": true,
}

var (
	// CSS constructs that can run code (legacy IE/Firefox) or pull in other
	// stylesheets. CSP already blocks them; removing them is defense in depth.
	cssDangerousPattern = regexp.MustCompile(`(?i)(expression\s*\(|javascript\s*:|vbscript\s*:|-moz-binding|behavior\s*:|@import[^;]*;?|@charset[^;]*;?|@namespace[^;]*;?)`)
	cssURLPattern       = regexp.MustCompile(`(?i)url\(\s*(['"]?)(.*?)(['"]?)\s*\)`)
	cssCommentPattern   = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	cssEscapePattern    = regexp.MustCompile(`\\[0-9a-fA-F]{1,6}\s?|\\.`)
)

type sanitizer struct {
	inline          map[string]InlineImage
	inlineBytesUsed int
	hasRemoteImages bool
	styles          []string
}

// SanitizeEmailHTML returns a safe, standalone HTML document for an email body.
func SanitizeEmailHTML(raw string, inline []InlineImage) SanitizedEmail {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return SanitizedEmail{HTML: plainDocument(raw)}
	}

	s := &sanitizer{inline: make(map[string]InlineImage, len(inline))}
	for _, image := range inline {
		id := normalizeContentID(image.ContentID)
		if id != "" {
			s.inline[id] = image
		}
	}

	var body *html.Node
	var walkFind func(*html.Node)
	walkFind = func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == atom.Body && body == nil {
			body = n
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkFind(c)
		}
	}
	walkFind(doc)

	// Collect <style> from anywhere (head or body) before cleaning.
	var collectStyles func(*html.Node)
	collectStyles = func(n *html.Node) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode && c.Namespace != "" {
				// SVG/MathML content is dropped entirely later; never take
				// styles out of it (a classic mutation-XSS hiding place).
				c = next
				continue
			}
			if c.Type == html.ElementNode && c.DataAtom == atom.Style {
				var text strings.Builder
				for t := c.FirstChild; t != nil; t = t.NextSibling {
					if t.Type == html.TextNode {
						text.WriteString(t.Data)
					}
				}
				s.styles = append(s.styles, s.sanitizeCSS(text.String()))
				n.RemoveChild(c)
			} else {
				collectStyles(c)
			}
			c = next
		}
	}
	collectStyles(doc)

	if body == nil {
		body = &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	}
	s.cleanChildren(body)
	bodyAttrs := s.cleanAttributes(body)

	var out bytes.Buffer
	out.WriteString("<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\">")
	out.WriteString("<meta name=\"referrer\" content=\"no-referrer\">")
	out.WriteString("<style>")
	out.WriteString(baseEmailCSS)
	out.WriteString("</style>")
	for _, style := range s.styles {
		if strings.TrimSpace(style) == "" {
			continue
		}
		out.WriteString("<style>")
		out.WriteString(style)
		out.WriteString("</style>")
	}
	out.WriteString("</head>")

	body.Attr = bodyAttrs
	if err := html.Render(&out, body); err != nil {
		return SanitizedEmail{HTML: plainDocument(raw)}
	}
	out.WriteString("</html>")
	return SanitizedEmail{HTML: out.String(), HasRemoteImages: s.hasRemoteImages}
}

// baseEmailCSS gives emails the white canvas they are designed for, without
// overriding the email's own styles (which come later in the cascade).
const baseEmailCSS = `html{background:#fff;color:#1f1f1f;color-scheme:light}` +
	`body{margin:16px;font-family:system-ui,-apple-system,"Segoe UI",Roboto,Arial,sans-serif;` +
	`font-size:14px;line-height:1.5;overflow-wrap:anywhere}` +
	`img{max-width:100%}table{max-width:100%}pre{white-space:pre-wrap}`

func (s *sanitizer) cleanChildren(n *html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		switch c.Type {
		case html.TextNode:
			// Text is escaped when rendered.
		case html.ElementNode:
			if c.Namespace != "" || droppedElements[c.DataAtom] {
				n.RemoveChild(c)
				break
			}
			if !allowedElements[c.DataAtom] || c.DataAtom == atom.Html ||
				c.DataAtom == atom.Head || c.DataAtom == atom.Body || c.DataAtom == atom.Style {
				// Unknown or structural element inside the body: keep its
				// content but not the element itself.
				s.cleanChildren(c)
				for child := c.FirstChild; child != nil; {
					following := child.NextSibling
					c.RemoveChild(child)
					n.InsertBefore(child, c)
					child = following
				}
				n.RemoveChild(c)
				break
			}
			c.Attr = s.cleanAttributes(c)
			s.cleanChildren(c)
		default:
			// Comments, doctypes and processing instructions are dropped.
			n.RemoveChild(c)
		}
		c = next
	}
}

func (s *sanitizer) cleanAttributes(n *html.Node) []html.Attribute {
	cleaned := make([]html.Attribute, 0, len(n.Attr)+2)
	for _, attribute := range n.Attr {
		if attribute.Namespace != "" {
			continue
		}
		key := strings.ToLower(attribute.Key)
		switch {
		case key == "href" && n.DataAtom == atom.A:
			if safe, ok := safeLinkURL(attribute.Val); ok {
				cleaned = append(cleaned, html.Attribute{Key: "href", Val: safe})
			}
		case key == "src" && n.DataAtom == atom.Img:
			if safe, ok := s.safeImageURL(attribute.Val); ok {
				cleaned = append(cleaned, html.Attribute{Key: "src", Val: safe})
			}
		case key == "background":
			if safe, ok := s.safeImageURL(attribute.Val); ok {
				cleaned = append(cleaned, html.Attribute{Key: "background", Val: safe})
			}
		case key == "style":
			if style := s.sanitizeCSS(attribute.Val); strings.TrimSpace(style) != "" {
				cleaned = append(cleaned, html.Attribute{Key: "style", Val: style})
			}
		case allowedAttributes[key]:
			cleaned = append(cleaned, html.Attribute{Key: key, Val: attribute.Val})
		}
	}
	if n.DataAtom == atom.A {
		// Links always open outside the sandboxed frame and never leak the
		// reader's page as a referrer.
		cleaned = append(cleaned,
			html.Attribute{Key: "target", Val: "_blank"},
			html.Attribute{Key: "rel", Val: "noopener noreferrer nofollow"},
		)
	}
	return cleaned
}

func safeLinkURL(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" || strings.HasPrefix(value, "#") {
		return "", false
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "mailto", "tel":
		return parsed.String(), true
	default:
		return "", false
	}
}

func (s *sanitizer) safeImageURL(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	lower := strings.ToLower(value)
	switch {
	case strings.HasPrefix(lower, "cid:"):
		return s.inlineDataURL(value[4:])
	case strings.HasPrefix(lower, "data:image/"):
		if strings.HasPrefix(lower, "data:image/svg") {
			return "", false
		}
		return value, true
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" {
			return "", false
		}
		s.hasRemoteImages = true
		return parsed.String(), true
	case strings.HasPrefix(lower, "//"):
		parsed, err := url.Parse("https:" + value)
		if err != nil || parsed.Host == "" {
			return "", false
		}
		s.hasRemoteImages = true
		return parsed.String(), true
	default:
		return "", false
	}
}

func (s *sanitizer) inlineDataURL(contentID string) (string, bool) {
	image, ok := s.inline[normalizeContentID(contentID)]
	if !ok || !safeInlineImageType(image.MIMEType) {
		return "", false
	}
	if len(image.Data) > maxInlineImageBytes || s.inlineBytesUsed+len(image.Data) > maxInlineImagesTotalSize {
		return "", false
	}
	s.inlineBytesUsed += len(image.Data)
	return "data:" + strings.ToLower(image.MIMEType) + ";base64," + base64.StdEncoding.EncodeToString(image.Data), true
}

func safeInlineImageType(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp", "image/bmp", "image/avif":
		return true
	default:
		return false
	}
}

func normalizeContentID(id string) string {
	id = strings.TrimSpace(id)
	if unescaped, err := url.PathUnescape(id); err == nil {
		id = unescaped
	}
	return strings.ToLower(strings.Trim(id, "<> "))
}

func (s *sanitizer) sanitizeCSS(css string) string {
	css = cssCommentPattern.ReplaceAllString(css, "")
	// CSS escapes (\65 xpression) could hide the patterns below, so resolve
	// them to plain characters before checking.
	css = cssEscapePattern.ReplaceAllStringFunc(css, decodeCSSEscape)
	css = cssDangerousPattern.ReplaceAllString(css, "")
	css = cssURLPattern.ReplaceAllStringFunc(css, func(match string) string {
		parts := cssURLPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return "none"
		}
		if safe, ok := s.safeImageURL(parts[2]); ok {
			return `url("` + strings.NewReplacer(`"`, "%22", `\`, "%5C", "\n", "", "\r", "").Replace(safe) + `")`
		}
		return "none"
	})
	// A style element's text is rendered raw, so it must never be able to
	// close the element and start markup.
	css = strings.NewReplacer("<", "", ">", " ").Replace(css)
	return css
}

func decodeCSSEscape(escape string) string {
	body := strings.TrimSpace(escape[1:])
	if body == "" {
		return ""
	}
	var value rune
	for _, char := range body {
		switch {
		case char >= '0' && char <= '9':
			value = value*16 + char - '0'
		case char >= 'a' && char <= 'f':
			value = value*16 + char - 'a' + 10
		case char >= 'A' && char <= 'F':
			value = value*16 + char - 'A' + 10
		default:
			// "\x" escapes a single literal character.
			return string(char)
		}
	}
	if value == 0 || value > 0x10FFFF {
		return ""
	}
	return string(value)
}

func plainDocument(text string) string {
	return "<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\"><style>" + baseEmailCSS +
		"</style></head><body><pre>" + html.EscapeString(text) + "</pre></body></html>"
}

// HTMLToText turns an HTML email into readable plain text for previews,
// search and reply quoting.
func HTMLToText(raw string) string {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return ""
	}
	var out strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.Script, atom.Style, atom.Head, atom.Noscript, atom.Template, atom.Svg:
				return
			case atom.Br:
				out.WriteString("\n")
				return
			case atom.Img:
				for _, attribute := range n.Attr {
					if attribute.Key == "alt" && strings.TrimSpace(attribute.Val) != "" {
						out.WriteString(strings.TrimSpace(attribute.Val))
					}
				}
				return
			}
		}
		if n.Type == html.TextNode {
			if strings.TrimLeft(n.Data, " \t\r\n") != n.Data {
				out.WriteString(" ")
			}
			out.WriteString(strings.Join(strings.Fields(n.Data), " "))
			if strings.HasSuffix(n.Data, " ") || strings.HasSuffix(n.Data, "\n") {
				out.WriteString(" ")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			switch n.DataAtom {
			case atom.P, atom.Div, atom.Tr, atom.Li, atom.H1, atom.H2, atom.H3, atom.H4,
				atom.H5, atom.H6, atom.Table, atom.Blockquote, atom.Section, atom.Header,
				atom.Footer, atom.Article, atom.Hr, atom.Pre, atom.Ul, atom.Ol:
				out.WriteString("\n")
			case atom.Td, atom.Th:
				out.WriteString(" ")
			}
		}
	}
	walk(doc)

	lines := strings.Split(out.String(), "\n")
	cleaned := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !blank && len(cleaned) > 0 {
				cleaned = append(cleaned, "")
			}
			blank = true
			continue
		}
		blank = false
		cleaned = append(cleaned, line)
	}
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}
