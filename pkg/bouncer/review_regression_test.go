package bouncer

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// Regression tests for the security review of the redaction engine.

// TestScanTimeIsLinearOnAdversarialText: text built to make the keyword
// engine repeat work (one keyword repeated without separators, a single
// huge line with a hit every few bytes, values nested in rejected values,
// multi-line windows on every line) must cost time proportional to its
// size. Each shape is scanned at two sizes a factor four apart; quadratic
// behavior would give a ratio of sixteen, and at the larger size would not
// finish within the test timeout at all.
func TestScanTimeIsLinearOnAdversarialText(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	r := builtinRedactor()
	shapes := map[string]string{
		"one name made of keywords":   "token",
		"password run":                "passwordsecretapikey",
		"nested assignments one line": "token=",
		"spaced assignments one line": "password: x ",
		"open quotes one line":        `token="aaaa `,
		"mixed quotes one line":       `token="aaaa' secret='bbbb" `,
		"nested cookies one line":     "cookie=a=",
		"bearer one line":             "bearer ",
		"signature params one line":   "&sig=abc",
		"schemes one line":            "a://b:",
		"dsn one line":                "postgres://u:p/",
		"basic header every line":     "Authorization: Basic\n",
		"bearer every line":           "Bearer\n",
		"aws key name every line":     "aws_secret_access_key\n",
		"env file every line":         "X_TOKEN=\n",
		"zero width everywhere":       "to\u200bken=",
		// Attempts that have to be retried on the whole line: a quote that
		// stays open beyond the bounded slice, a DSN password longer than
		// it, a name longer than maxKeyNameLen.
		"far closing quote one line":   `secret="a1b2c3d4;` + strings.Repeat("y ", 300),
		"far closing quote long lines": strings.Repeat(`secret="a1b2c3d4;`+strings.Repeat("y ", 300), 8) + "\n",
		"long dsn password one line":   "postgres://u:" + strings.Repeat("p", 300) + "/ ",
		"long names one line":          strings.Repeat("x", 300) + "_token ",
		"spaces before operator":       "password" + strings.Repeat(" ", 600),
	}
	small, large := 256<<10, 1<<20
	slowest, runs := 5*time.Second, 2
	if raceEnabled {
		small, large, slowest, runs = 16<<10, 64<<10, 20*time.Second, 1
	}
	measure := func(unit string, size int) time.Duration {
		text := []byte(strings.Repeat(unit, size/len(unit)))
		best := time.Hour
		for i := 0; i < runs; i++ {
			start := time.Now()
			r.findSpansInto(text, nil)
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	for name, unit := range shapes {
		ts, tl := measure(unit, small), measure(unit, large)
		// Linear is a ratio of 4. The floor keeps timer noise on very
		// fast shapes from failing the test.
		if tl > 10*ts && tl > 200*time.Millisecond {
			t.Errorf("%s: %v for %d KiB but %v for %d KiB (ratio %.1f, linear would be 4)",
				name, ts, small>>10, tl, large>>10, float64(tl)/float64(ts))
		}
		t.Logf("%-30s %8v %8v  x%.1f", name, ts, tl, float64(tl)/float64(ts))
		if tl > slowest {
			t.Errorf("%s: %v for %d KiB is too slow", name, tl, large>>10)
		}
	}
}

// TestLongNames: a run of name characters longer than maxKeyNameLen costs
// one pass, a normal key right after it still works, and a long name that
// ends in a credential word is still a key (see also
// TestAnchoredRuleRetriesBeyondTheShortSlice).
func TestLongNames(t *testing.T) {
	g := newFakeGen(4201)
	pw := g.shortPassword()
	r := builtinRedactor()
	in := strings.Repeat("token", 200) + " db_password=" + pw
	if got := r.RedactText(in); strings.Contains(got, pw) {
		t.Errorf("assignment after a long name survived: %q", got[len(got)-60:])
	}
	key := strings.Repeat("x", maxKeyNameLen-len("_password")) + "_password"
	if got := r.RedactText(key + "=" + pw); strings.Contains(got, pw) {
		t.Errorf("a %d-byte key must still be recognized", len(key))
	}
}

// TestInvisibleCharactersDoNotHideAMatch: when the text holds invisible
// characters both the original and the stripped copy are scanned. A token
// that ends at a zero-width space is followed by a word character once
// the space is removed, which defeats the pattern's word boundary: the
// original text must still be matched.
func TestInvisibleCharactersDoNotHideAMatch(t *testing.T) {
	g := newFakeGen(4202)
	r := builtinRedactor()
	key := g.awsKeyID()
	in := "id " + key + "\u200bSUFFIX and more"
	if !strings.Contains(r.RedactText("id "+key+" SUFFIX"), SecretRedacted) {
		t.Fatal("precondition: the key alone is redacted")
	}
	if got := r.RedactText(in); strings.Contains(got, key) {
		t.Errorf("key followed by a zero-width space survived: %q", got)
	}
	// And the other direction still works: a token split by one.
	pat := g.githubPAT()
	split := pat[:10] + "\u200b" + pat[10:]
	if got := r.RedactText("x " + split + " y " + key + "\u200bZ"); strings.Contains(got, pat[10:]) || strings.Contains(got, key) {
		t.Errorf("split token or bounded key survived: %q", got)
	}
}

// TestRejectedMatchDoesNotHideNestedAssignment: a value the shape check
// rejects (prose in quotes) can hold a real assignment.
func TestRejectedMatchDoesNotHideNestedAssignment(t *testing.T) {
	g := newFakeGen(4203)
	pw := g.shortPassword()
	tok := g.opaqueToken(32)
	r := builtinRedactor()
	for _, in := range []string{
		`token="see below password=` + pw + `"`,
		`secret: "the value is in api_key=` + tok + ` for now"`,
		`password='ask ops, or use token=` + tok + `'`,
		`token=<token>&password=` + pw,
		`note: token = "not set yet" then password = "` + pw + `"`,
	} {
		got := r.RedactText(in)
		if strings.Contains(got, pw) || strings.Contains(got, tok) {
			t.Errorf("nested secret survived:\n  in: %q\n out: %q", in, got)
		}
		out, _, _ := r.RedactJSON(mcpToolResult(in))
		if s := string(out); strings.Contains(s, pw) || strings.Contains(s, tok) {
			t.Errorf("nested secret survived in JSON: %s", s)
		}
	}
	// Same through the whole-text path of a refined pattern and Matches.
	for i := range BuiltInPatterns {
		p := &BuiltInPatterns[i]
		if p.Name != "credential-assignment" {
			continue
		}
		in := `token="see below password=` + pw + `"`
		if !p.Matches(in) {
			t.Error("Matches must look inside a rejected match")
		}
		ru := rule{re: p.Pattern, refine: p.refine}
		spans := ru.appendSpans([]byte(in), 0, len(in), nil)
		if len(spans) != 1 || in[spans[0].start:spans[0].end] != pw {
			t.Errorf("appendSpans = %v, want the nested password", spans)
		}
	}
}

// TestDollarAndBracketPasswordsAreNotPlaceholders: only the conventional
// spellings of a reference are kept; a value that merely starts with "$",
// "<", "!", "%", "[", "{" or "#" is a credential.
func TestDollarAndBracketPasswordsAreNotPlaceholders(t *testing.T) {
	r := builtinRedactor()
	secrets := []string{
		"$ecret7", "$ummer2024", "$tr0ng!pw", "$abc", "$Password1", "$(pa55w0rd", "$1abc9",
		"!Summer2024", "!Qaz2wsx", "%Tgb6yhn", "[Admin]123", "{s3cret}!", "#Hash2024", "*star9pw",
	}
	for _, v := range secrets {
		for _, line := range []string{"DB_PASSWORD=" + v, "password=" + v, "password: " + v} {
			if got := r.RedactText(line); strings.Contains(got, v) {
				t.Errorf("password starting with a special character survived: %q -> %q", line, got)
			}
		}
	}
	// A value containing "<" or ">" after its first character is redacted
	// whole. (One that starts with "<" is not matched in free text: that
	// position is where HTML and <placeholders> live. Documented limit.)
	if got := r.RedactText("password=pa<ss>w0rd9"); strings.Contains(got, "w0rd9") {
		t.Errorf("value with angle brackets inside survived: %q", got)
	}

	// References to a value defined elsewhere: kept by every rule.
	refs := []string{
		"$TOKEN", "$DB_PASSWORD_2", "${DB_PASSWORD}", "${DB_PASSWORD:-}", "${{secrets.DB}}", "$1",
		"$(cat", "$(pass", "$(</run/secrets/db)", "$(vault)", "<password>", "<your-password>", "<db_password>",
	}
	// Masks and format fields: kept by the free-text assignment rule. (The
	// .env rule redacts them as it always has: in a .env file the right-hand
	// side is the value.)
	masks := []string{
		"%s", "%(password)s", "%DB_PASSWORD%", "[hidden]", "[REDACTED]", "{password}", "{0}", "********", "***redacted", "!Ref", "!vault",
	}
	for _, v := range refs {
		for _, line := range []string{"DB_PASSWORD=" + v, "password=" + v, "password: " + v} {
			if got := r.RedactText(line); got != line {
				t.Errorf("reference changed: %q -> %q", line, got)
			}
		}
	}
	for _, v := range masks {
		for _, line := range []string{"password=" + v, "password: " + v} {
			if got := r.RedactText(line); got != line {
				t.Errorf("mask changed: %q -> %q", line, got)
			}
		}
	}
}

// TestRedactStreamHoldsBackOpenPrivateKey splits a private key that has no
// END line (and one that has) at every chunk boundary the stream can
// produce: no body line may reach the output.
func TestRedactStreamHoldsBackOpenPrivateKey(t *testing.T) {
	t.Parallel()
	g := newFakeGen(4204)
	r := builtinRedactor()
	lines := make([]string, 40)
	for i := range lines {
		lines[i] = g.chars(base64Std, 64)
	}
	begin := dashes() + "BEGIN RSA PRIVATE KEY" + dashes()
	end := dashes() + "END RSA PRIVATE KEY" + dashes()
	for name, pem := range map[string]string{
		"truncated":           begin + "\n" + strings.Join(lines, "\n") + "\n",
		"truncated, crlf":     begin + "\r\n" + strings.Join(lines, "\r\n") + "\r\n",
		"truncated, escaped":  begin + `\n` + strings.Join(lines, `\n`) + `\n`,
		"complete":            begin + "\n" + strings.Join(lines, "\n") + "\n" + end + "\n",
		"truncated, then eof": begin + "\n" + strings.Join(lines, "\n"),
	} {
		scanAt := r.bufferSize + defaultMaxOverlap
		for _, readSize := range []int{65, 4096} {
			// Slide the key across the first scan boundary one line at a
			// time, and a few odd offsets within a line.
			step := 31
			if raceEnabled {
				step = 127
			}
			for shift := -len(pem) - 70; shift <= 70; shift += step {
				offset := scanAt + shift
				if offset < 0 {
					continue
				}
				payload := append(bytes.Repeat([]byte("x "), offset/2), pem...)
				if name != "truncated, then eof" {
					payload = append(payload, bytes.Repeat([]byte("y "), 5000)...)
				}
				var out bytes.Buffer
				if err := r.RedactStream(&chunkedReader{data: payload, n: readSize}, &out); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				for i, l := range lines {
					if strings.Contains(got, l[:32]) || strings.Contains(got, l[32:]) {
						t.Fatalf("%s readSize=%d offset=%d: body line %d leaked", name, readSize, offset, i)
					}
				}
				if !strings.Contains(got, SecretRedacted) {
					t.Fatalf("%s readSize=%d offset=%d: no marker", name, readSize, offset)
				}
			}
		}
	}
}

func TestOpenPrivateKeyStart(t *testing.T) {
	d := dashes()
	closedThenOpen := d + "BEGIN PRIVATE KEY" + d + "\nA\n" + d + "END PRIVATE KEY" + d + "\n" + d + "BEGIN OPENSSH PRIVATE KEY" + d + "\nb3Bl"
	for in, want := range map[string]int{
		"":            -1,
		"no key here": -1,
		"ab" + d + "BEGIN RSA PRIVATE KEY" + d + "\nMIIE":                    2,
		d + "BEGIN PRIVATE KEY" + d + "\nMIIE\n" + d + "END PRIVATE KEY" + d: -1,
		d + "BEGIN CERTIFICATE" + d + "\n" + strings.Repeat("A", 64):         -1,
		"x" + d + "BEGIN RSA PRIV":                                           1,
		"x" + d + "BEGIN ":                                                   1,
		d + "BEGIN PUBLIC KEY" + d + "\nMIIB":                                -1,
		closedThenOpen:                                                       strings.LastIndex(closedThenOpen, d+"BEGIN"),
	} {
		if got := openPrivateKeyStart([]byte(in)); got != want {
			t.Errorf("openPrivateKeyStart(%q) = %d, want %d", in, got, want)
		}
	}
}
