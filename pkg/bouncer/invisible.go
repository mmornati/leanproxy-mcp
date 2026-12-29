package bouncer

// Invisible characters.
//
// A zero-width character inside a token ("ghp_" + U+200B + "...") renders
// as the token and pastes as the token in most places, but breaks every
// pattern. The engine therefore matches on a copy of the text without these
// characters (see Redactor.scanSpans) and maps the result back.

// invisibleRanges lists the code points that take no space and carry no
// meaning inside a credential: soft hyphen, combining grapheme joiner,
// Mongolian vowel separator, zero-width space / non-joiner / joiner, bidi
// marks, embeddings and isolates, word joiner and invisible operators, and
// the byte order mark.
var invisibleRanges = [][2]rune{
	{0x00AD, 0x00AD},
	{0x034F, 0x034F},
	{0x180E, 0x180E},
	{0x200B, 0x200F},
	{0x202A, 0x202E},
	{0x2060, 0x2064},
	{0x2066, 0x2069},
	{0xFEFF, 0xFEFF},
}

// invisibleSequences holds the UTF-8 encoding of every invisible code
// point; they are registered as keywords of the prefilter.
var invisibleSequences = func() []string {
	var out []string
	for _, r := range invisibleRanges {
		for c := r[0]; c <= r[1]; c++ {
			out = append(out, string(c))
		}
	}
	return out
}()

// invisibleLen returns the length in bytes of the invisible character that
// starts at s[i], or 0.
func invisibleLen(s []byte, i int) int {
	switch s[i] {
	case 0xC2: // U+00AD
		if i+1 < len(s) && s[i+1] == 0xAD {
			return 2
		}
	case 0xCD: // U+034F
		if i+1 < len(s) && s[i+1] == 0x8F {
			return 2
		}
	case 0xE1: // U+180E
		if i+2 < len(s) && s[i+1] == 0xA0 && s[i+2] == 0x8E {
			return 3
		}
	case 0xE2:
		if i+2 >= len(s) {
			return 0
		}
		c := s[i+2]
		switch s[i+1] {
		case 0x80: // U+200B..U+200F, U+202A..U+202E
			if (c >= 0x8B && c <= 0x8F) || (c >= 0xAA && c <= 0xAE) {
				return 3
			}
		case 0x81: // U+2060..U+2064, U+2066..U+2069
			if (c >= 0xA0 && c <= 0xA4) || (c >= 0xA6 && c <= 0xA9) {
				return 3
			}
		}
	case 0xEF: // U+FEFF
		if i+2 < len(s) && s[i+1] == 0xBB && s[i+2] == 0xBF {
			return 3
		}
	}
	return 0
}

// hasHighBytes reports whether s contains a non-ASCII byte.
func hasHighBytes(s []byte) bool {
	for _, c := range s {
		if c >= 0x80 {
			return true
		}
	}
	return false
}

// stripInvisible appends s without its invisible characters to dst.
func stripInvisible(dst, s []byte) []byte {
	for i := 0; i < len(s); {
		if s[i] >= 0xC2 {
			if n := invisibleLen(s, i); n > 0 {
				i += n
				continue
			}
		}
		dst = append(dst, s[i])
		i++
	}
	return dst
}

// mapSpansToOriginal converts spans (sorted, disjoint) over
// stripInvisible(orig) into spans over orig, in place. A span starts at
// its first visible byte and ends after its last one, so invisible
// characters inside a secret go with it and those around it stay.
func mapSpansToOriginal(orig []byte, spans []span) []span {
	if len(spans) == 0 {
		return spans
	}
	k := 0 // current span
	n := 0 // offset in the stripped text
	started := false
	for i := 0; i < len(orig) && k < len(spans); {
		if orig[i] >= 0xC2 {
			if l := invisibleLen(orig, i); l > 0 {
				i += l
				continue
			}
		}
		if !started && n == spans[k].start {
			spans[k].start = i
			started = true
		}
		if started && n == spans[k].end-1 {
			spans[k].end = i + 1
			started = false
			k++
		}
		n++
		i++
	}
	return spans[:k]
}
