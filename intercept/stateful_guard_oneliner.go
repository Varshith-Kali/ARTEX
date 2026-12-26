package intercept

import (
	"regexp"
	"sort"
	"strings"
)

// mutatingOneLinerRe matches the language one-liners whose HTTP client is
// neither curl, wget nor HTTPie, and which therefore never reach the per-client
// method and body flags: PHP's curl extension, Ruby's Net::HTTP and Perl's
// HTTP::Request. A mutating request sent from one of them must take the per-host
// mutation lease like any other mutation; without this pattern the command was
// classified read-only and could run beside another intent's mutation of the
// same stateful host.
//
// The pattern stays on the forms that can only be a mutation:
//   - CURLOPT_POST, CURLOPT_PUT and CURLOPT_UPLOAD switch a method on, so they
//     count only with a true value: curl_setopt($c, CURLOPT_POST, false) leaves
//     the request a GET. CURLOPT_POSTFIELDS always sets a body, so it counts
//     whatever the value (a null is the only false case, and taking the lease
//     for it is the safe direction);
//   - CURLOPT_CUSTOMREQUEST is the generic method override, so it counts only
//     when it carries a mutating method (a php -r that sets GET stays a read);
//   - Net::HTTP::Post/Put/Patch/Delete are the mutating request classes;
//   - HTTP::Request->new(POST => …) and its PUT/PATCH/DELETE counterparts build
//     a mutating request, while the GET form does not.
var mutatingOneLinerRe = regexp.MustCompile(`(?i)(?:CURLOPT_POSTFIELDS\s*(?:,|=>)|CURLOPT_(?:POST|PUT|UPLOAD)\s*(?:,|=>)\s*(?:1|true)\b|CURLOPT_CUSTOMREQUEST\s*(?:,|=>)\s*["']?(?:POST|PUT|PATCH|DELETE)\b|Net::HTTP::(?:Post|Put|Patch|Delete)\b|HTTP::Request->new\s*\(\s*["']?(?:POST|PUT|PATCH|DELETE)\b)`)

// oneLinerNamesMutatingCall reports whether text names a mutating client call
// in code rather than printing the name as text. A one-liner that only echoes
// documentation is a read: php -r 'echo "CURLOPT_POSTFIELDS, the body flag"'
// names the option inside a printed string, while a real call passes it to
// curl_setopt. String quoting is not scanned, because a payload may carry an
// apostrophe in one literal and a real call after it, and Ruby's #{...}
// interpolation is code that sits inside double quotes.
func oneLinerNamesMutatingCall(text string) bool {
	locs := mutatingOneLinerRe.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return false
	}
	// One statement index serves every match: restarting the
	// statement-start search from offset 0 per match is quadratic on
	// repeated notes.
	idx := newStatementIndex(text)
	for _, loc := range locs {
		if oneLinerMatchIsPrinted(text, loc, idx) {
			continue
		}
		if oneLinerMatchIsCode(text, loc, idx) {
			return true
		}
	}
	return false
}

// oneLinerMatchIsPrinted reports whether the match sits inside a literal that a
// print-style keyword opened at the start of the statement, which is
// documentation text and not a call. The keyword must begin the statement: a
// URL or identifier that merely contains "echo" or "warn" is not a print, and
// PHP statements end on ';' or a brace, not on a newline. Ruby interpolation is
// the exception: a name inside #{...} is code, so an open interpolation makes
// the match a call again.
func oneLinerMatchIsPrinted(text string, loc []int, idx *statementIndex) bool {
	stmt := text[idx.startBefore(loc[0]):loc[0]]
	trimmed := strings.TrimLeft(stmt, " \t\r\n")
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "<?php") {
		trimmed = strings.TrimLeft(trimmed[5:], " \t\r\n")
		lower = strings.ToLower(trimmed)
	}
	keyword := ""
	for _, cand := range []string{"printf", "print", "echo", "puts", "say", "warn"} {
		if strings.HasPrefix(lower, cand) {
			keyword = cand
			break
		}
	}
	if keyword == "" {
		return false
	}
	// A whole word: "printer" and "echoes" are identifiers, not the keyword.
	if rest := lower[len(keyword):]; rest != "" && isIdentifierByte(rest[0]) {
		return false
	}
	rest := blankRegexLiterals(trimmed[len(keyword):])
	quoted := false
	for _, q := range []string{"\"", "'", "`"} {
		if strings.Count(rest, q)%2 == 1 {
			quoted = true
			break
		}
	}
	if !quoted || !endsInsideLiteral(rest) {
		return false
	}
	return strings.Count(rest, "#{") <= strings.Count(rest, "}")
}

// statementIndex indexes the statement starts of one text, built in a
// single scan and reused across every match in that text: restarting the
// search from offset 0 for each match is quadratic on repeated notes.
// A ';' or brace ends a statement only outside a string
// literal: print("example; requests.request('POST', url)") is one printed
// statement, and splitting at the semicolon inside the literal loses the
// leading print and reads the documentation as a call. A newline ends a
// statement only outside any open parenthesis or bracket, so a print call
// split across lines keeps its keyword while a print on its own line after
// an import is still found. A newline before an opening parenthesis ends
// nothing either: PHP allows curl_setopt on one line and its argument
// list on the next, and splitting there loses the function name the
// option belongs to. Braces do not hold a statement open across lines: a
// Ruby block puts its body on the next line. A hash comment outside a
// literal runs to the end of the line, so an apostrophe in it, as in a
// trailing "# don't", opens no literal and cannot swallow the statement
// that follows. A regex literal is skipped whole for the same reason:
// a hash, quote or semicolon inside /.../ is regex text, so
// puts(/ #;"/.source) ends at its own semicolon and the mutating call
// after it is its own statement, not printed text. The pair // is one
// operator (Python floor division, the Perl defined-or), never a regex
// opener at its second slash: print(4 // 2); note = "/"; urlopen(...)
// keeps its statement breaks, so the call is not read as printed text.
type statementIndex struct {
	text   string
	starts []int
	built  bool
}

func newStatementIndex(text string) *statementIndex {
	return &statementIndex{text: text}
}

// startBefore returns the offset where the statement containing the
// match at end begins: the last indexed start at or before end.
func (idx *statementIndex) startBefore(end int) int {
	if !idx.built {
		idx.build()
	}
	i := sort.Search(len(idx.starts), func(i int) bool { return idx.starts[i] > end }) - 1
	if i < 0 {
		return 0
	}
	return idx.starts[i]
}

func (idx *statementIndex) build() {
	idx.built = true
	text := idx.text
	end := len(text)
	idx.starts = []int{0}
	record := func(start int) {
		if start > idx.starts[len(idx.starts)-1] {
			idx.starts = append(idx.starts, start)
		}
	}
	depth := 0
	var open byte
	cache := newRegexScanCache()
	for i := 0; i < end; i++ {
		b := text[i]
		switch {
		case open != 0 && b == '\\':
			i++
		case open != 0 && b == open:
			open = 0
		case open != 0:
			// Literal text: punctuation here ends nothing.
		case b == '"' || b == '\'' || b == '`':
			open = b
		case b == '/':
			if i+1 < end && text[i+1] == '/' {
				// One operator token: consume both slashes so
				// the second cannot open a regex.
				i++
			} else if regexEnd, ok := regexLiteralEnd(text, i, end, cache); ok {
				i = regexEnd
			}
		case b == '#' && hashStartsComment(text, i):
			for i < end && text[i] != '\n' {
				i++
			}
			i--
		case b == '\\':
			i++
		case b == '(' || b == '[':
			depth++
		case b == ')' || b == ']':
			if depth > 0 {
				depth--
			}
		case b == ';' || b == '{' || b == '}':
			record(i + 1)
		case b == '\n' && depth == 0:
			// Skip the whole whitespace run once: looking ahead
			// from every newline rescans the remaining blank
			// lines each time, which is quadratic in the run.
			// The statement still continues when the next token
			// is the parenthesis of the call named above.
			j := i + 1
			lastNewline := i
			for j < end {
				switch text[j] {
				case '\n':
					lastNewline = j
				case ' ', '\t', '\r':
				default:
					goto runDone
				}
				j++
			}
		runDone:
			if j >= end || text[j] != '(' {
				record(lastNewline + 1)
			}
			i = j - 1
		}
	}
}

// regexLiteralEnd reports whether the slash at text[i] opens a regex
// literal and, if so, returns the offset of its closing slash. A slash
// after a value (an identifier, number, closing bracket or quote) is
// division, as in puts a / b; a slash where a value is expected, after
// an operator, an opening bracket or a keyword such as puts, opens a
// regex. The scan honours backslash escapes and character classes, so
// a class holding quotes or a slash is one literal, and it stops at a
// newline: an unclosed slash on the line is division or a path, not a
// regex that swallows the statements after it. The byte after the
// closing slash and any modifiers must be one a regex can be followed
// by, which keeps a path such as /etc/passwd from reading as a regex.
func regexLiteralEnd(text string, i, end int, cache *regexScanCache) (int, bool) {
	if i+1 >= end || text[i+1] == '/' || text[i+1] == '=' {
		return 0, false
	}
	if i > 0 && text[i-1] == '/' {
		// The second slash of // belongs to that operator, as in
		// Python floor division. Callers consume the pair whole;
		// this guards a scan that starts between the two slashes.
		return 0, false
	}
	if !regexCanStartAt(text, i) {
		return 0, false
	}
	j := cache.closingSlash(text, i+1, end)
	if j < 0 {
		return 0, false
	}
	k := j + 1
	for k < end && strings.IndexByte("imxounse", text[k]) >= 0 {
		k++
	}
	if k < end && isIdentifierByte(text[k]) {
		return 0, false
	}
	return j, true
}

// regexScanCache memoises regex lookahead outcomes so failed detection
// stays linear: a Perl quote literal full of slash-bracket pairs makes
// every slash start a lookahead whose character class never closes, and
// rescanning the suffix after each failure is quadratic. The lookahead
// is a small state machine over the bytes after the opening slash
// (inside a character class or not, with the class-open spellings [,
// [^ and a bracket right after another bracket keeping a following ]
// literal), so the closing slash, or the failure, reached from any
// offset in any state is recorded once and reused by every later
// lookahead that walks into the same offset and state. Each offset is
// walked at most once per state, so total lookahead work is linear in
// the text however many slashes fail.
type regexScanCache struct {
	closing map[int]int
}

const (
	regexStateNormal = iota
	regexStateInClass
	regexStateAfterBracket
	regexStateAfterCaret
	regexStateCount
)

func newRegexScanCache() *regexScanCache {
	return &regexScanCache{closing: make(map[int]int)}
}

// closingSlash returns the offset of the slash that closes a regex
// whose body starts at pos, or -1 when the line ends first.
func (c *regexScanCache) closingSlash(text string, pos, end int) int {
	var path []int
	state := regexStateNormal
	result := -1
	for j := pos; ; {
		if j >= end {
			result = -1
			break
		}
		key := j*regexStateCount + state
		if known, ok := c.closing[key]; ok {
			result = known
			break
		}
		path = append(path, key)
		b := text[j]
		if b == '\n' {
			result = -1
			break
		}
		if state == regexStateNormal && b == '/' {
			result = j
			break
		}
		j, state = regexScanStep(text, j, state)
	}
	for _, key := range path {
		c.closing[key] = result
	}
	return result
}

// regexScanStep advances the lookahead past text[j] and returns the
// next offset and state. A backslash escapes the next byte in every
// state, and a ] right after [ or [^ is class text, not the close.
func regexScanStep(text string, j, state int) (int, int) {
	b := text[j]
	if b == '\\' {
		if state == regexStateAfterBracket || state == regexStateAfterCaret {
			// The escaped byte is the first class member, so a
			// later ] closes the class.
			state = regexStateInClass
		}
		return j + 2, state
	}
	switch state {
	case regexStateNormal:
		if b == '[' {
			return j + 1, regexStateAfterBracket
		}
	case regexStateInClass:
		switch b {
		case ']':
			return j + 1, regexStateNormal
		case '[':
			return j + 1, regexStateAfterBracket
		}
	case regexStateAfterBracket:
		switch b {
		case '^':
			return j + 1, regexStateAfterCaret
		case '[':
			// A ] right after this bracket is still literal.
			return j + 1, regexStateAfterBracket
		default:
			return j + 1, regexStateInClass
		}
	case regexStateAfterCaret:
		switch b {
		case '[':
			return j + 1, regexStateAfterBracket
		default:
			return j + 1, regexStateInClass
		}
	}
	return j + 1, state
}

// regexCanStartAt reports whether a value is expected at text[i], so a
// slash there opens a regex rather than dividing the value before it.
func regexCanStartAt(text string, i int) bool {
	j := i - 1
	for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r') {
		j--
	}
	if j < 0 {
		return true
	}
	if isIdentifierByte(text[j]) {
		start := j
		for start > 0 && isIdentifierByte(text[start-1]) {
			start--
		}
		switch text[start : j+1] {
		case "puts", "print", "printf", "warn", "say", "return", "if", "unless",
			"while", "until", "when", "case", "and", "or", "not", "match",
			"sub", "gsub", "scan":
			return true
		}
		return false
	}
	switch text[j] {
	case ')', ']', '}', '"', '\'', '`', '$', '.':
		return false
	}
	return true
}

// blankRegexLiterals replaces each regex literal in s with spaces, so
// the hash and quotes inside one are not read as a comment or a string
// by the printed-literal check. Quoted strings are copied whole: a
// slash inside one is text, not a regex opener.
func blankRegexLiterals(s string) string {
	if !strings.Contains(s, "/") {
		return s
	}
	out := []byte(s)
	var open byte
	cache := newRegexScanCache()
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case open != 0 && b == '\\':
			i++
		case open != 0 && b == open:
			open = 0
		case open != 0:
		case b == '"' || b == '\'' || b == '`':
			open = b
		case b == '/' && i+1 < len(s) && s[i+1] == '/':
			// The // operator, consumed whole so its second
			// slash cannot open a regex here either.
			i++
		case b == '/':
			if regexEnd, ok := regexLiteralEnd(s, i, len(s), cache); ok {
				for k := i; k <= regexEnd; k++ {
					out[k] = ' '
				}
				i = regexEnd
			}
		}
	}
	return string(out)
}

// hashStartsComment reports whether the hash at text[i] starts a comment
// rather than sitting inside a word. Python, Ruby, Perl and PHP all run
// a hash comment to the end of the line, but a hash inside a word is
// text: a URL fragment (https://host/api#frag), a shell word (foo#bar)
// and the shell and Perl expansions $# and ${#name} are not comments. A
// hash after whitespace or statement punctuation, or one followed by
// whitespace, is a comment in every one of those languages.
func hashStartsComment(text string, i int) bool {
	if i > 0 && text[i-1] == '$' {
		return false
	}
	if i > 1 && text[i-1] == '{' && text[i-2] == '$' {
		return false
	}
	if i+1 >= len(text) || text[i+1] == ' ' || text[i+1] == '\t' || text[i+1] == '\n' || text[i+1] == '\r' {
		return true
	}
	if i == 0 {
		return true
	}
	switch text[i-1] {
	case ' ', '\t', '\r', '\n', ';', '(', ')', '[', ']', '{', '}', ',', ':', '=':
		return true
	}
	return false
}

// endsInsideLiteral reports whether a string literal is still open at the end of
// s. A backslash inside a literal escapes the next byte, and a quote of another
// kind is text there, so "a\"b" and 'a"b' are both closed. It does not know
// regexes, heredocs or q(...), whose quotes can leave it open by mistake. The
// caller therefore also counts the quotes, and takes the lease when either check
// finds the literal closed.
func endsInsideLiteral(s string) bool {
	var open byte
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case open == 0 && (b == '"' || b == '\'' || b == '`'):
			open = b
		case open != 0 && b == '\\':
			i++
		case b == open:
			open = 0
		}
	}
	return open != 0
}

// isIdentifierByte reports whether b can be part of an identifier, so a keyword
// followed by one is a longer name rather than the keyword.
func isIdentifierByte(b byte) bool {
	return b == '_' || b == '$' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// oneLinerMatchIsCode reports whether one match of mutatingOneLinerRe is the
// call shape and not a name in a sentence.
func oneLinerMatchIsCode(text string, loc []int, idx *statementIndex) bool {
	match := strings.ToLower(text[loc[0]:loc[1]])
	switch {
	case strings.HasPrefix(match, "curlopt_"):
		// A curl option is code when the statement hands it to curl_setopt.
		stmt := text[idx.startBefore(loc[0]):loc[0]]
		return strings.Contains(strings.ToLower(stmt), "curl_setopt")
	case strings.HasPrefix(match, "net::http::"):
		// Net::HTTP::Post is a request class when a method is called on it;
		// a sentence or a puts line names it without one.
		rest := strings.TrimLeft(text[loc[1]:], " \t\r\n")
		return strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, "::")
	default:
		// HTTP::Request->new(POST => ...) already carries the call shape.
		return true
	}
}
