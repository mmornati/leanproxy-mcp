package mcp

import (
	"sync"

	"github.com/mmornati/leanproxy-mcp/pkg/bouncer"
	"github.com/mmornati/leanproxy-mcp/pkg/bouncer/injection"
)

// What the prompt-injection guard reads (issue #315).
//
// The guard classifies the decoded text of a message, never its raw JSON:
// every string literal in scope is decoded (JSON escapes resolved), strings
// that are themselves JSON documents (a tool's text content is often one)
// are opened up to maxNestedScanDepth levels, and the result is normalized
// by the classifier (injection.TextBuilder). Scope depends on the message:
//
//   - a request: every string of params, keys included;
//   - what a tool, a resource read or a prompt returns: every string value
//     of the result. That is the text (content[].text, resource.text,
//     contents[].text, messages[].content.text) and everything else an
//     upstream can fill in and a client may show or hand to its model: the
//     name, title, description and URI of a resource_link, resource.uri,
//     annotations, _meta, mime types. Keys are classified where the
//     upstream chooses them (structuredContent, _meta). Only binary
//     payloads are skipped: the "data" member of a content block and the
//     "blob" member of a resource, when they hold nothing but base64;
//   - a JSON-RPC error, for every method that is forwarded upstream:
//     error.message and every string of error.data;
//   - prompts/list, resources/list, resources/templates/list: each entry
//     is checked on its own (see injection_lists.go).
//
// Nothing is sampled: text longer than max_scan_bytes (256 KiB by
// default) is classified in windows of that size which overlap by
// injection.WindowOverlap, so an instruction placed after megabytes of padding
// is read like one at the top.

// scanKind is the kind of message being classified.
type scanKind int

const (
	scanNone scanKind = iota
	scanRequest
	scanTool
	scanResource
	scanPrompt
	// scanError: a JSON-RPC error object's data member (every string).
	scanError
	// scanList: prompts/list, resources/list, resources/templates/list.
	scanList
)

// maxNestedScanDepth is how many levels of JSON-inside-a-string are opened.
const maxNestedScanDepth = 3

// maxNestedScanBytes caps the decoded size of a string parsed as nested
// JSON; larger strings are classified as text.
const maxNestedScanBytes = 1 << 20

// segment is one in-scope string literal: its raw content bounds.
type segment struct {
	start, end int
	escaped    bool
	// routing marks request strings that select the target (tool name,
	// server, resource URI): classified, but never rewritten by redact.
	routing bool
}

func keyIs(e bouncer.JSONPathElem, k string) bool {
	return e.Index < 0 && string(e.Key) == k
}

// inScope reports whether string s of a message of kind k is classified.
// data is the document s belongs to.
func inScope(k scanKind, s bouncer.JSONString, data []byte) bool {
	p := s.Path
	switch k {
	case scanRequest, scanError:
		return true
	case scanTool, scanResource, scanPrompt, scanList:
		if s.IsKey {
			// Keys are schema, except where the upstream picks them.
			return len(p) > 1 && freeForm(p[:len(p)-1])
		}
		if k != scanList && !s.Escaped && binaryMember(p) && isBase64(data[s.Start:s.End]) {
			return false // payload of an image, audio or blob item
		}
		return true
	}
	return false
}

// binaryMember reports whether p is the "data" member of a content block
// or the "blob" member of a resource: content[i].data,
// content[i].resource.blob, contents[i].blob, messages[i].content.data,
// messages[i].content[j].data, messages[i].content.resource.blob.
func binaryMember(p []bouncer.JSONPathElem) bool {
	n := len(p)
	if n < 3 || (!keyIs(p[0], "content") && !keyIs(p[0], "contents") && !keyIs(p[0], "messages")) || p[1].Index < 0 {
		return false
	}
	rest := p[2 : n-1] // between the item and the member
	if keyIs(p[0], "messages") {
		if len(rest) == 0 || !keyIs(rest[0], "content") {
			return false
		}
		rest = rest[1:]
		if len(rest) > 0 && rest[0].Index >= 0 {
			rest = rest[1:]
		}
	}
	switch {
	case keyIs(p[n-1], "data"):
		return len(rest) == 0 && !keyIs(p[0], "contents")
	case keyIs(p[n-1], "blob"):
		if keyIs(p[0], "contents") {
			return len(rest) == 0
		}
		return len(rest) == 1 && keyIs(rest[0], "resource")
	}
	return false
}

// isBase64 reports whether raw holds only characters of the base64
// alphabets (standard and URL-safe) and padding.
func isBase64(raw []byte) bool {
	for _, c := range raw {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '+', c == '/', c == '=', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// freeForm reports whether p passes through a member whose content the
// upstream shapes freely (structuredContent, _meta).
func freeForm(p []bouncer.JSONPathElem) bool {
	for _, e := range p {
		if keyIs(e, "structuredContent") || keyIs(e, "_meta") {
			return true
		}
	}
	return false
}

// requestRouting reports whether request string s selects the target of the
// call (so the redact action leaves it alone).
func requestRouting(invokeEnvelope bool, s bouncer.JSONString) bool {
	if s.IsKey {
		return false
	}
	p := s.Path
	if len(p) == 1 {
		switch string(p[0].Key) {
		case "name", "uri", "server", "tool", "server_name", "tool_name":
			return p[0].Index < 0
		}
	}
	return invokeEnvelope && len(p) == 2 && keyIs(p[0], "arguments") && (keyIs(p[1], "server") || keyIs(p[1], "tool"))
}

// collectSegments returns the in-scope strings of data. ok is false when
// data is not valid JSON.
func collectSegments(data []byte, k scanKind, invokeEnvelope bool) (segs []segment, ok bool) {
	ok = bouncer.WalkJSONStrings(data, func(s bouncer.JSONString) {
		if !inScope(k, s, data) {
			return
		}
		segs = append(segs, segment{
			start: s.Start, end: s.End, escaped: s.Escaped,
			routing: k == scanRequest && requestRouting(invokeEnvelope, s),
		})
	})
	return segs, ok
}

// decodeSegment returns the decoded value of data[start:end] (a raw string
// literal content), reusing buf.
func decodeSegment(buf *[]byte, raw []byte, escaped bool) []byte {
	if !escaped {
		return raw
	}
	*buf = bouncer.AppendDecodedJSONString((*buf)[:0], raw)
	return *buf
}

// looksLikeJSON reports whether b starts, after whitespace, with { or [.
func looksLikeJSON(b []byte) bool {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

// addText adds decoded text to tb, opening nested JSON documents.
func addText(tb *injection.TextBuilder, dec []byte, depth int) {
	if depth < maxNestedScanDepth && len(dec) <= maxNestedScanBytes && looksLikeJSON(dec) {
		var inner []segment
		if bouncer.WalkJSONStrings(dec, func(s bouncer.JSONString) {
			inner = append(inner, segment{start: s.Start, end: s.End, escaped: s.Escaped})
		}) {
			var buf []byte
			for _, s := range inner {
				addText(tb, decodeSegment(&buf, dec[s.start:s.end], s.escaped), depth+1)
			}
			return
		}
	}
	tb.Add(dec)
}

// decodeBufPool recycles the buffers strings are decoded into.
var decodeBufPool = sync.Pool{New: func() interface{} { b := make([]byte, 0, 4096); return &b }}

// buildScanText adds the text of segs to tb.
func buildScanText(tb *injection.TextBuilder, data []byte, segs []segment) {
	bp := decodeBufPool.Get().(*[]byte)
	buf := (*bp)[:0]
	for _, s := range segs {
		addText(tb, decodeSegment(&buf, data[s.start:s.end], s.escaped), 0)
	}
	if cap(buf) <= 1<<20 {
		*bp = buf[:0]
		decodeBufPool.Put(bp)
	}
}

// classifyText scores normalized text of any size (see
// injection.Classifier.ClassifyWindows).
func classifyText(c *injection.Classifier, text []byte, window int) injection.Result {
	return c.ClassifyWindows(text, window)
}
