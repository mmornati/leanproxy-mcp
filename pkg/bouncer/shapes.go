package bouncer

import (
	"bytes"
	"strings"
)

// Value-shape checks.
//
// A key name alone ("password", "token", "key", "auth") is too broad a
// signal in ordinary tool traffic: source code assigns variables to these
// names, documentation shows placeholders, prose talks about them. The
// generic rules (credential-assignment in free text, the conditional JSON
// keys) therefore redact a value only when it also looks like a credential.
// The checks below are deliberately conservative: a value they reject is
// left alone, which is the safe side for the payload and the unsafe side
// for a dictionary-word password. docs/security.md lists the trade-offs.

// valueTier is how strict the shape check is.
type valueTier int

const (
	tierNone valueTier = iota
	// tierPassword: the key says "password". Short values are accepted,
	// anything with a digit or a symbol is.
	tierPassword
	// tierToken: the key says "token", "secret", "api key", "auth": machine
	// generated values, at least 8 characters.
	tierToken
	// tierKey: a JSON key literally named "key". Only long, random-looking
	// values are credentials; map keys, issue keys and object paths are not.
	tierKey
)

const (
	passwordMinLen = 4
	tokenMinLen    = 8
	// mixedSecretMinLen is the length from which a value without a digit
	// counts as a secret when its letters are evenly mixed-case (base64).
	mixedSecretMinLen = 16
	// lowerSecretMinLen is the same for a value made only of lowercase
	// letters; longer than nearly every English word.
	lowerSecretMinLen = 20
	strictKeyMinLen   = 20
	strictKeyEntropy  = 3.5
)

// placeholderWords mark a value as documentation, not a credential, when
// they start it or follow a separator (your-token-here, MY_EXAMPLE_KEY).
var placeholderWords = []string{
	"your", "example", "placeholder", "redacted", "changeme", "change",
	"xxxx", "dummy", "sample", "insert", "replace", "todo",
}

// placeholderMarks mark a value as a placeholder wherever they occur: an
// elision and the opening of a template expression.
var placeholderMarks = []string{"...", "${", "{{"}

// yamlTags are the YAML tags that stand for a value resolved elsewhere
// (CloudFormation intrinsics, Ansible vault, Home Assistant secrets).
var yamlTags = []string{
	"!Ref", "!Sub", "!GetAtt", "!ImportValue", "!FindInMap", "!Join",
	"!Select", "!vault", "!secret", "!env", "!env_var", "!ENV", "!include",
}

// isPlaceholderValue reports whether v is a template variable, a masked
// value or a documentation placeholder: <token>, $TOKEN, ${VAR}, {{ x }},
// {name}, %s, %(name)s, [hidden], ****, xxx, your-token-here, !Ref.
//
// The leading-character forms are deliberately narrow. A password may
// well start with "$", "!", "#", "%", "[" or "{": only the conventional
// spellings of a reference count ($UPPER_SNAKE, ${...}, $1, $(command),
// <words>, a known YAML tag, ...) and anything else is a value.
func isPlaceholderValue(v []byte) bool {
	if len(v) == 0 {
		return true
	}
	same := true
	for _, c := range v[1:] {
		if c != v[0] {
			same = false
			break
		}
	}
	if same {
		return true
	}
	if bytes.Equal(v, redactedMarker) {
		return true
	}
	switch v[0] {
	case '$':
		if isVariableReference(v) {
			return true
		}
	case '<':
		if isAnglePlaceholder(v) {
			return true
		}
	case '{':
		// {name}, {0}: a format field.
		if n := len(v); n >= 3 && v[n-1] == '}' && isPlainWords(v[1:n-1]) {
			return true
		}
	case '%':
		if isPercentPlaceholder(v) {
			return true
		}
	case '[':
		// [hidden], [REDACTED], [not set]
		if n := len(v); n >= 3 && v[n-1] == ']' && isPlainWords(v[1:n-1]) {
			return true
		}
	case '*':
		// ****abcd: a masked value showing its last characters.
		if bytes.HasPrefix(v, []byte("***")) {
			return true
		}
	case '!':
		for _, tag := range yamlTags {
			if string(v) == tag {
				return true
			}
		}
	}
	for _, m := range placeholderMarks {
		if bytes.Contains(v, []byte(m)) {
			return true
		}
	}
	if containsAnglePlaceholder(v) {
		return true
	}
	for _, w := range placeholderWords {
		if containsWordFold(v, w) {
			return true
		}
	}
	return false
}

// isPlainWords reports whether v is one or more words of letters and
// digits separated by single spaces, "_", "-" or ".", starting with a
// letter or digit: the inside of <your token>, [hidden] or {name}.
func isPlainWords(v []byte) bool {
	if len(v) == 0 || len(v) > 48 || !isASCIIAlnum(v[0]) || !isASCIIAlnum(v[len(v)-1]) {
		return false
	}
	sep := false
	for _, c := range v {
		switch {
		case isASCIIAlnum(c):
			sep = false
		case c == ' ' || c == '_' || c == '-' || c == '.':
			if sep {
				return false
			}
			sep = true
		default:
			return false
		}
	}
	return true
}

// isAnglePlaceholder reports whether v is exactly <words>.
func isAnglePlaceholder(v []byte) bool {
	n := len(v)
	return n >= 3 && v[0] == '<' && v[n-1] == '>' && isPlainWords(v[1:n-1]) && isASCIILetter(v[1])
}

// containsAnglePlaceholder reports whether v holds a <words> placeholder
// at its start or after a separator (Bearer-<token>, https://<host>/...).
// "pa<ss>w0rd" is a password, not a placeholder.
func containsAnglePlaceholder(v []byte) bool {
	for i := 0; i < len(v); i++ {
		if v[i] != '<' || (i > 0 && isASCIIAlnum(v[i-1])) {
			continue
		}
		j := bytes.IndexByte(v[i:], '>')
		if j < 0 {
			return false
		}
		if isAnglePlaceholder(v[i : i+j+1]) {
			return true
		}
	}
	return false
}

// isPercentPlaceholder reports whether v is a printf verb (%s, %v, %d,
// %q), a Python named field (%(name)s) or a Windows variable (%NAME%).
func isPercentPlaceholder(v []byte) bool {
	n := len(v)
	switch {
	case n == 2:
		return v[1] == 's' || v[1] == 'v' || v[1] == 'd' || v[1] == 'q'
	case n >= 5 && v[1] == '(' && v[n-2] == ')' && isASCIILetter(v[n-1]):
		return isPlainWords(v[2 : n-2])
	case n >= 3 && v[n-1] == '%':
		return isUpperSnake(v[1 : n-1])
	}
	return false
}

// isUpperSnake reports whether v is an UPPER_SNAKE_CASE name.
func isUpperSnake(v []byte) bool {
	if len(v) == 0 || (v[0] >= '0' && v[0] <= '9') {
		return false
	}
	for _, c := range v {
		if c != '_' && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// containsWordFold reports whether s contains the lowercase ASCII word w,
// ignoring ASCII case, at its start or right after a non-alphanumeric
// byte. Requiring the boundary keeps a random token that happens to spell
// "todo" from being taken for a placeholder.
func containsWordFold(s []byte, w string) bool {
	for i := 0; i+len(w) <= len(s); i++ {
		if i > 0 && isASCIIAlnum(s[i-1]) {
			continue
		}
		if keywordAt(s[i:i+len(w)], w, true) {
			return true
		}
	}
	return false
}

func isASCIIAlnum(c byte) bool {
	return (c >= '0' && c <= '9') || isASCIILetter(c)
}

// shape counts the character classes of a value.
type shape struct {
	digits, lower, upper int
	// symbols are ASCII punctuation other than the identifier and path
	// separators "_", "-", ".", "/" and ":".
	symbols int
	// seps counts "_", "-", ".", "/" and ":".
	seps  int
	space bool
	other int // non-ASCII and control bytes
}

func shapeOf(v []byte) (sh shape) {
	for _, c := range v {
		switch {
		case c >= '0' && c <= '9':
			sh.digits++
		case c >= 'a' && c <= 'z':
			sh.lower++
		case c >= 'A' && c <= 'Z':
			sh.upper++
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			sh.space = true
		case c == '_' || c == '-' || c == '.' || c == '/' || c == ':':
			sh.seps++
		case c > ' ' && c < 0x7f:
			sh.symbols++
		default:
			sh.other++
		}
	}
	return sh
}

// caseMixed reports whether the letters of a value are split between upper
// and lower case the way a random base64 string is (at least a quarter of
// each), unlike a camelCase identifier.
func (sh shape) caseMixed() bool {
	letters := sh.lower + sh.upper
	return letters > 0 && sh.upper*4 >= letters && sh.lower*4 >= letters
}

// isIdentifierLike reports whether every "_", "-" or "." separated segment
// of v is a word optionally followed by up to three digits: oauth2_token,
// db-secret-v2, sha256, kerberos5, v1.2.3. Machine-generated tokens mix
// digits and letters and do not have this shape.
func isIdentifierLike(v []byte) bool {
	digits := 0
	inDigits := false
	for _, c := range v {
		switch {
		case c == '_' || c == '-' || c == '.':
			digits, inDigits = 0, false
		case c >= '0' && c <= '9':
			inDigits = true
			digits++
			if digits > 3 {
				return false
			}
		case (c|0x20) >= 'a' && (c|0x20) <= 'z':
			if inDigits {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isDottedPath reports whether v is an attribute path such as
// cfg.db.password or process.env.API_KEY.
func isDottedPath(v []byte) bool {
	dots := 0
	start := true
	for _, c := range v {
		switch {
		case c == '.':
			if start {
				return false
			}
			dots++
			start = true
		case (c|0x20) >= 'a' && (c|0x20) <= 'z', c == '_':
			start = false
		case c >= '0' && c <= '9':
			if start {
				return false
			}
		default:
			return false
		}
	}
	return dots > 0 && !start
}

// looksLikeSecret reports whether v has the shape of a credential for a key
// of the given tier.
func looksLikeSecret(v []byte, tier valueTier) bool {
	switch tier {
	case tierPassword:
		if len(v) < passwordMinLen {
			return false
		}
	case tierToken:
		if len(v) < tokenMinLen {
			return false
		}
	case tierKey:
		return looksLikeRandomKey(v)
	default:
		return false
	}
	if isPlaceholderValue(v) {
		return false
	}
	sh := shapeOf(v)
	if sh.space || sh.other > 0 {
		return false
	}
	letters := sh.lower + sh.upper
	if tier == tierPassword {
		if sh.digits > 0 || sh.symbols > 0 {
			return true
		}
	} else if sh.digits > 0 && letters > 0 && !isIdentifierLike(v) {
		return true
	}
	// No digit: a base64-like mix of cases (with or without "+" and "="),
	// or a long all-lowercase run.
	if sh.seps > 0 {
		return false
	}
	if len(v) >= mixedSecretMinLen && sh.caseMixed() {
		return true
	}
	return len(v) >= lowerSecretMinLen && sh.lower == len(v)
}

// looksLikeRandomKey is the strict check for a JSON key named "key": a run
// of 20 or more characters from the base64 / base64url alphabet with
// digits, upper and lower case letters and enough entropy. "PROJ-1234",
// "users/42/avatar", "errors.http404" and hex digests all fail it.
func looksLikeRandomKey(v []byte) bool {
	if len(v) < strictKeyMinLen {
		return false
	}
	for _, c := range v {
		if !isEntropyChar(c) {
			return false
		}
	}
	sh := shapeOf(v)
	if sh.digits < 2 || sh.lower == 0 || sh.upper == 0 || !sh.caseMixed() {
		return false
	}
	return !isPlaceholderValue(v) && shannonEntropy(v) >= strictKeyEntropy
}

// tokenKeyDenylist lists what may precede "token" in a key name without
// making it a credential: pagination cursors and LLM token counts.
var tokenKeyDenylist = []string{
	"page", "next", "continuation", "continue", "cursor", "sync", "resume",
	"skip", "pagination", "max", "min", "num", "total", "count", "input",
	"output", "prompt", "completion", "cancellation",
}

// assignmentKeyTier classifies the name on the left of a free-text
// assignment matched by the credential-assignment pattern.
func assignmentKeyTier(key []byte) valueTier {
	var buf [64]byte
	norm := buf[:0]
	for _, c := range key {
		switch {
		case c == '-' || c == '_' || c == '.':
		case c >= 'A' && c <= 'Z':
			norm = append(norm, c+('a'-'A'))
		default:
			norm = append(norm, c)
		}
	}
	for _, suf := range []string{"password", "passwd", "passphrase", "pwd", "pass"} {
		if bytes.HasSuffix(norm, []byte(suf)) {
			return tierPassword
		}
	}
	if bytes.HasSuffix(norm, []byte("token")) {
		head := norm[:len(norm)-len("token")]
		for _, deny := range tokenKeyDenylist {
			if bytes.HasSuffix(head, []byte(deny)) {
				return tierNone
			}
		}
	}
	return tierToken
}

// isPathLike reports whether v starts like a file system path.
func isPathLike(v []byte) bool {
	if len(v) == 0 {
		return false
	}
	switch v[0] {
	case '/', '~', '.', '\\':
		return true
	}
	return len(v) > 2 && v[1] == ':' && (v[2] == '\\' || v[2] == '/')
}

// trailingPunct is the punctuation that ends a sentence or closes a call
// or a collection right after a bare value: it is not part of the value.
const trailingPunct = ",.)}]:"

// trimTrailing removes trailing bytes of v that are in set.
func trimTrailing(v []byte, set string) []byte {
	for len(v) > 0 && strings.IndexByte(set, v[len(v)-1]) >= 0 {
		v = v[:len(v)-1]
	}
	return v
}

// refineAssignment validates a credential-assignment match: groups are the
// key (1) and the value, double-quoted (2), single-quoted (3) or bare (4).
func refineAssignment(text []byte, loc []int, atEnd bool) (int, int, bool) {
	key := text[loc[2]:loc[3]]
	tier := assignmentKeyTier(key)
	if tier == tierNone {
		return 0, 0, false
	}
	var v []byte
	var vs int
	switch {
	case loc[4] >= 0:
		vs, v = loc[4], trimTrailing(text[loc[4]:loc[5]], `\`)
	case loc[6] >= 0:
		vs, v = loc[6], trimTrailing(text[loc[6]:loc[7]], `\`)
	default:
		vs, v = loc[8], text[loc[8]:loc[9]]
		if !atEnd {
			v = trimTrailing(v, trailingPunct)
		}
		// A call, an index or a template on the right-hand side is code,
		// and so is an attribute path.
		if isCodeExpression(v) || isDottedPath(v) {
			return 0, 0, false
		}
		// PWD=/home/alice2 is the shell's working directory.
		if isPathLike(v) && bytes.HasSuffix(bytes.ToLower(key), []byte("pwd")) {
			return 0, 0, false
		}
	}
	if !looksLikeSecret(v, tier) {
		return 0, 0, false
	}
	return vs, vs + len(v), true
}

// refineTokenGroup1 accepts a match whose first group is token-shaped.
func refineTokenGroup1(text []byte, loc []int, atEnd bool) (int, int, bool) {
	return refineTokenGroup(text, loc, 1, atEnd)
}

// refineTokenGroup2 accepts a match whose second group is token-shaped.
func refineTokenGroup2(text []byte, loc []int, atEnd bool) (int, int, bool) {
	return refineTokenGroup(text, loc, 2, atEnd)
}

func refineTokenGroup(text []byte, loc []int, g int, atEnd bool) (int, int, bool) {
	if loc[2*g] < 0 {
		return 0, 0, false
	}
	v := text[loc[2*g]:loc[2*g+1]]
	if !atEnd {
		v = trimTrailing(v, trailingPunct)
	}
	if !looksLikeSecret(v, tierToken) {
		return 0, 0, false
	}
	return loc[2*g], loc[2*g] + len(v), true
}

// refineCookie accepts a Cookie / Set-Cookie header (group 1 is the list of
// name=value pairs) when at least one cookie value is token-shaped, and
// redacts the whole list.
func refineCookie(text []byte, loc []int, _ bool) (int, int, bool) {
	if loc[2] < 0 {
		return 0, 0, false
	}
	pairs := text[loc[2]:loc[3]]
	for len(pairs) > 0 {
		pair := pairs
		if i := bytes.IndexByte(pairs, ';'); i >= 0 {
			pair, pairs = pairs[:i], pairs[i+1:]
		} else {
			pairs = nil
		}
		if i := bytes.IndexByte(pair, '='); i >= 0 && looksLikeSecret(pair[i+1:], tierToken) {
			return loc[2], loc[3], true
		}
	}
	return 0, 0, false
}

// refineSlashPassword accepts a DSN password containing "/" (group 1)
// unless it is really a port followed by a path, as in
// redis://cache:6379/0?client=a@b.
func refineSlashPassword(text []byte, loc []int, _ bool) (int, int, bool) {
	if loc[2] < 0 {
		return 0, 0, false
	}
	v := text[loc[2]:loc[3]]
	n := 0
	for n < len(v) && v[n] >= '0' && v[n] <= '9' {
		n++
	}
	if n > 0 && n <= 5 && n < len(v) && (v[n] == '/' || v[n] == ',') {
		return 0, 0, false
	}
	return loc[2], loc[3], true
}

// refineHasDigit accepts a match that contains a digit. Upper-cased token
// prefixes are also the start of environment variable names
// (GITHUB_PAT_FOR_RELEASE, NPM_CONFIG_...), which have none.
func refineHasDigit(text []byte, loc []int, _ bool) (int, int, bool) {
	for _, c := range text[loc[0]:loc[1]] {
		if c >= '0' && c <= '9' {
			return loc[0], loc[1], true
		}
	}
	return 0, 0, false
}

// conditionalKeyTier classifies a normalized JSON key whose value is a
// credential only when it looks like one: "pass", "auth", "credentials"
// and "key" are far more often a test result, an auth mode, a fetch option
// or a map key than a secret.
func conditionalKeyTier(norm []byte) valueTier {
	switch string(norm) {
	case "pass":
		return tierPassword
	case "auth", "credentials", "credential":
		return tierToken
	case "key":
		return tierKey
	}
	return tierNone
}

// conditionalValueIsSecret applies the tier's shape check to the decoded
// value of a conditional key. For "auth"-like keys a leading scheme word
// ("Basic dXNlcjpwYXNz", "Bearer abc...") is allowed.
func conditionalValueIsSecret(v []byte, tier valueTier) bool {
	if tier == tierToken {
		if i := bytes.IndexByte(v, ' '); i > 0 && i < len(v)-1 {
			scheme := shapeOf(v[:i])
			if scheme.lower+scheme.upper == i {
				v = v[i+1:]
			}
		}
	}
	return looksLikeSecret(v, tier)
}

// refineEnvFileValue accepts an env-file-secret match (group 1 is the
// value) unless the value is nothing but a reference to another variable
// or a command substitution: "export API_TOKEN=$TOKEN", "X_SECRET=${Y}",
// "DB_PASSWORD=$(pass show db)", "API_KEY=<your-key>". A value that merely
// starts with "$" ("$ecr3t!") is still a secret.
func refineEnvFileValue(text []byte, loc []int, _ bool) (int, int, bool) {
	if len(loc) < 4 || loc[2] < 0 {
		return 0, 0, false
	}
	v := text[loc[2]:loc[3]]
	if isVariableReference(v) {
		return 0, 0, false
	}
	return loc[2], loc[3], true
}

// isVariableReference reports whether v is, in full, a conventional
// reference to something defined elsewhere:
//
//	$UPPER_SNAKE   a shell or CI variable
//	$1 ... $9      a positional parameter
//	${...}         braces around a name, with or without a default or
//	               modifier: ${VAR}, ${VAR:-x}, ${{ secrets.X }}
//	$(command      a command substitution; the patterns stop at the first
//	               space, so only the command word is seen: it must look
//	               like one ("$(cat", "$(pass", "$(</run/secrets/db)")
//	<words>        a documentation placeholder
//
// Anything else that starts with "$" or "<" is a value: "$ecret",
// "$ummer2024", "$tr0ng!", "<3secret" are passwords, not references.
func isVariableReference(v []byte) bool {
	n := len(v)
	if n < 2 {
		return false
	}
	if v[0] == '<' {
		return isAnglePlaceholder(v)
	}
	if v[0] != '$' {
		return false
	}
	switch c := v[1]; {
	case c == '{':
		// The name must start right after the brace(s).
		i := 2
		for i < n && (v[i] == '{' || v[i] == ' ') {
			i++
		}
		return v[n-1] == '}' && i < n-1 && (v[i] == '_' || isASCIILetter(v[i]))
	case c == '(':
		return isCommandWord(v[2:])
	case c >= '1' && c <= '9':
		return n == 2
	}
	return isUpperSnake(v[1:])
}

// isCommandWord reports whether v, what follows "$(" up to the first
// space, looks like the start of a command: a lower-case program name or a
// path ("cat", "pass", "/usr/bin/vault", "<file"), optionally closed.
func isCommandWord(v []byte) bool {
	v = bytes.TrimSuffix(v, []byte(")"))
	if len(v) < 2 || len(v) > 64 {
		return false
	}
	if v[0] == '<' {
		v = v[1:]
	}
	if len(v) == 0 || !((v[0] >= 'a' && v[0] <= 'z') || v[0] == '/' || v[0] == '.' || v[0] == '~') {
		return false
	}
	for _, c := range v {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '/' || c == '.' || c == '_' || c == '-' || c == '~') {
			return false
		}
	}
	// A program name has no digits in the middle of letters the way a
	// password does ("$(pa55w0rd"): allow them only after a separator or
	// at the end ("python3", "/run/secrets/db1").
	for i := 0; i+1 < len(v); i++ {
		if v[i] >= '0' && v[i] <= '9' && v[i+1] >= 'a' && v[i+1] <= 'z' {
			return false
		}
	}
	return true
}

// isCodeExpression reports whether a bare right-hand side is a call or an
// index expression: it starts like an identifier and has a "(" or "["
// right after a name, as in getenv("X"), os.environ["X"],
// z.string().min(8) or Optional[str]. A value that only contains a
// bracket ("$(pa55", "[Admin]123", "{s3cret}!") is not code.
func isCodeExpression(v []byte) bool {
	if len(v) == 0 || !(v[0] == '_' || isASCIILetter(v[0])) {
		return false
	}
	for i := 1; i < len(v); i++ {
		if (v[i] == '(' || v[i] == '[' || v[i] == '{') && (isWordByte(v[i-1]) || v[i-1] == ')' || v[i-1] == ']') {
			return true
		}
	}
	return false
}

// openQuoteAtCut is cutAmbiguous for credential-assignment. The pattern
// prefers a quoted value ("...", '...') over a bare one. On a truncated
// slice whose closing quote lies beyond the cut, the quoted alternative
// cannot finish and the bare one matches instead, stopping at the first
// ";", "&" or space: the match is shorter than the one the whole line
// gives. That is the case when the bare group matched right after an
// opening quote that has no closing quote, and no line end, before the
// cut.
func openQuoteAtCut(short []byte, loc []int) bool {
	const bare = 4 * 2
	if len(loc) <= bare+1 || loc[bare] <= 0 {
		return false
	}
	q := short[loc[bare]-1]
	if q != '"' && q != '\'' {
		return false
	}
	for _, c := range short[loc[bare]:] {
		if c == q || c == '\n' || c == '\r' {
			return false
		}
	}
	return true
}
