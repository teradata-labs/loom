// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package observability

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"unicode"
)

// RedactedValue replaces a credential value removed before export.
const RedactedValue = "[REDACTED]"

// RedactText removes recognized credentials and PII from s. If redaction is
// still changing the text on the eighth pass, it replaces the whole input.
func RedactText(s string) string {
	return redactUntilStable(s, func(text string) string {
		return redactPIIString(redactCredentialStringOnce(text))
	})
}

func redactUntilStable(s string, pass func(string) string) string {
	for i := 0; i < 8; i++ {
		next := pass(s)
		if next == s {
			return s
		}
		s = next
	}
	return RedactedValue
}

// Credential redaction of attribute values. Dropping attributes whose own key
// names a credential (isCredentialKey) is not enough: tool arguments, tool
// results and the tool calls an LLM makes are exported as JSON or text inside
// one attribute (input.value, output.value), so a credential can sit at any
// depth of a value whose key says nothing. Values are cleaned in two layers:
//
//  1. Structure: a value that is a JSON document is decoded, every field whose
//     key names a credential is replaced at any depth, and every string leaf is
//     cleaned recursively (a leaf may itself hold JSON or text).
//  2. Patterns: the remaining text is searched for quoted key/value pairs with a
//     credential key (including JSON escaped inside a string, and truncated JSON
//     that does not decode), credential header lines, name=value assignments, credentials named in
//     prose, Bearer/Basic
//     credentials, well-known key formats, JWTs and credential URL parameters.
//
// The patterns favour leaking nothing over keeping text: the description of a
// tool parameter named api_key, for example, is redacted too.

// credentialValueKeys are field names whose value is a credential, after
// normalisation (lower case, '-' and '.' become '_').
var credentialValueKeys = map[string]bool{ //nolint:gochecknoglobals
	"password": true, "passwd": true, "pwd": true, "secret": true, "token": true,
	"api_key": true, "apikey": true, "x_api_key": true, "access_token": true, "refresh_token": true,
	"id_token": true, "auth_token": true, "session_token": true, "bearer": true,
	"authorization": true, "proxy_authorization": true, "cookie": true, "set_cookie": true,
	"client_secret": true, "private_key": true, "ssh_key": true, "aws_secret_access_key": true,
	"aws_session_token": true, "auth": true, "credential": true, "credentials": true,
	"x_auth_token": true, "x_amz_security_token": true,
}

// tokenCredentialQualifiers are key segments that make a token key a
// credential even when it otherwise reads as a counter ("access_tokens").
var tokenCredentialQualifiers = map[string]bool{ //nolint:gochecknoglobals
	"access": true, "refresh": true, "id": true, "auth": true, "session": true, "oauth": true,
	"bearer": true, "api": true, "csrf": true, "xsrf": true, "jwt": true, "secret": true,
	"security": true, "client": true, "device": true, "reset": true, "verification": true,
}

// tokenCountWords follow a "token" segment in counter keys ("token_count").
var tokenCountWords = map[string]bool{ //nolint:gochecknoglobals
	"count": true, "counts": true, "usage": true, "limit": true, "limits": true, "budget": true,
	"total": true, "used": true, "estimate": true, "estimated": true,
}

// isCredentialField is shared by structured values and span/event keys. Any
// key containing "token" is a credential unless isTokenCounter recognizes it
// as an LLM token count; this is the explicit exception to the substring rule.
func isCredentialField(name string) bool {
	k := normalizeCredentialKey(name)
	if credentialValueKeys[k] {
		return true
	}
	if strings.Contains(k, "password") || strings.Contains(k, "passwd") ||
		strings.Contains(k, "secret") || strings.Contains(k, "authorization") ||
		strings.Contains(k, "cookie") || strings.Contains(k, "private_key") || strings.Contains(k, "privatekey") ||
		strings.Contains(k, "access_key") || strings.Contains(k, "accesskey") {
		return true
	}
	segments := strings.FieldsFunc(k, func(r rune) bool { return r == '_' })
	if isAPIKeyName(segments) {
		return true
	}
	return strings.Contains(k, "token") && !isTokenCounter(segments)
}

// isAPIKeyName reports an API key name by segment, not by substring, so
// "rapid_key" and "monkey_apis" are not API keys: a segment that is or ends in
// "api" followed later by "key" or "keys" ("x_api_key", "xapi_key" from
// XApiKey, "api_auth_key"), or a segment ending in "apikey" or "apikeys".
func isAPIKeyName(segments []string) bool {
	sawAPI := false
	for _, seg := range segments {
		if strings.HasSuffix(seg, "apikey") || strings.HasSuffix(seg, "apikeys") {
			return true
		}
		if sawAPI && (seg == "key" || seg == "keys") {
			return true
		}
		if strings.HasSuffix(seg, "api") {
			sawAPI = true
		}
	}
	return false
}

// tokenCounterContext are segments that make a "tokens" segment an LLM token
// count ("max_tokens", "llm.tokens.input", "compaction.tokens_before"). A
// "tokens" segment without one ("github_tokens", "bot_tokens") is a
// credential.
var tokenCounterContext = map[string]bool{ //nolint:gochecknoglobals
	"max": true, "min": true, "input": true, "output": true, "total": true, "llm": true,
	"prompt": true, "completion": true, "cache": true, "cached": true, "read": true, "write": true,
	"creation": true, "reasoning": true, "thinking": true, "usage": true, "used": true,
	"remaining": true, "conversation": true, "response": true, "request": true, "num": true,
	"context": true, "before": true, "after": true, "per": true, "estimated": true,
	"budget": true, "limit": true, "count": true, "counted": true, "est": true, "estimate": true,
	"target": true, "saved": true, "ceiling": true, "largest": true, "start": true, "end": true,
	"available": true, "consumed": true, "minute": true,
}

// isTokenCounter reports whether a key containing "token" names an LLM token
// count: a "tokens" segment with a counter context segment ("max_tokens",
// "llm_tokens_input") or a "token" segment followed by a count word
// ("input_token_count"), with no credential qualifier such as "access" and no
// other segment containing "token". Everything else containing "token"
// ("token_value", "github_tokens", "csrftoken", "next_page_token") is a
// credential. A bare "tokens" key is handled by isCredentialPair.
func isTokenCounter(segments []string) bool {
	counter, plural, context := false, false, false
	for i, seg := range segments {
		if tokenCredentialQualifiers[seg] {
			return false
		}
		if tokenCounterContext[seg] {
			context = true
		}
		switch {
		case seg == "tokens":
			plural = true
		case seg == "token":
			if i+1 >= len(segments) || !tokenCountWords[segments[i+1]] {
				return false
			}
			counter = true
		case strings.Contains(seg, "token"):
			return false
		}
	}
	return counter || (plural && context)
}

// isCredentialPair is isCredentialField with one value-aware exception: a key
// that is exactly "tokens" (a token count in several Loom spans and events)
// is kept when its value is a whole number, and treated as a credential
// otherwise. value is a Go value or the matched text of a value in a string.
func isCredentialPair(key string, value interface{}) bool {
	if !isCredentialField(key) {
		return false
	}
	return normalizeCredentialKey(key) != "tokens" || !isWholeNumber(value)
}

// isWholeNumber reports whether v is an integer, an integral finite float, or
// the text of a non-negative integer (optionally in double quotes, or followed
// by sentence punctuation as in "output tokens: 2048.").
func isWholeNumber(v interface{}) bool {
	switch n := v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float32:
		f := float64(n)
		return f == math.Trunc(f) && !math.IsInf(f, 0)
	case float64:
		return n == math.Trunc(n) && !math.IsInf(n, 0)
	case json.Number:
		return isDigits(string(n))
	case string:
		if len(n) >= 2 && n[0] == '"' && n[len(n)-1] == '"' {
			n = n[1 : len(n)-1]
		}
		return isDigits(strings.TrimRight(n, ".:)"))
	default:
		return false
	}
}

func isDigits(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// normalizeCredentialKey lower-cases name and turns separators and camelCase
// boundaries into '_'.
func normalizeCredentialKey(name string) string {
	var normalized strings.Builder
	var previous rune
	for _, r := range name {
		if unicode.IsUpper(r) && (unicode.IsLower(previous) || unicode.IsDigit(previous)) {
			normalized.WriteByte('_')
		}
		switch r {
		case '-', '.', ' ', '/', ':':
			normalized.WriteByte('_')
		default:
			normalized.WriteRune(unicode.ToLower(r))
		}
		previous = r
	}
	return normalized.String()
}

var (
	// "key": value in plain JSON text. The value is a JSON string (escapes
	// honoured), an array or object without nesting, a number or a literal.
	plainCredentialPairPattern = regexp.MustCompile(
		`"([A-Za-z0-9_.\-]{1,64})"(\s*:\s*)("(?:[^"\\]|\\.)*"|\[[^\[\]]*\]|\{[^{}]*\}|-?[0-9][0-9.eE+\-]*|true|false|null)`)
	// key": "value" — a JSON string pair whose opening quote was consumed by an
	// earlier unclosed quote in surrounding text.
	unbalancedCredentialPairPattern = regexp.MustCompile(
		`\b([A-Za-z][A-Za-z0-9_.\-]{0,63})"(\s*:\s*)("(?:[^"\\]|\\.)*")`)
	// \"key\":\"value\" — JSON escaped inside a JSON string (for example a
	// tool result carried in an LLM span's input). One or more backslashes
	// precede each quote.
	escapedCredentialPairPattern = regexp.MustCompile(
		`(\\+)"([A-Za-z0-9_.\-]{1,64})\\+"(\s*:\s*)\\+"(?:[^"\\]|\\[^"])*\\+"`)
	// Header lines: "Authorization: Bearer x", "Cookie: a=b" (not JSON).
	credentialHeaderPattern = regexp.MustCompile(
		`(?im)\b(authorization|proxy-authorization|cookie|set-cookie|x-api-key|api-key|x-auth-token)([ \t]*:[ \t]*)[^\r\n"]+`)
	// The name and separator of name=value and name: value outside JSON (log
	// lines, env dumps, YAML, function calls like connect(user="dbc",
	// password="...")). The value is matched on its own, by
	// credentialAssignmentValuePattern, and only when the name is a credential
	// field (see redactCredentialAssignments).
	credentialAssignmentNamePattern = regexp.MustCompile(
		`\b([A-Za-z][A-Za-z0-9_.\-]{0,63})([ \t]*[=:][ \t]*)`)
	// The value of an assignment, anchored after its separator: a
	// double-quoted string (escapes honoured), a single-quoted string, or a run
	// up to whitespace, '&', a quote, ',' or ';'.
	credentialAssignmentValuePattern = regexp.MustCompile(
		`^(?:"(?:[^"\\]|\\.)*"|'[^']*'|[^\s&"',;]+)`)
	// A credential word followed by its value in prose ("the password is
	// hunter2", "cookie sid=abc1"); replaced only when the value looks like a
	// credential (see credentialLike).
	credentialMentionPattern = regexp.MustCompile(
		`(?i)\b(passwords?|passwd|api[ _-]?keys?|access[ _-]?tokens?|tokens?|secrets?|cookies?)((?:\s+(?:is|was|are|were))?[ \t]*[:=]?[ \t]+)([^\s,;"'<>()\[\]{}]{6,})`)
	// Bearer and Basic credentials anywhere in text.
	authSchemePattern = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)[A-Za-z0-9\-._~+/]{8,}=*`)
	// Well-known key formats: OpenAI/Anthropic (sk-), Tavily, AWS access key
	// IDs, GitHub, Slack, Google API keys, GitLab.
	knownKeyPattern = regexp.MustCompile(
		`\b(?:sk-[A-Za-z0-9_\-]{16,}|tvly-[A-Za-z0-9_\-]{16,}|(?:AKIA|ASIA)[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|xox[abprs]-[A-Za-z0-9\-]{10,}|AIza[0-9A-Za-z_\-]{35}|glpat-[A-Za-z0-9_\-]{20,})`)
	// JSON Web Tokens.
	jwtPattern = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}\.[A-Za-z0-9_\-]{8,}`)
	// A JWT whose signature was cut off at a preview window is still sensitive.
	jwtPrefixPattern = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{8,}\.eyJ[A-Za-z0-9_\-]{8,}(?:\.[A-Za-z0-9_\-]*)?`)
	// Credential parameters in URLs.
	urlCredentialParamPattern = regexp.MustCompile(
		`(?i)([?&](?:api_key|apikey|access_token|refresh_token|token|password|secret|key|auth|sig|signature)=)[^&#\s"'\\]+`)
	// The password in URL userinfo: scheme://user:password@host. The user
	// name is kept. A raw password may contain '@', '/', '?' or '#', so the
	// password runs to the last '@' before the host: after its first part,
	// further "@part" runs are taken while they contain none of '/', '?' and
	// '#'. "u:p@ss@host/db" redacts "p@ss"; "u:p@host/x?a=b@c" redacts "p".
	// A first part that is a port followed by '/', '?' or '#' is a host and
	// port, not a password, so "https://host:8080/p?email=a@b.com" is kept: the
	// first part starts with a non-digit, has six or more digits, or has at
	// most five digits followed by nothing or by a character other than a
	// digit, '/', '?' and '#'. A password such as "8080/x" is therefore kept.
	urlUserinfoPasswordPattern = regexp.MustCompile(
		`(\b[A-Za-z][A-Za-z0-9+.\-]*://[^\s:/?#@"'\\]*:)((?:[^\s@"'\\0-9][^\s@"'\\]*|[0-9]{6,}[^\s@"'\\]*|[0-9]{1,5}(?:[^\s@"'\\0-9/?#][^\s@"'\\]*)?)(?:@[^\s@/?#"'\\]+)*)(@)`)
	// A DSN without a scheme, in the two forms drivers print: user:password@tcp(host:port)/db
	// (Go MySQL; also unix and udp) and user:password@host:port. The password
	// may contain ':' and '@' but does not start with '/', so the "scheme://"
	// of a URL is not read as a user name. The DSN must start the text or
	// follow whitespace, '=', '(' or a quote.
	dsnUserinfoPasswordPattern = regexp.MustCompile(
		`(^|[\s=("'])([A-Za-z0-9_.\-]+:)([^\s@"'\\/][^\s@"'\\]*(?:@[^\s@/?#"'\\()]+)*)(@(?:tcp|unix|udp)\(|@[A-Za-z0-9.\-]+:[0-9]{1,5}\b)`)
)

// redactCredentialString applies the same bounded, fail-closed passes without
// changing PII when only credential redaction is configured.
func redactCredentialString(s string) string {
	return redactUntilStable(s, redactCredentialStringOnce)
}

func redactCredentialStringOnce(s string) string {
	if out, ok := redactCredentialJSONDocument(s); ok {
		s = out
	}
	s = redactCredentialContainers(s)
	s = redactPlainCredentialPairs(s)
	s = escapedCredentialPairPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := escapedCredentialPairPattern.FindStringSubmatch(m)
		if !isCredentialField(sub[2]) {
			return m
		}
		q := sub[1] + `"`
		return q + sub[2] + q + sub[3] + q + RedactedValue + q
	})
	s = credentialHeaderPattern.ReplaceAllString(s, "${1}${2}"+RedactedValue)
	s = redactCredentialAssignments(s)
	s = credentialMentionPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := credentialMentionPattern.FindStringSubmatch(m)
		if sub[3] == RedactedValue || !credentialLike(sub[3]) {
			return m
		}
		return sub[1] + sub[2] + RedactedValue
	})
	s = authSchemePattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := authSchemePattern.FindStringSubmatch(m)
		token := m[len(sub[1])+len(sub[2]):]
		// A credential has a digit, base64 padding, or length; a word in prose
		// ("basic understanding", "bearer authentication") has none of them.
		if !strings.ContainsAny(token, "0123456789=") && len(token) < 20 {
			return m
		}
		return sub[1] + sub[2] + RedactedValue
	})
	s = knownKeyPattern.ReplaceAllString(s, RedactedValue)
	s = jwtPattern.ReplaceAllString(s, RedactedValue)
	s = jwtPrefixPattern.ReplaceAllString(s, RedactedValue)
	s = urlCredentialParamPattern.ReplaceAllString(s, "${1}"+RedactedValue)
	s = urlUserinfoPasswordPattern.ReplaceAllString(s, "${1}"+RedactedValue+"${3}")
	s = dsnUserinfoPasswordPattern.ReplaceAllString(s, "${1}${2}"+RedactedValue+"${4}")
	return redactUnterminatedCredentialValue(s)
}

// redactCredentialAssignments replaces the value of every name=value or
// name: value whose name is a credential field. Every name is examined,
// including names inside the value of a non-credential name: in "auth
// failed: password=x", "failed" is not a credential and "password=x" is
// redacted.
//
// The scan is linear in len(s). A value is matched only after a credential
// name, and scanning then resumes after that value. After any other name,
// scanning resumes at the end of its separator and the value is never
// matched: matching it would read the rest of the value once for every name
// inside it, which is quadratic on text such as "a=a=a=...".
func redactCredentialAssignments(s string) string {
	var out strings.Builder
	written, pos := 0, 0
	for pos < len(s) {
		loc := credentialAssignmentNamePattern.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		key, sep := s[pos+loc[2]:pos+loc[3]], s[pos+loc[4]:pos+loc[5]]
		// The separator is never empty, so the scan always advances.
		valStart := pos + loc[1]
		pos = valStart
		if !isCredentialField(key) {
			continue
		}
		v := credentialAssignmentValuePattern.FindStringIndex(s[valStart:])
		if v == nil {
			continue
		}
		valEnd := valStart + v[1]
		if !isCredentialPair(key, s[valStart:valEnd]) {
			continue
		}
		out.WriteString(s[written:start])
		out.WriteString(redactAssignmentValue(key, sep, s[valStart:valEnd]))
		written, pos = valEnd, valEnd
	}
	if written == 0 {
		return s
	}
	out.WriteString(s[written:])
	return out.String()
}

// redactAssignmentValue returns key, sep and a redacted val. A quoted value
// keeps its quotes; unbalanced closing parentheses at the end of an unquoted
// value belong to the surrounding call and are kept.
func redactAssignmentValue(key, sep, val string) string {
	if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
		q := val[:1]
		return key + sep + q + RedactedValue + q
	}
	suffix := ""
	openParens := strings.Count(val, "(")
	closeParens := strings.Count(val, ")")
	for closeParens > openParens && strings.HasSuffix(val, ")") {
		val = val[:len(val)-1]
		suffix += ")"
		closeParens--
	}
	return key + sep + RedactedValue + suffix
}

// credentialValueOpenerPattern matches a credential-shaped key followed by the
// opening of a quoted, array or object value: "key": " (plain or escaped JSON),
// "key": [ or {, and key=" / key: ' assignments. The value itself is not
// matched; redactUnterminatedCredentialValue checks whether it is closed.
var credentialValueOpenerPattern = regexp.MustCompile( //nolint:gochecknoglobals
	`(?:(\\*)"([A-Za-z0-9_.\-]{1,64})\\*"|\b([A-Za-z][A-Za-z0-9_.\-]{0,63}))([ \t]*[:=][ \t]*)(\\*"|'|\[|\{)`)

// redactCredentialContainers handles nested objects and arrays even when the
// surrounding text is not a complete JSON document. An unfinished value is
// redacted through the end of the available text.
func redactCredentialContainers(s string) string {
	matches := credentialValueOpenerPattern.FindAllStringSubmatchIndex(s, -1)
	var out strings.Builder
	last := 0
	for _, m := range matches {
		if m[0] < last {
			continue
		}
		opener := s[m[10]:m[11]]
		if opener != "{" && opener != "[" {
			continue
		}
		key := ""
		if m[4] >= 0 {
			key = s[m[4]:m[5]]
		} else if m[6] >= 0 {
			key = s[m[6]:m[7]]
		}
		if !isCredentialField(key) {
			continue
		}
		end, closed := containerEnd(s[m[11]:], opener[0])
		out.WriteString(s[last:m[10]])
		if m[4] >= 0 {
			quote := s[m[2]:m[3]] + `"`
			out.WriteString(quote + RedactedValue + quote)
		} else {
			out.WriteString(RedactedValue)
		}
		if !closed {
			return out.String()
		}
		last = m[11] + end
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

// containerEnd returns the index after the matching close, ignoring brackets
// inside strings. A mismatched close is treated as an unfinished value.
func containerEnd(rest string, opener byte) (int, bool) {
	stack := []byte{'}'}
	if opener == '[' {
		stack[0] = ']'
	}
	inString := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '[':
			stack = append(stack, ']')
		case '{':
			stack = append(stack, '}')
		case ']', '}':
			if c != stack[len(stack)-1] {
				return 0, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}

// redactUnterminatedCredentialValue handles text cut inside a credential value,
// as happens when a tool result or LLM input is bounded before it is redacted:
// the patterns above need a closing quote or bracket, so the start of a long
// value whose end was cut off would otherwise survive. When the value of a
// credential key is not closed before the end of s, everything from the value
// on is replaced by RedactedValue. The earliest such key wins.
func redactUnterminatedCredentialValue(s string) string {
	for _, m := range credentialValueOpenerPattern.FindAllStringSubmatchIndex(s, -1) {
		key := ""
		switch {
		case m[4] >= 0:
			key = s[m[4]:m[5]]
		case m[6] >= 0:
			key = s[m[6]:m[7]]
		}
		if !isCredentialField(key) {
			continue
		}
		opener := s[m[10]:m[11]]
		if valueClosed(s[m[11]:], opener) {
			continue
		}
		if s[m[11]:] == RedactedValue {
			return s
		}
		return s[:m[11]] + RedactedValue
	}
	return s
}

// valueClosed reports whether rest, the text after a value's opener, contains
// the matching close: an unescaped '"' for a plain JSON string, the same run of
// backslashes and '"' for an escaped one, "'" for a single-quoted value, and
// the balancing bracket (outside JSON strings) for an array or object.
func valueClosed(rest, opener string) bool {
	switch opener {
	case `"`:
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case '\\':
				i++
			case '"':
				return true
			}
		}
		return false
	case "'":
		return strings.Contains(rest, "'")
	case "[", "{":
		_, closed := containerEnd(rest, opener[0])
		return closed
	default: // escaped quote: backslashes then '"'
		return strings.Contains(rest, opener)
	}
}

// credentialLike reports whether a word after a credential word looks like a
// credential rather than prose: it mixes letters and digits, contains '=', or
// is at least 20 characters long. "token limit", "password policy" and
// "tokens 1500" are kept.
func credentialLike(v string) bool {
	if strings.Contains(v, "=") || len(v) >= 20 {
		return true
	}
	return strings.ContainsAny(v, "0123456789") &&
		strings.IndexFunc(v, func(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') }) >= 0
}

// redactPlainCredentialPairs replaces the value of every "key": value pair in
// plain JSON text whose key names a credential. A pair whose value is a small
// object or array is matched as a whole, so its contents are cleaned
// recursively; pairs nested deeper are matched on their own, innermost first.
func redactPlainCredentialPairs(s string) string {
	s = plainCredentialPairPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := plainCredentialPairPattern.FindStringSubmatch(m)
		key, sep, value := sub[1], sub[2], sub[3]
		if value == RedactedValue || value == `"`+RedactedValue+`"` {
			return m
		}
		if isCredentialPair(key, value) {
			return `"` + key + `"` + sep + `"` + RedactedValue + `"`
		}
		if len(value) >= 2 && (value[0] == '{' || value[0] == '[') {
			return `"` + key + `"` + sep + value[:1] + redactPlainCredentialPairs(value[1:len(value)-1]) + value[len(value)-1:]
		}
		return m
	})
	return unbalancedCredentialPairPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := unbalancedCredentialPairPattern.FindStringSubmatch(m)
		key, sep, value := sub[1], sub[2], sub[3]
		if value == RedactedValue || value == `"`+RedactedValue+`"` {
			return m
		}
		if isCredentialPair(key, value) {
			return key + `"` + sep + `"` + RedactedValue + `"`
		}
		return m
	})
}

// redactCredentialJSONDocument cleans s when the whole string is a JSON object
// or array. It returns the re-encoded document and true only when something
// was replaced, so documents without credentials keep their exact text.
func redactCredentialJSONDocument(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if len(t) < 2 {
		return "", false
	}
	object := t[0] == '{' && t[len(t)-1] == '}'
	array := t[0] == '[' && t[len(t)-1] == ']'
	if !object && !array {
		return "", false
	}
	dec := json.NewDecoder(strings.NewReader(t))
	dec.UseNumber()
	var doc interface{}
	if err := dec.Decode(&doc); err != nil || dec.More() {
		return "", false
	}
	cleaned, changed := redactCredentialStructure(doc)
	if !changed {
		return "", false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(cleaned); err != nil {
		return "", false
	}
	return strings.TrimSuffix(buf.String(), "\n"), true
}

// redactCredentialStructure returns a copy of v with credential fields replaced
// at any depth and string leaves cleaned, and whether anything changed. The
// caller's value is never modified.
func redactCredentialStructure(v interface{}) (interface{}, bool) {
	switch val := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(val))
		changed := false
		for k, item := range val {
			if isCredentialPair(k, item) {
				out[k] = RedactedValue
				changed = changed || item != RedactedValue
				continue
			}
			c, ch := redactCredentialStructure(item)
			out[k] = c
			changed = changed || ch
		}
		return out, changed
	case map[string]string:
		out := make(map[string]string, len(val))
		changed := false
		for k, item := range val {
			switch {
			case isCredentialPair(k, item):
				out[k] = RedactedValue
				changed = changed || item != RedactedValue
			default:
				out[k] = redactCredentialString(item)
				changed = changed || out[k] != item
			}
		}
		return out, changed
	case []interface{}:
		out := make([]interface{}, len(val))
		changed := false
		for i, item := range val {
			c, ch := redactCredentialStructure(item)
			out[i] = c
			changed = changed || ch
		}
		return out, changed
	case string:
		r := redactCredentialString(val)
		return r, r != val
	default:
		return v, false
	}
}
