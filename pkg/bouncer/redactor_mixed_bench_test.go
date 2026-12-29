package bouncer

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// Mixed-content benchmark: ~1 MiB of what tool traffic really looks like
// (prose, source code, log lines, URLs, nested JSON records) with a handful
// of secrets. Unlike buildStructuredPayload it is full of the words the
// keyword prefilter triggers on (password, token, key, auth, secret, ...) in
// harmless positions, so it measures the cost of patterns that have to look
// at ordinary text and decide it is not a credential.

const mixedBenchSize = 1 << 20

var mixedProse = []string{
	"The deployment pipeline rotates credentials every ninety days; when a password expires the operator receives a notification and must request a new token through the self-service portal.",
	"To authenticate, pass your API key in the X-Api-Key header. Never commit a secret to the repository: use the secret manager and reference it by name, for example token=<your-token> or password: ${DB_PASSWORD}.",
	"Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore et dolore magna aliqua. Ut enim ad minim veniam, quis nostrud exercitation ullamco laboris.",
	"The key insight of the paper is that authorization decisions can be cached per session; the cookie only carries an opaque identifier and the signature is verified at the edge.",
	"Release notes: fixed a bug where the bearer scheme was matched case-sensitively, improved the access log format, and documented the connection string options (Server, Database, Encrypt).",
}

var mixedCode = []string{
	"func loadConfig() (*Config, error) {\n\ttoken := os.Getenv(\"GITHUB_TOKEN\")\n\tpassword := os.Getenv(\"DB_PASSWORD\")\n\tif token == \"\" || password == \"\" {\n\t\treturn nil, errors.New(\"missing credentials\")\n\t}\n\treturn &Config{Token: token, Password: password, Auth: \"basic\"}, nil\n}\n",
	"class Settings(BaseModel):\n    password: str\n    api_key: Optional[str] = None\n    token: str = Field(default_factory=lambda: os.environ[\"API_TOKEN\"])\n    auth: Literal[\"none\", \"basic\", \"bearer\"] = \"none\"\n\n    def headers(self) -> dict:\n        return {\"Authorization\": f\"Bearer {self.token}\"}\n",
	"export async function login(user: string, password: string): Promise<Session> {\n  const res = await fetch(`${BASE}/session?redirect=${encodeURIComponent(next)}`, {\n    method: 'POST',\n    headers: { 'Content-Type': 'application/json', Cookie: document.cookie },\n    body: JSON.stringify({ user, password }),\n  });\n  const { token, expiresIn } = await res.json();\n  return { token, key: user, expiresIn };\n}\n",
	"SELECT u.id, u.email, s.session_key, s.created_at FROM users u JOIN sessions s ON s.user_id = u.id WHERE u.password_hash IS NOT NULL AND s.token_type = 'refresh' ORDER BY s.created_at DESC LIMIT 100;\n",
}

var mixedLogs = []string{
	"2024-05-17T10:22:31.482Z INFO  http: GET /api/v2/projects/4821/issues?page=3&per_page=50&sort=updated&state=open 200 12ms request_id=7f3a9c12-0b6e-4d1a-9f2e-5c8d7a6b4e31\n",
	"2024-05-17T10:22:31.611Z DEBUG auth: session validated user=alice@example.com method=cookie key_id=k-2024-05 ttl=3599s\n",
	"2024-05-17T10:22:32.004Z WARN  db: slow query (843ms) SELECT * FROM audit_log WHERE actor_id = $1 AND created_at > $2 pool=primary conn=postgres://db-primary.internal:5432/app\n",
	"2024-05-17T10:22:32.377Z ERROR upstream: POST https://billing.internal.example.com/v1/charges 502 Bad Gateway retry=2 token_bucket=exhausted sha=9fceb02d0ae598e95dc970b74767f19372d61af8\n",
}

// mixedSecretSnippets returns a few free-text lines carrying a secret each.
func mixedSecretSnippets(g *fakeGen) []string {
	return []string{
		"export GITHUB_TOKEN=" + g.githubPAT() + "\n",
		"aws_secret_access_key = " + g.awsSecret() + "\n",
		"DATABASE_URL=postgres://app:" + g.dsnPassword() + "@db.internal:5432/app\n",
		"Authorization: Bearer " + g.jwt() + "\n",
		"client = OpenAI(api_key=\"" + g.openAILegacy() + "\")\n",
	}
}

// buildMixedText returns ~size bytes of plain text: prose, code and logs,
// with one secret snippet roughly every 100 KB.
func buildMixedText(size int) string {
	g := newFakeGen(777)
	secrets := mixedSecretSnippets(g)
	var b strings.Builder
	b.Grow(size + 4096)
	nextSecret, nSecrets := 50*1024, 0
	for i := 0; b.Len() < size; i++ {
		b.WriteString(mixedProse[i%len(mixedProse)])
		b.WriteString("\n\n")
		b.WriteString(mixedCode[i%len(mixedCode)])
		b.WriteString("\n")
		for k := 0; k < 3; k++ {
			b.WriteString(mixedLogs[(i+k)%len(mixedLogs)])
		}
		b.WriteString("\n")
		if b.Len() >= nextSecret {
			b.WriteString(secrets[nSecrets%len(secrets)])
			nSecrets++
			nextSecret += 100 * 1024
		}
	}
	return b.String()
}

// buildMixedJSON returns a ~size byte JSON-RPC tool result: text content
// blocks (prose, code, logs), a block whose text is itself a JSON document
// of records, and structured content with a few sensitive keys.
func buildMixedJSON(size int) []byte {
	g := newFakeGen(778)
	secrets := mixedSecretSnippets(g)
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type record struct {
		ID       int               `json:"id"`
		Name     string            `json:"name"`
		Key      string            `json:"key"`
		Auth     string            `json:"auth"`
		URL      string            `json:"url"`
		Tags     []string          `json:"tags"`
		Meta     map[string]string `json:"meta"`
		Password string            `json:"password,omitempty"`
	}
	blocks := make([]block, 0, 4096)
	total := 0
	nextSecret, nSecrets := 50*1024, 0
	for i := 0; total < size; i++ {
		var text string
		switch i % 4 {
		case 0:
			text = mixedProse[i%len(mixedProse)] + "\n\n" + mixedProse[(i+1)%len(mixedProse)]
		case 1:
			text = mixedCode[i%len(mixedCode)] + "\n" + mixedCode[(i+2)%len(mixedCode)]
		case 2:
			text = strings.Join(mixedLogs, "")
		case 3:
			recs := make([]record, 0, 4)
			for k := 0; k < 4; k++ {
				n := i*4 + k
				recs = append(recs, record{
					ID:   n,
					Name: "Item " + strconv.Itoa(n) + " — café",
					Key:  "item_" + strconv.Itoa(n),
					Auth: "none",
					URL:  "https://api.example.com/v1/items/" + strconv.Itoa(n) + "?page=2&per_page=50&fields=id,name",
					Tags: []string{"alpha", "beta"},
					Meta: map[string]string{"sha": "9fceb02d0ae598e95dc970b74767f19372d61af8", "created_at": "2024-01-02T03:04:05Z"},
				})
			}
			if total >= nextSecret {
				recs[0].Password = g.password()
			}
			raw, _ := json.Marshal(recs)
			text = string(raw)
		}
		if total >= nextSecret {
			text += "\n" + secrets[nSecrets%len(secrets)]
			nSecrets++
			nextSecret += 100 * 1024
		}
		blocks = append(blocks, block{Type: "text", Text: text})
		total += len(text) + 32
	}
	doc := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      42,
		"result":  map[string]interface{}{"content": blocks, "isError": false},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return raw
}

func BenchmarkRedactJSONMixed1MiB(b *testing.B) {
	data := buildMixedJSON(mixedBenchSize)
	r := NewRedactor(PatternsToRegexps(BuiltInPatterns))
	quietLogs(b)
	out, n, _ := r.RedactJSON(data)
	if n == 0 || !json.Valid(out) {
		b.Fatalf("payload: %d redactions, valid=%v", n, json.Valid(out))
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := r.RedactJSON(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedactTextMixed1MiB(b *testing.B) {
	text := buildMixedText(mixedBenchSize)
	r := NewRedactor(PatternsToRegexps(BuiltInPatterns))
	quietLogs(b)
	if r.RedactText(text) == text {
		b.Fatal("payload: nothing redacted")
	}
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = r.RedactText(text)
	}
}

func BenchmarkRedactBytesMixed1MiB(b *testing.B) {
	data := []byte(buildMixedText(mixedBenchSize))
	r := NewRedactor(PatternsToRegexps(BuiltInPatterns))
	quietLogs(b)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = r.RedactBytes(data)
	}
}

// The same payloads through the plain reference engine (keyword gate, then
// each pattern over the whole text): what a design without line windows
// and keyword anchoring costs.
func BenchmarkPlainRedactJSONMixed1MiB(b *testing.B) {
	data := buildMixedJSON(mixedBenchSize)
	r := newPlainRedactor(PatternsToRegexps(BuiltInPatterns))
	quietLogs(b)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := r.RedactJSON(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPlainRedactTextMixed1MiB(b *testing.B) {
	text := buildMixedText(mixedBenchSize)
	r := newPlainRedactor(PatternsToRegexps(BuiltInPatterns))
	quietLogs(b)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = r.RedactText(text)
	}
}
