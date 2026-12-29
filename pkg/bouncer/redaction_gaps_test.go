package bouncer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// Redaction gaps closed after the security audit (finding M4): shapes that
// used to pass through RedactJSON with the default configuration, and the
// look-alikes that must keep passing through. Every token-shaped value is
// generated at run time (see fakesecrets_test.go).

// gapCase is one leaking shape: text carries secret, and keep (optional)
// is context that must survive.
type gapCase struct {
	name, text, secret, keep string
}

func dashes() string { return strings.Repeat("-", 5) }

func gapCases(g *fakeGen) []gapCase {
	pw := g.shortPassword()
	tok := g.opaqueToken(36)
	bearer := g.opaqueToken(40)
	sig := base64.StdEncoding.EncodeToString([]byte(g.chars(alphaNum, 32)))
	azureKey := base64.StdEncoding.EncodeToString([]byte(g.chars(alphaNum, 64)))
	awsSecret := g.awsSecret()
	_, pemBody := g.pemBlock("RSA PRIVATE KEY")
	_, pkcs8Body := g.pemBlock("PRIVATE KEY")
	slashPW := g.chars(lowerAlpha, 4) + "/" + g.opaqueToken(12)
	pat := g.githubPAT()[:38] + "42"
	antKey := g.anthropic()[:60] + "7"
	slack := g.slackBot()
	gitlab := g.gitlabPAT() + "9"
	return []gapCase{
		{"lowercase password=", "login with password=" + pw + " on staging", pw, "login with password="},
		{"lowercase password:", "password: " + pw, pw, "password: "},
		{"db_password:", "db_password: " + pw + "\nhost: db.internal", pw, "host: db.internal"},
		{"quoted password", `{user: "app", password: "` + pw + `"}`, pw, `user: "app"`},
		{"export lowercase token", "export github_token=" + tok, tok, "export github_token="},
		{"api_key:", "api_key: " + tok, tok, "api_key: "},
		{"apiKey quoted", `const client = new Client({ apiKey="` + tok + `" })`, tok, "apiKey="},
		{"bearer opaque", "Authorization: Bearer " + bearer, bearer, "Authorization: Bearer "},
		{"curl bearer opaque", `curl -H "authorization: bearer ` + bearer + `" https://api.example.com`, bearer, "https://api.example.com"},
		{"query access_token", "GET https://api.example.com/v1/me?access_token=" + tok + "&fields=id", tok, "&fields=id"},
		{"query token", "https://example.com/dl?file=a.zip&token=" + tok, tok, "file=a.zip"},
		{"query sig", "https://acct.blob.core.windows.net/c/b.txt?sv=2022-11-02&sr=b&sig=" + sig, sig[:20], "sv=2022-11-02"},
		{"set-cookie", "Set-Cookie: session=" + tok + "; Path=/; HttpOnly; Secure", tok, "Set-Cookie: "},
		{"cookie", "Cookie: theme=dark; sessionid=" + tok, tok, "Cookie: "},
		{"SecretAccessKey", "AccessKeyId: n/a\nSecretAccessKey: " + awsSecret + "\nRegion: eu-west-1", awsSecret, "Region: eu-west-1"},
		{"azure AccountKey", "DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=" + azureKey + ";EndpointSuffix=core.windows.net", azureKey[:20], "EndpointSuffix=core.windows.net"},
		{"connection string Password", "Server=tcp:db.internal,1433;Database=app;User Id=sa;Password=" + pw + ";Encrypt=true", pw, "Encrypt=true"},
		{"pem without end", "ssh key:\n" + dashes() + "BEGIN RSA PRIVATE KEY" + dashes() + "\n" + pemBody[:200], pemBody[:64], "ssh key:"},
		{"pkcs8 pem without end", dashes() + "BEGIN PRIVATE KEY" + dashes() + "\n" + pkcs8Body, pkcs8Body[65:129], ""},
		{"dsn password with slash", "MONGO=mongodb://app:" + slashPW + "@db.internal:27017/app", slashPW, "@db.internal:27017/app"},
		{"upper github prefix", "token " + upperPrefixed(pat) + " leaked", pat[4:], "leaked"},
		{"all upper github token", "token " + strings.ToUpper(pat) + " leaked", strings.ToUpper(pat[4:]), "leaked"},
		{"upper anthropic prefix", "key " + strings.ToUpper(antKey[:7]) + antKey[7:], antKey[7:], "key "},
		{"upper slack prefix", upperPrefixed(slack), slack[5:], ""},
		{"upper gitlab prefix", upperPrefixed(gitlab), gitlab[6:], ""},
	}
}

// textOf returns the content text of an mcpToolResult document.
func textOf(t *testing.T, doc []byte) string {
	t.Helper()
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(doc, &res); err != nil || len(res.Content) != 1 {
		t.Fatalf("not a tool result: %v: %s", err, doc)
	}
	return res.Content[0].Text
}

func TestRedactionGaps_Shapes(t *testing.T) {
	r := builtinRedactor()
	for _, c := range gapCases(newFakeGen(4104)) {
		t.Run(c.name, func(t *testing.T) {
			check := func(mode, got string) {
				t.Helper()
				if strings.Contains(got, c.secret) {
					t.Errorf("%s: secret survived: %q", mode, got)
				}
				if c.keep != "" && !strings.Contains(got, c.keep) {
					t.Errorf("%s: context %q lost: %q", mode, c.keep, got)
				}
			}
			check("text", r.RedactText(c.text))

			out, n, err := r.RedactJSON(mcpToolResult(c.text))
			if err != nil || n == 0 || !json.Valid(out) {
				t.Fatalf("json: n=%d err=%v valid=%v: %s", n, err, json.Valid(out), out)
			}
			check("json", textOf(t, out))

			// The same text inside a JSON document that is itself a string
			// (MCP content[].text holding JSON).
			inner, _ := json.Marshal(map[string]string{"output": c.text})
			out, n, _ = r.RedactJSON(mcpToolResult(string(inner)))
			if n == 0 || !json.Valid(out) {
				t.Fatalf("nested json: n=%d valid=%v: %s", n, json.Valid(out), out)
			}
			var innerDoc map[string]string
			if err := json.Unmarshal([]byte(textOf(t, out)), &innerDoc); err != nil {
				t.Fatalf("nested json: inner document broken: %v", err)
			}
			check("nested json", innerDoc["output"])

			// Not JSON at all: the byte-level fallback.
			raw, _, _ := r.RedactJSON([]byte("not json: " + c.text))
			check("bytes", string(raw))
		})
	}
}

func TestRedactionGaps_JSONKeys(t *testing.T) {
	g := newFakeGen(4105)
	pw := g.shortPassword()
	tok := g.opaqueToken(32)
	dockerAuth := base64.StdEncoding.EncodeToString([]byte("svc:" + g.opaqueToken(20)))
	randomKey := g.opaqueToken(44)
	r := builtinRedactor()
	for _, c := range []struct{ in, want string }{
		{`{"pass":"` + pw + `"}`, `{"pass":"[SECRET_REDACTED]"}`},
		{`{"user":"sa","Pass":"` + pw + `!"}`, `{"user":"sa","Pass":"[SECRET_REDACTED]"}`},
		{`{"credentials":"` + tok + `"}`, `{"credentials":"[SECRET_REDACTED]"}`},
		{`{"auths":{"ghcr.io":{"auth":"` + dockerAuth + `"}}}`, `{"auths":{"ghcr.io":{"auth":"[SECRET_REDACTED]"}}}`},
		{`{"auth":"Basic ` + dockerAuth + `"}`, `{"auth":"[SECRET_REDACTED]"}`},
		{`{"name":"primary","key":"` + randomKey + `"}`, `{"name":"primary","key":"[SECRET_REDACTED]"}`},
		{`{"connection_string":"Server=db;User Id=sa;Password=` + pw + `;Encrypt=true"}`,
			`{"connection_string":"Server=db;User Id=sa;Password=[SECRET_REDACTED];Encrypt=true"}`},
		{`{"connection_string":"postgres://app:` + tok + `@db:5432/app"}`,
			`{"connection_string":"postgres://app:[SECRET_REDACTED]@db:5432/app"}`},
		// A zero-width space does not hide a sensitive key.
		{`{"pass\u200bword":"` + pw + `"}`, `{"pass\u200bword":"[SECRET_REDACTED]"}`},
	} {
		out, n, _ := r.RedactJSON([]byte(c.in))
		if n != 1 || string(out) != c.want {
			t.Errorf("RedactJSON(%s)\n got %s (n=%d)\nwant %s", c.in, out, n, c.want)
		}
	}
}

// TestRedactionGaps_Negatives lists ordinary tool traffic that mentions
// credentials without holding one. Nothing in it may change.
func TestRedactionGaps_Negatives(t *testing.T) {
	texts := []string{
		// Prose.
		"the password: field is required",
		"Password: at least 12 characters, one digit and one symbol.",
		"Token: required. The token is returned by the login endpoint.",
		"Set the secret: see the deployment guide for details.",
		"Bearer authentication is required; bearer tokens expire after one hour.",
		"Cookies are small files; the Cookie: header carries them.",
		"A signature (sig) is appended to the design=modern URL.",
		// Placeholders in documentation.
		"curl https://api.example.com/v1/me?token=<token>",
		"export API_TOKEN=$TOKEN",
		"password=${DB_PASSWORD}",
		"token=xxx",
		"token=xxxxxxxxxxxxxxxx",
		"api_key=your-token-here",
		"api_key: YOUR_API_KEY_HERE",
		"password: ********",
		"password: [hidden]",
		"client_secret={{ vault_client_secret }}",
		"Authorization: Bearer <access_token>",
		"Authorization: Bearer $ACCESS_TOKEN",
		`-H "Authorization: Bearer ${GITHUB_TOKEN}"`,
		"Password: !Ref DatabasePassword",
		"token: ${{ secrets.GITHUB_TOKEN }}",
		// Code.
		`password = getenv("X")`,
		`password = os.environ["DB_PASSWORD"]`,
		"password: str",
		"token: string",
		"password: Optional[str] = None",
		"token := os.Getenv(\"GITHUB_TOKEN\")",
		"return &Config{Token: token, Password: password, Auth: \"basic\"}",
		"this.password = password;",
		"api_key=settings.OPENAI_API_KEY",
		"apiKey: process.env.API_KEY,",
		"secret: cfg.oauth2.client_secret",
		"password: z.string().min(8)",
		`const { token, expiresIn } = await res.json();`,
		`headers: { Cookie: document.cookie }`,
		`document.cookie = "theme=dark; path=/";`,
		`if (strings.HasPrefix(pem, "` + dashes() + `BEGIN PRIVATE KEY` + dashes() + `")) {`,
		"auth_token = oauth2_token",
		"secret: db-secret-v2",
		"password_hash = sha256(password + salt)",
		"token_type: bearer",
		// Pagination and counters.
		"next_page_token=CAESBgoEbmV4dA12",
		"https://api.example.com/items?pageToken=Cg0IARABGAEiBgoEbmV4dA&limit=50",
		"max_tokens: 4096",
		"total_tokens=1532 prompt_tokens=1200",
		// Environment and URLs.
		"PWD=/home/alice2/project\nOLDPWD=/home/alice2",
		"http://localhost:3000/@vite/client",
		"https://registry.npmjs.org:443/@scope/pkg",
		"redis://cache.internal:6379/0",
		"mongodb://db1:27017,db2:27017/app?replicaSet=rs0",
		"GITHUB_PAT_FOR_RELEASE_AUTOMATION is configured in CI",
		"see TASK-1234, RISK-77 and SK-2 for details",
		"NPM_CONFIG_REGISTRY=https://registry.npmjs.org/",
		// Invisible characters in ordinary text stay where they are.
		"zero\u200bwidth space, a soft\u00adhyphen and a BOM\ufeff in prose",
		"می\u200cخواهم یک کلید بسازم",
	}
	r := builtinRedactor()
	for _, in := range texts {
		if got := r.RedactText(in); got != in {
			t.Errorf("text changed:\n  in: %q\n out: %q", in, got)
		}
		doc := mcpToolResult(in)
		out, n, _ := r.RedactJSON(doc)
		if n != 0 || !bytes.Equal(out, doc) {
			t.Errorf("JSON-embedded text changed (%d redactions):\n  in: %s\n out: %s", n, doc, out)
		}
	}

	docs := []string{
		`{"auth":"none"}`,
		`{"auth":"basic","realm":"api"}`,
		`{"auth":"oauth2"}`,
		`{"auth":{"type":"bearer","scheme":"header"}}`,
		`{"key":"name"}`,
		`{"key":"PROJ-1234","fields":{"summary":"Fix login"}}`,
		`{"Key":"backups/2024/01/db-dump-20240102.sql.gz","Size":1048576}`,
		`{"key":"users/42/profile/avatar-large-2024"}`,
		`{"key":"errors.http404.title","value":"Not found"}`,
		`{"key":"9fceb02d0ae598e95dc970b74767f19372d61af8"}`,
		`{"key":"3f2b8c1e-9a4d-4e7b-8c21-0242ac120002"}`,
		`{"key":"getAccessTokenSilentlyFromCache"}`,
		`{"pass":true}`,
		`{"pass":"failed","fail":0}`,
		`{"pass":"first"}`,
		`{"credentials":"include","mode":"cors"}`,
		`{"credentials":"same-origin"}`,
		`{"credentials":{"type":"service_principal"}}`,
		`{"connection_string":"sqlite:///tmp/app.db"}`,
		`{"next_page_token":"CAESBgoEbmV4dA12","max_tokens":4096}`,
		`{"type":"object","properties":{"key":{"type":"string"},"auth":{"type":"string","description":"auth mode: none or basic"},"pass":{"type":"boolean"}}}`,
	}
	for _, in := range docs {
		out, n, _ := r.RedactJSON([]byte(in))
		if n != 0 || string(out) != in {
			t.Errorf("JSON changed (%d redactions):\n  in: %s\n out: %s", n, in, out)
		}
	}
}

// TestRedactionGaps_InvisibleCharacters inserts a zero-width character
// inside a token: the token must go, the output must stay valid JSON, and
// the rest of the text — its own invisible characters included — must not
// change.
func TestRedactionGaps_InvisibleCharacters(t *testing.T) {
	g := newFakeGen(4106)
	r := builtinRedactor()
	tokens := map[string]string{
		"github":   g.githubPAT(),
		"aws":      g.awsKeyID(),
		"slack":    g.slackBot(),
		"jwt":      g.jwt(),
		"password": "password=" + g.shortPassword() + g.chars(alphaNum, 9),
	}
	for _, zw := range []string{"\u200b", "\u200c", "\u200d", "\u2060", "\ufeff", "\u00ad", "\u200e", "\u202e"} {
		for name, tok := range tokens {
			// Inside the prefix, inside the body, and twice.
			for _, at := range [][]int{{2}, {len(tok) / 2}, {3, len(tok) - 5}} {
				var b strings.Builder
				prev := 0
				for _, i := range at {
					b.WriteString(tok[prev:i])
					b.WriteString(zw)
					prev = i
				}
				b.WriteString(tok[prev:])
				broken := b.String()
				pre, post := "note\u200b before ", " and\u200d after"
				text := pre + broken + post

				got := r.RedactText(text)
				tail := tok[len(tok)-4:]
				if !strings.HasPrefix(got, pre) || !strings.HasSuffix(got, post) || strings.Contains(got, tail) || !strings.Contains(got, SecretRedacted) {
					t.Errorf("%s with U+%04X at %v: got %q", name, []rune(zw)[0], at, got)
				}

				// Raw UTF-8 in the JSON string, then \uXXXX escapes.
				raw := mcpToolResult(text)
				escaped := bytes.ReplaceAll(raw, []byte(zw), jsonEscapeRune(zw))
				for _, doc := range [][]byte{raw, escaped} {
					out, n, _ := r.RedactJSON(doc)
					if n == 0 || !json.Valid(out) {
						t.Errorf("%s with U+%04X: n=%d valid=%v: %s", name, []rune(zw)[0], n, json.Valid(out), out)
						continue
					}
					txt := textOf(t, out)
					if !strings.HasPrefix(txt, pre) || !strings.HasSuffix(txt, post) || strings.Contains(txt, tail) {
						t.Errorf("%s with U+%04X at %v (JSON): got %q", name, []rune(zw)[0], at, txt)
					}
				}
			}
		}
	}
}

// jsonEscapeRune returns the \uXXXX escape of a one-rune string.
func jsonEscapeRune(s string) []byte {
	const hex = "0123456789abcdef"
	r := []rune(s)[0]
	return []byte{'\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf]}
}

func TestStripInvisibleAndMapBack(t *testing.T) {
	orig := []byte("ab\u200bcd\ufeffef\u00adgh")
	norm := stripInvisible(nil, orig)
	if string(norm) != "abcdefgh" {
		t.Fatalf("stripInvisible = %q", norm)
	}
	// "bc" straddles one invisible character, "efgh" two; "a" none.
	spans := mapSpansToOriginal(orig, []span{{0, 1}, {1, 3}, {4, 8}})
	want := []string{"a", "b\u200bc", "ef\u00adgh"}
	if len(spans) != len(want) {
		t.Fatalf("spans = %v", spans)
	}
	for i, sp := range spans {
		if got := string(orig[sp.start:sp.end]); got != want[i] {
			t.Errorf("span %d = %q, want %q", i, got, want[i])
		}
	}
	// Bytes that only look like the start of an invisible character.
	for _, s := range []string{"\xe2", "\xe2\x80", "é—“", "\xef\xbb", "\xc2"} {
		if got := stripInvisible(nil, []byte(s)); string(got) != s {
			t.Errorf("stripInvisible(%q) = %q", s, got)
		}
	}
}

// TestLineWindowsMatchWholeTextScan checks the invariant behind
// SecretPattern.lines: running a windowed pattern over the lines of its
// keywords finds exactly what running it over the whole text finds.
func TestLineWindowsMatchWholeTextScan(t *testing.T) {
	g := newFakeGen(4107)
	r := builtinRedactor()
	naive := func(s []byte) []span {
		var out []span
		for i := range r.rules {
			out = r.rules[i].appendSpans(s, 0, len(s), out)
		}
		return mergeSpans(out)
	}
	cases := gapCases(g)
	parts := make([]string, 0, len(cases))
	for _, c := range cases {
		parts = append(parts, c.text)
	}
	for _, c := range builtinPatternCases() {
		for _, pc := range c.pos {
			parts = append(parts, pc.text)
		}
		parts = append(parts, c.neg...)
	}
	basic, jwt, aws := g.basicCreds(), g.jwt(), g.awsSecret()
	parts = append(parts,
		// Matches that span lines, as far as each pattern allows.
		"Authorization\n:\nBasic\n"+basic,
		"authorization:\n\n\n  basic\n\n"+basic,
		"Bearer\n"+jwt,
		"bearer \n\n\t"+jwt+"\nbearer\nbearer\n"+jwt,
		"aws_secret_access_key\n=\n"+aws,
		"aws_secret_access_key =\n\n\""+aws+"\"\n",
		"password=\n"+g.shortPassword(),
		"api_key=\n"+strings.Repeat("q", 20),
	)
	docs := []string{
		strings.Join(parts, "\n"),
		strings.Join(parts, "\r\n"),
		strings.Join(parts, " "),
		strings.Join(parts, "\n\n"),
		buildMixedText(128 << 10),
	}
	for i, doc := range docs {
		got, want := r.findSpansInto([]byte(doc), nil), naive([]byte(doc))
		if len(got) != len(want) {
			t.Fatalf("doc %d: %d spans with windows, %d without", i, len(got), len(want))
		}
		for k := range got {
			if got[k] != want[k] {
				t.Fatalf("doc %d: span %d is %v (%q) with windows, %v (%q) without", i, k,
					got[k], doc[got[k].start:got[k].end], want[k], doc[want[k].start:want[k].end])
			}
		}
		if len(got) == 0 {
			t.Fatalf("doc %d: no spans at all", i)
		}
	}
}

// TestRedactStreamNewShapesAtBoundaries feeds the shape-checked patterns
// through RedactStream with the secret straddling the read and scan
// boundaries: no part of it may be emitted.
func TestRedactStreamNewShapesAtBoundaries(t *testing.T) {
	g := newFakeGen(4108)
	r := builtinRedactor()
	tok := g.opaqueToken(40)
	cases := []gapCase{
		{name: "assignment", text: "password=" + tok + ",", secret: tok},
		{name: "assignment trailing punctuation", text: "token=" + tok + ").", secret: tok},
		{name: "bearer", text: "Authorization: Bearer " + tok, secret: tok},
		{name: "cookie", text: "Set-Cookie: sid=" + tok + "; Path=/", secret: tok},
		{name: "query", text: "https://example.com/?a=1&sig=" + tok + "&b=2", secret: tok},
		{name: "upper prefix", text: upperPrefixed(g.githubPAT()[:38] + "42"), secret: ""},
	}
	cases[5].secret = cases[5].text[4:]
	for _, c := range cases {
		for _, readSize := range []int{1, 7, 4096} {
			for offset := 4096 - 80; offset < 4096+80; offset += 3 {
				payload := append(bytes.Repeat([]byte(" "), offset), c.text...)
				payload = append(payload, bytes.Repeat([]byte(" "), 300)...)
				var out bytes.Buffer
				if err := r.RedactStream(&chunkedReader{data: payload, n: readSize}, &out); err != nil {
					t.Fatal(err)
				}
				got := out.String()
				if strings.Contains(got, c.secret[:8]) || strings.Contains(got, c.secret[len(c.secret)-8:]) {
					t.Fatalf("%s readSize=%d offset=%d: secret leaked: %q", c.name, readSize, offset, strings.TrimSpace(got))
				}
				if !strings.Contains(got, SecretRedacted) {
					t.Fatalf("%s readSize=%d offset=%d: no marker", c.name, readSize, offset)
				}
			}
		}
	}
}

func TestMatchSecretAppliesShapeChecks(t *testing.T) {
	g := newFakeGen(4109)
	has := func(names []string, want string) bool {
		for _, n := range names {
			if n == want {
				return true
			}
		}
		return false
	}
	if !has(MatchSecret("password="+g.shortPassword()), "credential-assignment") {
		t.Error("credential-assignment should match a password assignment")
	}
	if has(MatchSecret("the password: field is required"), "credential-assignment") {
		t.Error("credential-assignment must not match prose")
	}
}

// TestEnvFileSecretKeepsVariableReferences: a pure reference to another
// variable is not a secret, a value that only starts with "$" is.
func TestEnvFileSecretKeepsVariableReferences(t *testing.T) {
	r := builtinRedactor()
	for _, in := range []string{
		"export API_TOKEN=$TOKEN",
		"DB_PASSWORD=${DB_PASSWORD_FILE}",
		"DB_PASSWORD=$(pass show db)",
		"API_KEY=<your-key>",
	} {
		if got := r.RedactText(in); got != in {
			t.Errorf("reference changed: %q -> %q", in, got)
		}
	}
	g := newFakeGen(4110)
	secret := "$" + g.shortPassword() + "!x"
	if got := r.RedactText("DB_PASSWORD=" + secret); strings.Contains(got, secret) {
		t.Errorf("value starting with $ survived: %q", got)
	}
}
