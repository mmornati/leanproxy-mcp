package bouncer

import (
	"bytes"
	"math"
	"math/bits"
	"regexp"
	"sync"
)

// rule is one compiled redaction pattern plus the metadata the engine needs
// to run it cheaply: the capture group that holds the secret and whether it
// has a keyword prefilter.
type rule struct {
	name  string
	re    *regexp.Regexp
	group int
	// always is set for rules without keywords (custom patterns with no
	// literal prefix): they run over every string.
	always bool
	// lines, when non-zero, is how many lines a match can span starting at
	// the line of its keyword. The engine then runs the pattern only over
	// those lines instead of the whole text (see runWindows).
	lines int
	// refine, when set, validates a regex match and returns the range to
	// redact (see SecretPattern.refine).
	refine refineFunc
	// anchored and anchorBack: see SecretPattern.anchored.
	anchored     *regexp.Regexp
	anchorBack   *[256]bool
	anchorSpan   int
	cutAmbiguous func(short []byte, loc []int) bool
}

// entropyKeywords gate the generic high-entropy detector: a candidate
// token must sit within entropyKeywordDistance bytes of one of them.
var entropyKeywords = []string{"key", "secret", "token", "password"}

const (
	entropyMinTokenLen     = 20
	entropyThreshold       = 4.0
	entropyKeywordDistance = 20
)

// builtinMeta maps a built-in pattern's compiled regexp back to its
// metadata, so NewRedactor([]*regexp.Regexp) (the historical constructor)
// still gets keywords and capture groups for built-ins.
var builtinMeta = func() map[*regexp.Regexp]*SecretPattern {
	m := make(map[*regexp.Regexp]*SecretPattern, len(BuiltInPatterns))
	for i := range BuiltInPatterns {
		m[BuiltInPatterns[i].Pattern] = &BuiltInPatterns[i]
	}
	return m
}()

// kwEntry is one keyword of the prefilter. anchor is the offset of the
// two-byte sequence indexed in kwMatcher.bigrams.
type kwEntry struct {
	kw     string
	anchor int
	fold   bool
	// skip, when non-empty, is the one spelling of a folded keyword that
	// does not count as a hit (the canonical case of a token prefix, which
	// the case-sensitive pattern already handles).
	skip  string
	rules []int
	// winRules is the subset of rules that run on line windows: their hits
	// are recorded with a position.
	winRules []int
}

// kwHit is one keyword occurrence of a windowed rule.
type kwHit struct {
	pos  int
	rule int
}

// kwMatcher finds which rules may match a piece of text in a single pass:
// every keyword is indexed by one of its byte pairs (the rarest one, by a
// rough frequency estimate), the text is scanned pair by pair against a
// 64 Kbit bitmap, and only a bitmap hit is verified against the keywords
// that share that pair. Single-byte keywords use a 256-entry table.
type kwMatcher struct {
	bigrams [1024]uint64
	entries map[uint16][]*kwEntry
	single  [256][]int
	anySgl  bool
	words   int
}

// kwOpts qualifies a keyword registration.
type kwOpts struct {
	fold bool
	// skipExact (with fold) ignores occurrences spelled exactly like the
	// keyword: only its other case variants are hits.
	skipExact bool
	// windowed records the position of every hit for runWindows.
	windowed bool
	// anchorLast indexes the keyword by its last byte pair instead of the
	// rarest one (used when the leading bytes are shared by many keywords).
	anchorLast bool
}

func (m *kwMatcher) add(kw string, fold bool, ruleIdx int) {
	m.addOpts(kw, ruleIdx, kwOpts{fold: fold})
}

func (m *kwMatcher) addOpts(kw string, ruleIdx int, o kwOpts) {
	if kw == "" {
		return
	}
	skip := ""
	if o.fold {
		if o.skipExact {
			skip = kw
		}
		kw = asciiLower(kw)
	}
	if len(kw) == 1 {
		// Single-byte keywords carry no position: a rule that relies on
		// one always runs over the whole text (compileRules enforces it).
		c := kw[0]
		m.single[c] = appendUniqueInt(m.single[c], ruleIdx)
		if o.fold && isASCIILetter(c) {
			m.single[c^0x20] = appendUniqueInt(m.single[c^0x20], ruleIdx)
		}
		m.anySgl = true
		return
	}
	anchor := rarestPair(kw)
	if o.anchorLast {
		anchor = len(kw) - 2
	}
	key := uint16(kw[anchor])<<8 | uint16(kw[anchor+1])
	// Reuse an existing entry for the same keyword.
	for _, e := range m.entries[key] {
		if e.kw == kw && e.fold == o.fold && e.skip == skip && e.anchor == anchor {
			e.rules = appendUniqueInt(e.rules, ruleIdx)
			if o.windowed {
				e.winRules = appendUniqueInt(e.winRules, ruleIdx)
			}
			return
		}
	}
	e := &kwEntry{kw: kw, anchor: anchor, fold: o.fold, skip: skip, rules: []int{ruleIdx}}
	if o.windowed {
		e.winRules = []int{ruleIdx}
	}
	for _, k := range pairVariants(kw[anchor], kw[anchor+1], o.fold) {
		m.bigrams[k>>6] |= 1 << (k & 63)
		m.entries[k] = append(m.entries[k], e)
	}
}

// scan sets in mask the bit of every rule whose keyword occurs in s and
// reports whether any bit was set.
func (m *kwMatcher) scan(s []byte, mask []uint64) bool {
	return m.scanHits(s, mask, nil)
}

// scanHits is scan that also appends to hits the position of every keyword
// occurrence of a windowed rule. Hits come out ordered by line: two
// keyword occurrences found out of byte order overlap, so they share a line.
func (m *kwMatcher) scanHits(s []byte, mask []uint64, hits *[]kwHit) bool {
	hit := false
	n := len(s)
	if n == 0 {
		return false
	}
	if m.anySgl {
		for _, c := range s {
			if rs := m.single[c]; rs != nil {
				for _, ri := range rs {
					mask[ri>>6] |= 1 << (ri & 63)
				}
				hit = true
			}
		}
	}
	for i := 0; i+1 < n; i++ {
		k := uint16(s[i])<<8 | uint16(s[i+1])
		if m.bigrams[k>>6]&(1<<(k&63)) == 0 {
			continue
		}
		for _, e := range m.entries[k] {
			start := i - e.anchor
			if start < 0 || start+len(e.kw) > n {
				continue
			}
			if !keywordAt(s[start:start+len(e.kw)], e.kw, e.fold) {
				continue
			}
			if e.skip != "" && string(s[start:start+len(e.kw)]) == e.skip {
				continue
			}
			for _, ri := range e.rules {
				mask[ri>>6] |= 1 << (ri & 63)
			}
			if hits != nil {
				for _, ri := range e.winRules {
					*hits = append(*hits, kwHit{pos: start, rule: ri})
				}
			}
			hit = true
		}
	}
	return hit
}

func keywordAt(s []byte, kw string, fold bool) bool {
	if !fold {
		return string(s) == kw
	}
	for i := 0; i < len(kw); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != kw[i] {
			return false
		}
	}
	return true
}

func pairVariants(a, b byte, fold bool) []uint16 {
	as := []byte{a}
	bs := []byte{b}
	if fold && isASCIILetter(a) {
		as = append(as, a^0x20)
	}
	if fold && isASCIILetter(b) {
		bs = append(bs, b^0x20)
	}
	out := make([]uint16, 0, len(as)*len(bs))
	for _, x := range as {
		for _, y := range bs {
			out = append(out, uint16(x)<<8|uint16(y))
		}
	}
	return out
}

// rarestPair returns the offset of the byte pair of kw that is least likely
// to occur in ordinary text, so the bitmap rejects as many positions as
// possible.
func rarestPair(kw string) int {
	best, bestScore := 0, math.MaxInt
	for i := 0; i+1 < len(kw); i++ {
		if s := byteCommonness(kw[i]) + byteCommonness(kw[i+1]); s < bestScore {
			best, bestScore = i, s
		}
	}
	return best
}

// byteCommonness is a rough frequency score for a byte in JSON / prose.
func byteCommonness(c byte) int {
	const order = "etaoinsrhldcumfpgwybvkxjqz"
	switch {
	case c >= 'a' && c <= 'z':
		for i := 0; i < len(order); i++ {
			if order[i] == c {
				return 40 - i
			}
		}
	case c >= 'A' && c <= 'Z':
		return 8
	case c >= '0' && c <= '9':
		return 10
	case c == ' ' || c == '"' || c == ',' || c == ':':
		return 50
	case c == '.' || c == '/' || c == '-' || c == '_':
		return 12
	}
	return 4
}

func isASCIILetter(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func appendUniqueInt(s []int, v int) []int {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

// RedactorOptions tunes a Redactor beyond its pattern list.
type RedactorOptions struct {
	// Entropy enables the generic high-entropy detector (off by default):
	// a run of 20+ characters from [A-Za-z0-9+/=_-] with Shannon entropy
	// >= 4.0 bits per character is redacted when a key-like word (key,
	// secret, token, password) is within 20 characters of it, or when it
	// is the value of a JSON key containing such a word.
	Entropy bool
	// Alerts, when set, receives redaction events from RedactStream.
	Alerts *AlertManager
}

// compileRules builds the rule list and keyword matcher for patterns.
// Built-in patterns contribute their keywords and secret group; a custom
// pattern contributes its literal prefix as its keyword, or runs on every
// string when it has none.
func (r *Redactor) compileRules() {
	r.rules = make([]rule, 0, len(r.patterns))
	r.always = r.always[:0]
	m := &kwMatcher{entries: make(map[uint16][]*kwEntry)}
	for _, re := range r.patterns {
		if re == nil {
			continue
		}
		idx := len(r.rules)
		ru := rule{re: re}
		if meta, ok := builtinMeta[re]; ok {
			ru.name = meta.Name
			ru.group = meta.SecretGroup
			ru.refine = meta.refine
			ru.lines = meta.lines
			ru.anchored, ru.anchorBack, ru.anchorSpan = meta.anchored, meta.anchorBack, meta.anchorSpan
			ru.cutAmbiguous = meta.cutAmbiguous
			if r.plain {
				ru.lines, ru.anchored = 0, nil
			}
			for _, kw := range meta.Keywords {
				if len(kw) < 2 {
					// No position for single-byte keywords.
					ru.lines = 0
				}
			}
			for _, kw := range meta.Keywords {
				m.addOpts(kw, idx, kwOpts{fold: meta.KeywordsFold, skipExact: meta.keywordsSkipExact, windowed: ru.lines > 0})
			}
			if len(meta.Keywords) == 0 {
				ru.always = true
				ru.lines = 0
			}
		} else if prefix, _ := re.LiteralPrefix(); prefix != "" {
			m.add(prefix, false, idx)
		} else {
			ru.always = true
		}
		if ru.always {
			r.always = append(r.always, idx)
		}
		r.rules = append(r.rules, ru)
	}
	r.entropyIdx = len(r.rules)
	if r.entropy {
		for _, kw := range entropyKeywords {
			m.add(kw, true, r.entropyIdx)
		}
	}
	// The invisible characters are keywords of a pseudo-rule: finding one
	// costs nothing more than the keyword scan every string already gets.
	r.invisibleIdx = r.entropyIdx + 1
	for _, seq := range invisibleSequences {
		m.addOpts(seq, r.invisibleIdx, kwOpts{anchorLast: true})
	}
	m.words = r.invisibleIdx/64 + 1
	r.kw = m
}

// maskWords is the number of uint64 words a rule mask needs.
func (r *Redactor) maskWords() int { return r.kw.words }

// scratch is the per-scan working memory of the engine.
type scratch struct {
	mask []uint64
	hits []kwHit
	// win is the pending line window of each windowed rule (start < 0:
	// none).
	win []winState
	// aux holds the spans of the second pass of scanSpans.
	aux []span
	// norm holds a copy of the text without invisible characters. It can
	// contain secrets and is zeroed before the scratch is reused.
	norm []byte
}

func (st *scratch) reset(r *Redactor) {
	st.mask = st.mask[:0]
	for i := 0; i < r.maskWords(); i++ {
		st.mask = append(st.mask, 0)
	}
	st.hits = st.hits[:0]
	st.win = st.win[:0]
	for range r.rules {
		st.win = append(st.win, newWinState)
	}
}

func (st *scratch) scrub() {
	if len(st.norm) > 0 {
		constantTimeZero(st.norm[:cap(st.norm)])
		st.norm = st.norm[:0]
	}
	// A huge hit list (megabytes of keyword-dense text) is not worth
	// keeping alive in a pool.
	if cap(st.hits) > 1<<16 {
		st.hits = nil
	}
	if cap(st.norm) > 1<<20 {
		st.norm = nil
	}
}

var scratchPool = sync.Pool{New: func() interface{} { return &scratch{} }}

func (r *Redactor) acquireScratch() *scratch {
	st := scratchPool.Get().(*scratch)
	st.reset(r)
	return st
}

func releaseScratch(st *scratch) {
	st.scrub()
	scratchPool.Put(st)
}

// scanSpans returns the merged spans of every secret in s, appended to
// dst[:0]. keyCtx tells the entropy detector that s is the value of a
// key-like JSON key.
//
// When s contains invisible characters (zero-width spaces and joiners,
// bidi marks, a BOM, soft hyphens) the rules run twice: over s, and over a
// copy without those characters, so a token split by one is still
// recognized. The spans of the copy are mapped back to s and merged with
// the others: the output is s with the secret — invisible characters
// included — replaced, and every other byte untouched. Text without such
// characters (nearly all of it) takes the direct path and is never copied.
func (r *Redactor) scanSpans(st *scratch, s []byte, keyCtx bool, dst []span) []span {
	dst = dst[:0]
	st.hits = st.hits[:0]
	hit := r.kw.scanHits(s, st.mask, &st.hits)
	iw, ib := r.invisibleIdx>>6, uint64(1)<<(r.invisibleIdx&63)
	if hit && st.mask[iw]&ib != 0 {
		// Both texts are scanned. The copy without invisible characters
		// finds a token that one of them splits; the original finds what
		// removing them would hide (a token that only ends at a word
		// boundary because a zero-width space follows it).
		st.mask[iw] &^= ib
		dst = r.runRules(st, s, keyCtx, dst)
		st.norm = stripInvisible(st.norm[:0], s)
		for i := range st.mask {
			st.mask[i] = 0
		}
		st.hits = st.hits[:0]
		r.kw.scanHits(st.norm, st.mask, &st.hits)
		st.mask[iw] &^= ib
		st.aux = mapSpansToOriginal(s, r.runRules(st, st.norm, keyCtx, st.aux[:0]))
		if len(st.aux) == 0 {
			return dst
		}
		return mergeSpans(append(dst, st.aux...))
	}
	if !hit && len(r.always) == 0 && !(keyCtx && r.entropy) {
		return dst
	}
	return r.runRules(st, s, keyCtx, dst)
}

// runRules runs the rules selected by st.mask (plus the always-on rules)
// over s and returns the merged spans, appended to dst. Rules with a line
// window run only over the lines st.hits points at. The mask and the hits
// are cleared on return.
func (r *Redactor) runRules(st *scratch, s []byte, keyCtx bool, dst []span) []span {
	entropy := false
	for w, word := range st.mask {
		for word != 0 {
			b := bits.TrailingZeros64(word)
			word &^= 1 << b
			idx := w*64 + b
			if idx >= r.entropyIdx {
				if idx == r.entropyIdx {
					entropy = true
				}
				continue
			}
			if r.rules[idx].lines > 0 {
				continue
			}
			dst = r.rules[idx].appendSpans(s, 0, len(s), dst)
		}
		st.mask[w] = 0
	}
	if len(st.hits) > 0 {
		dst = r.runWindows(st, s, dst)
	}
	for _, idx := range r.always {
		dst = r.rules[idx].appendSpans(s, 0, len(s), dst)
	}
	if r.entropy && (entropy || keyCtx) {
		dst = appendEntropySpans(s, keyCtx, dst)
	}
	if len(dst) == 0 {
		return dst
	}
	return mergeSpans(dst)
}

// winState is the per-rule progress of runWindows over one text. Every
// field is a position in the text and only ever moves forward, which is what
// keeps the work linear in the size of the text whatever it contains: no
// byte is walked more than a constant number of times per rule.
type winState struct {
	// start and end delimit the pending line window of a windowed rule
	// (start < 0: none). For an anchored rule, end is the end of the last
	// accepted match.
	start, end int
	// lineEnd is the end of the line of the most recent hit (-1: none).
	lineEnd int
	// keyEnd (anchored rules) is the end of the run of name bytes that was
	// examined last: the other keywords inside it belong to the same name.
	keyEnd int
	// rejEnd and rej (anchored rules) are the end of the outermost match
	// that refine rejected and how many attempts were made inside it.
	rejEnd, rej int
	// lineTries (anchored rules) counts the attempts made on the whole of
	// the current line; plainEnd is the end of a line that was handed to
	// the plain pattern once that budget was spent.
	lineTries, plainEnd int
}

var newWinState = winState{start: -1, end: -1, lineEnd: -1, keyEnd: -1, rejEnd: -1, plainEnd: -1}

const (
	// maxKeyNameLen is how far back from the end of a name an anchored
	// rule starts its attempt. A longer run of name bytes is tried from
	// its last maxKeyNameLen bytes (the keyword that makes it a credential
	// name is at its end).
	maxKeyNameLen = 256
	// maxLineTries is how many attempts an anchored rule makes on the
	// whole of one line before it hands the rest of the line to the plain
	// pattern (see runAnchored).
	maxLineTries = 4
	// maxNestedAttempts bounds how many times a rule is retried inside one
	// match that its shape check rejected (see appendNested).
	maxNestedAttempts = 8
)

// runWindows runs every windowed rule over the lines that hold one of its
// keywords. A rule's window starts at the beginning of the keyword's line
// and covers rule.lines lines (blank lines not counted), which is as far as
// any of its matches can reach; overlapping windows of one rule are merged
// before the pattern runs, so the result is what a scan of the whole text
// would give at a fraction of the cost: the patterns that need this have no
// literal prefix and would otherwise walk every byte.
//
// Anchored rules (rule.anchored) do not even walk the line: see
// runAnchored.
func (r *Redactor) runWindows(st *scratch, s []byte, dst []span) []span {
	for _, h := range st.hits {
		ru := &r.rules[h.rule]
		w := &st.win[h.rule]
		if ru.anchored != nil && ru.lines == 1 {
			dst = ru.runAnchored(w, s, h.pos, dst)
			continue
		}
		if h.pos < w.lineEnd {
			// Same line as the previous hit: the window that hit opened
			// already covers everything this one could reach.
			continue
		}
		// The line starts after the last newline before the hit; nothing
		// before the previous hit's line end needs to be looked at again.
		from := 0
		if w.lineEnd > 0 {
			from = w.lineEnd
		}
		ls := from + bytes.LastIndexByte(s[from:h.pos], '\n') + 1
		le := lineEnd(s, h.pos)
		w.lineEnd = le
		for k := 1; k < ru.lines; k++ {
			j := le
			for j < len(s) && isRegexSpace(s[j]) {
				j++
			}
			if j >= len(s) {
				le = len(s)
				break
			}
			le = lineEnd(s, j)
		}
		if w.start >= 0 {
			if ls <= w.end {
				if le > w.end {
					w.end = le
				}
				continue
			}
			dst = ru.appendSpans(s[w.start:w.end], w.start, len(s), dst)
		}
		w.start, w.end = ls, le
	}
	for i := range st.win {
		w := &st.win[i]
		if w.start >= 0 && r.rules[i].anchored == nil {
			dst = r.rules[i].appendSpans(s[w.start:w.end], w.start, len(s), dst)
		}
		*w = newWinState
	}
	st.hits = st.hits[:0]
	return dst
}

// runAnchored handles one keyword hit of an anchored rule: it steps back
// from the keyword to the start of the name it is part of and tries the
// anchored pattern there, on the rest of the line.
//
// It finds what the plain pattern finds on the whole text (the tests check
// this against newPlainRedactor), and keeps the work linear:
//
//   - The name is the whole run of anchorBack bytes around the keyword. It
//     is located once (later keywords inside the same run are skipped), so
//     megabytes of "tokentokentoken" cost one pass. A run longer than
//     maxKeyNameLen is tried from its last maxKeyNameLen bytes.
//   - A keyword inside an accepted match is skipped; one inside a match
//     that refine rejected is tried, since the rejected value can itself
//     hold an assignment ("note=\"x password=...\""), but at most
//     maxNestedAttempts times per rejected match.
//   - The first attempt looks at anchorSpan bytes only. Its answer is
//     final only when it is a match that ends before the bound and that
//     the cut cannot have shortened (cutAmbiguous): a failure, a match
//     touching the bound or a match preferred alternatives of which were
//     cut off (a password longer than the slice, a closing quote beyond
//     it) may be an effect of the cut, so the whole line is tried. At most maxLineTries such attempts are made per
//     line; after that the plain pattern runs once over the rest of the
//     line and the line is done. A line therefore costs a bounded number
//     of passes whatever it holds.
func (ru *rule) runAnchored(w *winState, s []byte, pos int, dst []span) []span {
	if pos < w.keyEnd || pos < w.end || pos < w.plainEnd {
		return dst
	}
	if pos < w.rejEnd {
		if w.rej >= maxNestedAttempts {
			return dst
		}
		w.rej++
	}
	start := pos
	for start > 0 && ru.anchorBack[s[start-1]] {
		start--
	}
	end := pos
	for end < len(s) && ru.anchorBack[s[end]] {
		end++
	}
	if end <= pos {
		end = pos + 1
	}
	w.keyEnd = end
	if end-start > maxKeyNameLen {
		start = end - maxKeyNameLen
	}
	if pos >= w.lineEnd {
		w.lineEnd = lineEnd(s, pos)
		w.lineTries = 0
	}
	line := s[start:w.lineEnd]
	if ru.anchorSpan > 0 && len(line) > ru.anchorSpan {
		short := line[:ru.anchorSpan]
		if loc := ru.anchored.FindSubmatchIndex(short); loc != nil && loc[1] < len(short) &&
			(ru.cutAmbiguous == nil || !ru.cutAmbiguous(short, loc)) {
			line = short
		} else {
			if w.lineTries >= maxLineTries {
				dst = ru.appendSpans(line, start, len(s), dst)
				w.plainEnd = w.lineEnd
				return dst
			}
			w.lineTries++
		}
	}
	loc := ru.anchored.FindSubmatchIndex(line)
	if loc == nil {
		return dst
	}
	matchEnd := start + loc[1]
	if a, b, ok := ru.refine(line, loc, matchEnd == len(s)); ok && b > a {
		dst = append(dst, span{start + a, start + b})
		w.end = matchEnd
		return dst
	}
	if matchEnd > w.rejEnd {
		w.rejEnd, w.rej = matchEnd, 0
	}
	return dst
}

// lineEnd returns the index of the first '\n' at or after pos, or len(s).
func lineEnd(s []byte, pos int) int {
	if i := bytes.IndexByte(s[pos:], '\n'); i >= 0 {
		return pos + i
	}
	return len(s)
}

// isRegexSpace reports whether c is matched by \s.
func isRegexSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

// refineFunc inspects one regex match (loc holds the submatch indices into
// text) and returns the byte range to redact, or ok=false to drop the match.
// atEnd says the match runs up to the end of the scanned data: more input
// could extend it (RedactStream), so the range must not be cut short of the
// match end there, or the stream would emit it before the rest arrives.
type refineFunc func(text []byte, loc []int, atEnd bool) (start, end int, ok bool)

// appendSpans appends the spans of the rule's matches in s, shifted by
// base; full is the length of the whole text s was cut from.
func (ru *rule) appendSpans(s []byte, base, full int, dst []span) []span {
	if ru.refine != nil {
		for _, loc := range ru.re.FindAllSubmatchIndex(s, -1) {
			if a, b, ok := ru.refine(s, loc, base+loc[1] == full); ok {
				if b > a {
					dst = append(dst, span{base + a, base + b})
				}
				continue
			}
			dst = ru.appendNested(s, loc[0], loc[1], base, full, dst)
		}
		return dst
	}
	if ru.group == 0 {
		for _, loc := range ru.re.FindAllIndex(s, -1) {
			if loc[1] > loc[0] {
				dst = append(dst, span{base + loc[0], base + loc[1]})
			}
		}
		return dst
	}
	g := ru.group * 2
	for _, loc := range ru.re.FindAllSubmatchIndex(s, -1) {
		if g+1 < len(loc) && loc[g] >= 0 && loc[g+1] > loc[g] {
			dst = append(dst, span{base + loc[g], base + loc[g+1]})
		}
	}
	return dst
}

// appendNested looks for matches of the rule inside s[from:to], a match
// that refine rejected. FindAll does not look there (matches do not
// overlap), yet a rejected value can hold a real one:
//
//	note="see password=hunter2x"   ->  the quoted value is prose, rejected,
//	                                   and the assignment inside it is real.
//
// The search resumes after the first word of the rejected match (so the
// same match is not found again) and is retried at most maxNestedAttempts
// times, which bounds the extra work to a constant factor of the match.
func (ru *rule) appendNested(s []byte, from, to, base, full int, dst []span) []span {
	for attempt := 0; attempt < maxNestedAttempts; attempt++ {
		p := from + 1
		for p < to && isWordByte(s[p]) {
			p++
		}
		if p >= to {
			return dst
		}
		sub := s[p:to]
		loc := ru.re.FindSubmatchIndex(sub)
		if loc == nil {
			return dst
		}
		if a, b, ok := ru.refine(sub, loc, base+p+loc[1] == full); ok {
			if b > a {
				dst = append(dst, span{base + p + a, base + p + b})
			}
			from = p + loc[1] - 1
			continue
		}
		from = p + loc[0]
	}
	return dst
}

// isWordByte reports whether c is matched by \w.
func isWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || isASCIILetter(c)
}

// isEntropyChar reports whether c belongs to the token alphabet of the
// high-entropy detector.
func isEntropyChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
		c == '+' || c == '/' || c == '=' || c == '_' || c == '-'
}

// shannonEntropy returns the Shannon entropy of s in bits per byte.
func shannonEntropy(s []byte) float64 {
	var counts [256]int
	for _, c := range s {
		counts[c]++
	}
	n := float64(len(s))
	h := 0.0
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}

// appendEntropySpans appends every high-entropy token of s that is near a
// key-like word (or every one, when keyCtx says s is the value of a
// key-like JSON key).
func appendEntropySpans(s []byte, keyCtx bool, dst []span) []span {
	n := len(s)
	for i := 0; i < n; {
		if !isEntropyChar(s[i]) {
			i++
			continue
		}
		start := i
		for i < n && isEntropyChar(s[i]) {
			i++
		}
		if i-start < entropyMinTokenLen || shannonEntropy(s[start:i]) < entropyThreshold {
			continue
		}
		if keyCtx || keywordNear(s, start, i) {
			dst = append(dst, span{start, i})
		}
	}
	return dst
}

// keywordNear reports whether an entropy keyword occurs within
// entropyKeywordDistance bytes of either edge of the token s[start:end].
// Occurrences deep inside a long token (a base64 blob that happens to
// contain "key") do not count.
func keywordNear(s []byte, start, end int) bool {
	return keywordInWindow(s, start-entropyKeywordDistance, start+entropyKeywordDistance) ||
		keywordInWindow(s, end-entropyKeywordDistance, end+entropyKeywordDistance)
}

// keywordInWindow reports whether an entropy keyword overlaps s[lo:hi].
func keywordInWindow(s []byte, lo, hi int) bool {
	const maxKw = 8 // len("password")
	from := max(0, lo-maxKw+1)
	to := min(len(s), hi+maxKw-1)
	w := s[from:to]
	for _, kw := range entropyKeywords {
		for i := 0; i+len(kw) <= len(w); i++ {
			ks := from + i
			if ks+len(kw) <= lo || ks >= hi {
				continue
			}
			if keywordAt(w[i:i+len(kw)], kw, true) {
				return true
			}
		}
	}
	return false
}

var (
	defaultRedactorOnce sync.Once
	defaultRedactor     *Redactor
)

// DefaultRedactor returns a shared redactor built from the built-in
// patterns. It is what RedactSecrets and the log redaction helpers use.
func DefaultRedactor() *Redactor {
	defaultRedactorOnce.Do(func() {
		defaultRedactor = NewRedactor(PatternsToRegexps(BuiltInPatterns))
	})
	return defaultRedactor
}

// RedactText redacts free-form text (log lines, error strings): every
// pattern runs once and the matches are replaced in a single pass.
func (r *Redactor) RedactText(s string) string {
	if s == "" {
		return s
	}
	spans := acquireSpansBuf()
	defer func() { releaseSpansBuf(spans) }()
	spans = r.findSpansInto([]byte(s), spans)
	if len(spans) == 0 {
		return s
	}
	return string(applySpans(make([]byte, 0, len(s)), []byte(s), spans, len(s)))
}

// RedactBytes is RedactText for byte slices; it returns data itself when
// nothing matched, and the number of replaced spans.
func (r *Redactor) RedactBytes(data []byte) ([]byte, int) {
	spans := acquireSpansBuf()
	defer func() { releaseSpansBuf(spans) }()
	spans = r.findSpansInto(data, spans)
	if len(spans) == 0 {
		return data, 0
	}
	return applySpans(make([]byte, 0, len(data)), data, spans, len(data)), len(spans)
}
