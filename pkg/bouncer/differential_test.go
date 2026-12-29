package bouncer

import (
	"math/rand"
	"strings"
	"testing"
)

// The redactor runs some rules through fast paths: a rule with a line
// window only looks at the lines that hold its keyword, and an anchored
// rule only tries its pattern at the names its keywords are part of, on a
// bounded slice first. Those paths must never find less than the plain
// execution of the same patterns over the whole text (newPlainRedactor).
// The tests below check exactly that: every byte the plain engine redacts,
// the optimized engine redacts too.

// uncovered returns the first byte range the plain engine redacts and the
// optimized engine does not, or ok=true.
func uncovered(fast, plain *Redactor, text []byte) (start, end int, ok bool) {
	want := plain.findSpansInto(text, nil)
	if len(want) == 0 {
		return 0, 0, true
	}
	got := fast.findSpansInto(text, nil)
	covered := make([]bool, len(text))
	for _, sp := range got {
		for i := sp.start; i < sp.end; i++ {
			covered[i] = true
		}
	}
	for _, sp := range want {
		for i := sp.start; i < sp.end; i++ {
			if !covered[i] {
				j := i
				for j < sp.end && !covered[j] {
					j++
				}
				return i, j, false
			}
		}
	}
	return 0, 0, true
}

func assertCovers(t *testing.T, fast, plain *Redactor, text string) {
	t.Helper()
	if a, b, ok := uncovered(fast, plain, []byte(text)); !ok {
		lo, hi := a-80, b+40
		if lo < 0 {
			lo = 0
		}
		if hi > len(text) {
			hi = len(text)
		}
		t.Fatalf("the plain patterns redact bytes [%d,%d) that the optimized engine leaves (text of %d bytes):\n...%q...", a, b, len(text), text[lo:hi])
	}
}

// TestAnchoredRuleRetriesBeyondTheShortSlice: an attempt that fails on the
// first anchorSpan bytes is not final.
func TestAnchoredRuleRetriesBeyondTheShortSlice(t *testing.T) {
	t.Parallel()
	g := newFakeGen(5101)
	fast, plain := builtinRedactor(), newPlainRedactor(PatternsToRegexps(BuiltInPatterns))
	long := func(n int) string { return g.chars(alphaNum, n) }
	cases := map[string]struct{ text, secret string }{}
	add := func(name, text, secret string) { cases[name] = struct{ text, secret string }{text, secret} }

	for _, n := range []int{200, 257, 300, 600, 5000} {
		pw := long(n/2) + "/" + long(n/2)
		add("dsn password with a slash, "+itoa(n)+" bytes", "db: postgres://svc:"+pw+"@db.internal:5432/app", pw)
	}
	for _, n := range []int{400, 513, 600, 2000, 9000} {
		v := long(n/2) + ";x&y" + long(n/2)
		add("double-quoted value with ; and &, "+itoa(n)+" bytes", `client_secret = "`+v+`"`, v)
		add("single-quoted value with ; and &, "+itoa(n)+" bytes", `api_key: '`+v+`'`, v)
	}
	// The same after several attempts that fail on the same line.
	pw := long(400) + "/" + long(400)
	add("dsn after failed attempts on the line",
		strings.Repeat("redis://cache:6379/0 ", 12)+"postgres://svc:"+pw+"@db/app", pw)
	v := long(700) + ";" + long(100)
	add("quoted value after failed attempts on the line",
		strings.Repeat("token count, ", 12)+`secret="`+v+`"`, v)
	// A name longer than maxKeyNameLen.
	for _, n := range []int{maxKeyNameLen + 1, 300, 1000, 70000} {
		p := g.shortPassword() + long(6)
		add("key of "+itoa(n)+" bytes", strings.Repeat("x", n-len("_password"))+"_password="+p, p)
		add("key of "+itoa(n)+" bytes made of keywords", strings.Repeat("token", n/5)+"_password="+p, p)
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if out := plain.RedactText(c.text); strings.Contains(out, c.secret) {
				t.Fatalf("precondition: the plain patterns do not redact this case")
			}
			if out := fast.RedactText(c.text); strings.Contains(out, c.secret) {
				t.Errorf("secret survived (%d bytes of text)", len(c.text))
			}
			assertCovers(t, fast, plain, c.text)
		})
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// docGen builds random text out of the pieces the rules react to.
type docGen struct {
	g   *fakeGen
	rng *rand.Rand
}

func (d *docGen) pick(s ...string) string { return s[d.rng.Intn(len(s))] }

func (d *docGen) length() int {
	switch d.rng.Intn(8) {
	case 0:
		return 230 + d.rng.Intn(60) // around the DSN slice
	case 1:
		return 470 + d.rng.Intn(80) // around the assignment slice
	case 2:
		return 600 + d.rng.Intn(3000)
	default:
		return 4 + d.rng.Intn(40)
	}
}

func (d *docGen) value() string {
	n := d.length()
	switch d.rng.Intn(9) {
	case 0:
		return d.g.chars(alphaNum, n)
	case 1:
		return d.g.chars(alphaNum, n/2) + d.pick(";", "&", "/", " ", ";x&") + d.g.chars(alphaNum, n/2+1)
	case 2:
		return d.g.chars(alphaNum, n/2) + "/" + d.g.chars(alphaNum, n/2+1)
	case 3:
		return d.pick("${TOKEN}", "$HOME", "<your-token>", "changeme", "true", "null", "example", "xxxxxxxx")
	case 4:
		return d.g.githubPAT()
	case 5:
		return d.g.chars(alphaNum+"$!%[{(<>", n)
	case 6:
		return d.pick("getenv(", "os.environ[", "config.") + d.g.chars(alphaNum, 6)
	case 7:
		return d.g.chars("abc def ghi ", n)
	default:
		return d.g.shortPassword() + d.g.chars(alphaNum, 4)
	}
}

func (d *docGen) key() string {
	kw := d.pick("password", "passwd", "secret", "token", "api_key", "apikey", "access_key", "private-key", "pass", "pwd", "PASSWORD", "Token", "auth", "session", "name", "id")
	switch d.rng.Intn(8) {
	case 0:
		return kw
	case 1:
		return strings.Repeat(d.pick("x", "token", "a.b-", "_"), d.rng.Intn(400)) + "_" + kw
	case 2:
		return kw + "_" + d.g.chars("abcdef", 3)
	default:
		return d.pick("db_", "DB.", "app-", "client_", "", "my") + kw
	}
}

func (d *docGen) piece() string {
	q := d.pick(`"`, `'`, "", "", `\"`)
	op := d.pick("=", ": ", " = ", ":=", "=>", ":", "==", " : ")
	switch d.rng.Intn(16) {
	case 0, 1, 2, 3:
		return d.key() + op + q + d.value() + q
	case 4:
		return d.pick("postgres", "mysql", "mongodb+srv", "redis", "amqp", "POSTGRESQL", "xpostgres") + "://" +
			d.pick("user", "svc", "") + ":" + d.value() + d.pick("@", "@", "") + "host/db"
	case 5:
		return d.pick("Authorization", "authorization", "Proxy-Authorization") + ": " + d.pick("Bearer ", "bearer ", "Basic ", "Token ") + d.value()
	case 6:
		return d.pick("Cookie", "Set-Cookie", "cookie") + ": " + d.key() + "=" + d.value() + "; " + d.key() + "=" + d.value()
	case 7:
		return "https://h.example/p?" + d.pick("sig", "signature", "X-Amz-Signature", "token", "access_token", "key") + "=" + d.value() + "&x=1"
	case 8:
		return d.pick(d.g.githubPAT(), d.g.awsKeyID(), d.g.jwt(), d.g.slackBot(), d.g.stripeTest(), d.g.googleAPIKey())
	case 9:
		return strings.Repeat(d.pick("token ", "password", "secret=", "redis://c:1/ ", "postgres://u:p/ ", "key: ", "token=tokentoken "), 1+d.rng.Intn(20))
	case 10:
		return "-----BEGIN " + d.pick("RSA ", "EC ", "", "OPENSSH ") + "PRIVATE KEY-----\n" + d.g.chars(base64Std, 64) + "\n" + d.pick("-----END PRIVATE KEY-----", "")
	case 11:
		return d.pick("\u200b", "\u00ad", "\ufeff", "\u202e")
	case 12:
		return "export " + strings.ToUpper(d.key()) + "=" + q + d.value() + q
	case 13:
		return `{"` + d.key() + `": "` + d.value() + `", "n": 1}`
	default:
		return d.g.chars("abcdefghij klmno pqrst,. ", 1+d.rng.Intn(60))
	}
}

func (d *docGen) doc() string {
	var b strings.Builder
	for n := 1 + d.rng.Intn(14); n > 0; n-- {
		b.WriteString(d.piece())
		b.WriteString(d.pick("\n", "\n", " ", "; ", ", ", "\r\n", "\n\n", "\t", ""))
	}
	return b.String()
}

// TestOptimizedEngineCoversPlainPatterns is the property test: on random
// documents made of assignments, DSNs, headers, cookies, URLs, tokens,
// keyword noise and long values, the optimized engine redacts at least
// every byte the plain patterns redact.
func TestOptimizedEngineCoversPlainPatterns(t *testing.T) {
	t.Parallel()
	fast, plain := builtinRedactor(), newPlainRedactor(PatternsToRegexps(BuiltInPatterns))
	docs := 3000
	if raceEnabled || testing.Short() {
		docs = 300
	}
	d := &docGen{g: newFakeGen(5102), rng: rand.New(rand.NewSource(5102))}
	for i := 0; i < docs; i++ {
		assertCovers(t, fast, plain, d.doc())
	}
}

// FuzzOptimizedEngineCoversPlainPatterns checks the same property on
// arbitrary input (`go test -fuzz FuzzOptimizedEngineCoversPlainPatterns
// ./pkg/bouncer`). Its seeds run with the ordinary tests.
func FuzzOptimizedEngineCoversPlainPatterns(f *testing.F) {
	d := &docGen{g: newFakeGen(5103), rng: rand.New(rand.NewSource(5103))}
	for i := 0; i < 40; i++ {
		f.Add(d.doc())
	}
	f.Add("password" + strings.Repeat(" ", 600) + "= " + d.g.chars(alphaNum, 12))
	f.Add(strings.Repeat("token=", 300) + `"` + d.g.chars(alphaNum, 700) + `"`)
	fast, plain := builtinRedactor(), newPlainRedactor(PatternsToRegexps(BuiltInPatterns))
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 1<<16 {
			return
		}
		if a, b, ok := uncovered(fast, plain, []byte(text)); !ok {
			t.Fatalf("plain redacts [%d,%d), optimized does not: %q", a, b, text)
		}
	})
}
