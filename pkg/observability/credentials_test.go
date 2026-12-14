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
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Secrets planted in the cases below. None may survive redaction.
const (
	plantedBearer = "abc123def456ghi789"
	plantedTavily = "tvly-planted0123456789abcdef"
	plantedPass   = "hunter2-planted"
	plantedCookie = "sid=planted42cookie"
)

func TestRedactCredentialString(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		secrets []string // must be gone
		keep    []string // must remain
	}{
		{
			name:    "tool arguments: Authorization header, URL kept",
			in:      `{"headers":{"Authorization":"Bearer ` + plantedBearer + `"},"method":"GET","url":"https://api.example.com/v1/items?q=x"}`,
			secrets: []string{plantedBearer},
			keep:    []string{`"url":"https://api.example.com/v1/items?q=x"`, `"method":"GET"`, `"Authorization":"[REDACTED]"`},
		},
		{
			name:    "nested password at depth",
			in:      `{"config":{"db":{"host":"db.local","password":"` + plantedPass + `","port":5432}}}`,
			secrets: []string{plantedPass},
			keep:    []string{`"host":"db.local"`, `"port":5432`},
		},
		{
			name:    "web_search api_key argument",
			in:      `{"api_key":"` + plantedTavily + `","provider":"tavily","query":"AI conferences December 2026"}`,
			secrets: []string{plantedTavily},
			keep:    []string{`"query":"AI conferences December 2026"`, `"provider":"tavily"`},
		},
		{
			name: "LLM output: tool calls rendered as name(json) lines",
			in: "I'll fetch it.\nhttp_request({\"headers\":{\"Authorization\":\"Bearer " + plantedBearer + "\",\"Accept\":\"application/json\"},\"url\":\"https://x.test/a\"})\n" +
				"web_search({\"api_key\":\"" + plantedTavily + "\",\"query\":\"q\"})",
			secrets: []string{plantedBearer, plantedTavily},
			keep:    []string{"I'll fetch it.", `"Accept":"application/json"`, `"url":"https://x.test/a"`, `"query":"q"`},
		},
		{
			name:    "http_request result: response headers as arrays",
			in:      `{"body":"ok","headers":{"Content-Type":["text/plain"],"Set-Cookie":["` + plantedCookie + `; Path=/"],"Www-Authenticate":["Bearer realm=x"]},"status_code":200}`,
			secrets: []string{plantedCookie},
			keep:    []string{`"Content-Type":["text/plain"]`, `"status_code":200`, `"body":"ok"`},
		},
		{
			name:    "tool results as text lines (follow-up LLM input), JSON not a whole document",
			in:      "tool http_request result: {\"headers\":{\"Set-Cookie\":[\"" + plantedCookie + "\"]},\"status_code\":200}\ntool file_read result: done",
			secrets: []string{plantedCookie},
			keep:    []string{"tool file_read result: done", `"status_code":200`},
		},
		{
			name:    "JSON escaped inside a string",
			in:      `{"result":"{\"password\":\"` + plantedPass + `\",\"user\":\"bob\"}"}`,
			secrets: []string{plantedPass},
			keep:    []string{"bob"},
		},
		{
			name:    "escaped JSON in text that is not a document",
			in:      `payload was "{\"api_key\":\"` + plantedTavily + `\"}" truncated`,
			secrets: []string{plantedTavily},
		},
		{
			name:    "truncated JSON that does not decode",
			in:      `{"password":"` + plantedPass + `","notes":"long text that was cut off here...`,
			secrets: []string{plantedPass},
		},
		{
			name:    "header lines in plain text",
			in:      "GET /v1 HTTP/1.1\nAuthorization: Bearer " + plantedBearer + "\nCookie: " + plantedCookie + "\nAccept: */*",
			secrets: []string{plantedBearer, plantedCookie},
			keep:    []string{"Accept: */*", "GET /v1 HTTP/1.1"},
		},
		{
			name:    "Bearer and Basic credentials in prose",
			in:      "use Bearer " + plantedBearer + " or Basic dXNlcjpwYXNzd29yZA== to call it",
			secrets: []string{plantedBearer, "dXNlcjpwYXNzd29yZA=="},
			keep:    []string{"to call it"},
		},
		{
			name: "well-known key formats and JWTs",
			in: "keys: sk-ant-api03-planted0123456789 AKIAIOSFODNN7EXAMPLE ghp_planted0123456789planted0123456789 " +
				"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.planted_signature_value",
			secrets: []string{"sk-ant-api03-planted0123456789", "AKIAIOSFODNN7EXAMPLE", "ghp_planted0123456789planted0123456789", "planted_signature_value"},
			keep:    []string{"keys:"},
		},
		{
			name:    "credentials named in prose (a model repeating a secret)",
			in:      "Done: status 200, cookie " + plantedCookie + " received; the password is hunter2x and the API key: " + plantedTavily,
			secrets: []string{plantedCookie, "hunter2x", plantedTavily},
			keep:    []string{"Done: status 200", "received"},
		},
		{
			name:    "credential URL parameters, other parameters kept",
			in:      "https://serpapi.com/search?engine=google&api_key=planted0123&q=loom",
			secrets: []string{"planted0123"},
			keep:    []string{"engine=google", "q=loom"},
		},
		{
			name:    "credential assignment with parentheses inside value and enclosing call",
			in:      `connect(user="dbc", token=ab(cdefgh)ijk, secret=xy(z12345))`,
			secrets: []string{"ab(cdefgh)ijk", "xy(z12345)", "cdefgh", "z12345"},
			keep:    []string{`connect(user="dbc", token=[REDACTED], secret=[REDACTED])`},
		},
		{
			name:    "quoted credential assignment in function call",
			in:      `connect(user="dbc", password="` + plantedPass + `", api_key='` + plantedTavily + `')`,
			secrets: []string{plantedPass, plantedTavily},
			keep:    []string{`user="dbc"`, `password="[REDACTED]"`, `api_key='[REDACTED]'`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactCredentialString(tt.in)
			for _, s := range tt.secrets {
				if strings.Contains(got, s) {
					t.Errorf("secret %q survived: %s", s, got)
				}
			}
			for _, k := range tt.keep {
				if !strings.Contains(got, k) {
					t.Errorf("lost %q: %s", k, got)
				}
			}
			if !strings.Contains(got, RedactedValue) {
				t.Errorf("no %s marker: %s", RedactedValue, got)
			}
		})
	}
}

func TestRedactCredentialString_KeepsNonCredentials(t *testing.T) {
	for _, in := range []string{
		`{"max_tokens":4096,"total_tokens":120,"token_count":7,"input_tokens":5,"model":"claude"}`,
		"The agent has a basic understanding of bearer authentication and token limits.",
		"Used tokens 1500 of 4096; the password policy requires rotation and the secret sauce is patience.",
		"Input tokens: 1234567, output tokens: 2048.",
		"guess 3: RED BLUE GREEN YELLOW exact=2 color_only=1",
		"{\n  \"pretty\": true,\n  \"items\": [1, 2, 3]\n}",
		`https://example.com/search?q=loom&page=2`,
		"short",
	} {
		if got := redactCredentialString(in); got != in {
			t.Errorf("changed text without credentials:\n in: %s\nout: %s", in, got)
		}
	}
}

func TestRedactCredentialString_ReencodedDocumentKeepsNumbers(t *testing.T) {
	in := `{"id":12345678901234567890,"password":"x-planted-value","ratio":0.125}`
	got := redactCredentialString(in)
	if strings.Contains(got, "x-planted-value") {
		t.Fatalf("password survived: %s", got)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("not JSON any more: %v: %s", err, got)
	}
	if string(doc["id"]) != "12345678901234567890" || string(doc["ratio"]) != "0.125" {
		t.Errorf("numbers changed: id=%s ratio=%s", doc["id"], doc["ratio"])
	}
}

// TestClassifyCredentialKey checks the three kinds of field name and, for each
// name, the decision isCredentialPair makes from it: a credential name removes
// any value, a token-counter name keeps a count and removes anything else, and
// a plain name removes nothing.
func TestClassifyCredentialKey(t *testing.T) {
	for _, k := range []string{"password", "Authorization", "X-API-Key", "api_key", "apiKey", "Set-Cookie", "cookie",
		"client_secret", "access_token", "next_page_token", "token", "aws_secret_access_key", "auth", "privateKey_x",
		"db.password", "SECRET_VALUE", "accessToken", "refreshToken", "SessionToken", "authToken", "XApiKey",
		// A token segment anywhere (F2 on #698; main's Hawk filter dropped
		// every key containing "token").
		"token_value", "tokenValue", "oauth_token_value", "access_token_value", "csrftoken", "access_tokens",
		"x_amz_security_token", "token_type",
		// A plural token segment without counter context (F3 on #698).
		"github_tokens", "bot_tokens", "personal_tokens",
		// API keys by segment.
		"stripe_api_key", "openaiApiKey", "api_auth_key", "googleapikey", "APIKey"} {
		if classifyCredentialKey(k) != keyCredential {
			t.Errorf("%q should name a credential", k)
		}
		// A count does not make a credential name safe.
		if !isCredentialPair(k, 4096) || !isCredentialPair(k, "opaque") {
			t.Errorf("%q must be removed whatever its value", k)
		}
	}
	for _, k := range []string{"max_tokens", "total_tokens", "token_count", "maxTokens", "inputTokenCount",
		"llm.tokens.input", "conversation.tokens.output", "cache_read_input_tokens", "token_usage",
		"llm.tokens", "llm.tokens.cache_write", "usage.output_tokens", "compaction.tokens_before", "conversation.total_tokens",
		// Counters Loom exports or logs (F6 on #698).
		"estimate_tokens", "target_tokens", "tokens_saved", "start_estimate_tokens", "end_estimate_tokens",
		"est_history_tokens", "ceiling_tokens", "counted_tokens", "start_tokens", "largest_tool_result_tokens",
		"tokens_available", "tokens_consumed", "tokens_last_minute",
		// The keys named in the independent review of be024048, and the bare
		// "tokens" key (see TestBareTokensKeyKeepsCounts).
		"read_tokens", "write_tokens", "input_tokens", "tokens"} {
		if classifyCredentialKey(k) != keyTokenCounter {
			t.Errorf("%q should name a token counter", k)
		}
		// The value types Loom's producers record under these names.
		for _, count := range []interface{}{4096, int64(4096), uint32(7), float64(4096), json.Number("4096"), "4096"} {
			if isCredentialPair(k, count) {
				t.Errorf("%s=%#v is a count and must be kept", k, count)
			}
		}
		// The name does not make these values safe.
		for _, other := range []interface{}{"opaqueSecretValue", "sk-live", "", 1.5, true, nil,
			map[string]interface{}{"v": "opaque"}, []interface{}{"opaque"}, []string{"opaque"}} {
			if !isCredentialPair(k, other) {
				t.Errorf("%s=%#v is not a count and must be removed", k, other)
			}
		}
	}
	for _, k := range []string{"key", "keyword", "author", "url", "headers", "model",
		// "api" and "key" only as parts of other words (Q3 on #698).
		"rapid_key", "monkey_apis", "capital_key", "rapid_keyboard", "api_version"} {
		if classifyCredentialKey(k) != keyPlain {
			t.Errorf("%q should not name a credential", k)
		}
		if isCredentialPair(k, "opaque") {
			t.Errorf("%q must not be removed", k)
		}
	}
	type tokenCount int
	if isCredentialPair("max_tokens", tokenCount(5)) {
		t.Error("a named integer type is a count and must be kept")
	}
}

func TestBooleanTokenFlagExemption(t *testing.T) {
	// The cache-inclusion declaration is a bool, not a count or a credential.
	for _, k := range []string{"llm.tokens.input_includes_cache", "llm.tokens.output_includes_cache"} {
		if classifyCredentialKey(k) != keyPlain {
			t.Errorf("%q should be a plain boolean declaration, got %v", k, classifyCredentialKey(k))
		}
		if isCredentialPair(k, false) || isCredentialPair(k, true) {
			t.Errorf("%s=true/false is a declaration and must be kept", k)
		}
	}
	// The "includes" flag must not exempt a credential key: a token segment
	// without a counter context is still a credential whatever its value.
	for _, k := range []string{
		"access_token_includes", "refresh_token_include", "auth_token_included",
		"api_key_included", "session_token_includes", "bearer_token_includes",
	} {
		if classifyCredentialKey(k) != keyCredential {
			t.Errorf("%q should still name a credential, got %v", k, classifyCredentialKey(k))
		}
		if !isCredentialPair(k, false) || !isCredentialPair(k, "opaque") {
			t.Errorf("%q must be removed whatever its value", k)
		}
	}
}

func TestRedactTextNestedAndAdjacent(t *testing.T) {
	tests := []struct {
		name, input string
		secrets     []string
	}{
		{"depth one", `{"accessToken":"one-secret"}`, []string{"one-secret"}},
		{"depth two", `{"config":{"refreshToken":"two-secret"}}`, []string{"two-secret"}},
		{"depth three", `{"config":{"db":{"SessionToken":"three-secret"}}}`, []string{"three-secret"}},
		{"mixed nested object", `tool: {"credentials":{"meta":{"v":1},"value":"S3cr3tValueXYZ"}}`, []string{"S3cr3tValueXYZ"}},
		{"mixed nested array", `result: {"credentials":[{"nested":[{"value":"array-secret"}]}]} done`, []string{"array-secret"}},
		{"adjacent pairs", `password=one;apiKey=two;refreshToken=three`, []string{"one", "two", "three"}},
		{"parentheses", `connect(token=ab(cdefgh)ijk, secret=xy(z12345))`, []string{"cdefgh", "z12345"}},
		{"mismatched container", `tool: {"credentials":{"inner":[} "value":"unfinished-secret"}`, []string{"unfinished-secret"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactText(tt.input)
			for _, secret := range tt.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("recognized credential %q survived: %q", secret, got)
				}
			}
		})
	}
}

// TestBareTokensKeyKeepsCounts covers F3 on #698: a bare "tokens" key is a
// token count in several Loom spans, so it is kept for whole-number values and
// treated as a credential otherwise.
func TestBareTokensKeyKeepsCounts(t *testing.T) {
	for _, v := range []interface{}{1500, int64(7), float64(42), json.Number("99"), "1234", `"1234"`} {
		if isCredentialPair("tokens", v) {
			t.Errorf("tokens=%#v should be kept as a count", v)
		}
	}
	for _, v := range []interface{}{"ghp_opaque", "abc123", 1.5, json.Number("1e3"), "", []string{"t1"}} {
		if !isCredentialPair("tokens", v) {
			t.Errorf("tokens=%#v should be treated as a credential", v)
		}
	}
	if !isCredentialPair("github_tokens", 5) {
		t.Error("github_tokens is a credential whatever its value")
	}

	cfg := PrivacyConfig{RedactCredentials: true}
	out := RedactSpan(&Span{Attributes: map[string]interface{}{"tokens": "1500"}}, cfg)
	if out.Attributes["tokens"] != "1500" {
		t.Errorf("span tokens count dropped: %#v", out.Attributes)
	}
	out = RedactSpan(&Span{Attributes: map[string]interface{}{"tokens": "opaque-secret"}}, cfg)
	if _, ok := out.Attributes["tokens"]; ok {
		t.Errorf("span tokens secret kept: %#v", out.Attributes)
	}
	for in, want := range map[string]string{
		`{"tokens":1500,"github_tokens":"ghp_x"}`: `{"github_tokens":"[REDACTED]","tokens":1500}`,
		"tokens=1500 bot_tokens=opaque":           "tokens=1500 bot_tokens=" + RedactedValue,
		"tokens=opaque-secret":                    "tokens=" + RedactedValue,
	} {
		if got := redactCredentialString(in); got != want {
			t.Errorf("redactCredentialString(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRedactTextAssignmentAfterLabel covers #710: a name=value credential
// after an earlier "label:" clause was consumed as that label's value.
func TestRedactTextAssignmentAfterLabel(t *testing.T) {
	const secret = "S3cr3tValue123"
	tests := []struct{ in, want string }{
		{"auth failed: password=" + secret + " for x", "auth failed: password=" + RedactedValue + " for x"},
		{"auth failed: password=" + secret, "auth failed: password=" + RedactedValue},
		{"auth failed: api_key=" + secret + " for x", "auth failed: api_key=" + RedactedValue + " for x"},
		{"error: connect: token=" + secret, "error: connect: token=" + RedactedValue},
		{`msg="password=` + secret + `"`, `msg="password=` + RedactedValue + `"`},
		{"retry: attempt=3 password: " + secret, "retry: attempt=3 password: " + RedactedValue},
		{"time: 10:30:00 status=ok", "time: 10:30:00 status=ok"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			for name, redact := range map[string]func(string) string{"RedactText": RedactText, "credential": redactCredentialString} {
				if got := redact(tt.in); got != tt.want {
					t.Errorf("%s(%q) = %q, want %q", name, tt.in, got, tt.want)
				}
			}
		})
	}
}

// TestRedactTextURLUserinfo covers Q4 on #698: the password in URL userinfo.
func TestRedactTextURLUserinfo(t *testing.T) {
	tests := []struct{ in, want string }{
		{"dial https://dbc:hunter2xyz@host/db failed", "dial https://dbc:" + RedactedValue + "@host/db failed"},
		{"postgres://user:hunter2xyz@db:5432/app", "postgres://user:" + RedactedValue + "@db:5432/app"},
		{"teradatasql://dbc:p%40ss@td.example:1025", "teradatasql://dbc:" + RedactedValue + "@td.example:1025"},
		{"https://host:8443/path", "https://host:8443/path"},
		{"https://user@host/path", "https://user@host/path"},
		// F4 on #698: raw '@', '/' and '#' in the password.
		{"https://u:p@ss@host/db", "https://u:" + RedactedValue + "@host/db"},
		{"https://u:pa/ss@host/db", "https://u:" + RedactedValue + "@host/db"},
		{"https://u:pa#ss@host/db", "https://u:" + RedactedValue + "@host/db"},
		{"https://u:p@host/x?email=a@b.com", "https://u:" + RedactedValue + "@host/x?email=a@b.com"},
		// DSNs without a scheme.
		{"dsn=root:hunter2xyz@tcp(db:3306)/app", "dsn=root:" + RedactedValue + "@tcp(db:3306)/app"},
		{"open root:p@ss@tcp(db:3306)/app", "open root:" + RedactedValue + "@tcp(db:3306)/app"},
		{"connect dbc:hunter2xyz@td.example:1025 failed", "connect dbc:" + RedactedValue + "@td.example:1025 failed"},
		{"mailto:a@b.com", "mailto:a@b.com"},
		{"at 10:30 see user@example.com", "at 10:30 see user@example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			// The credential pass alone, so PII email masking does not hide
			// what the userinfo rule kept.
			if got := redactCredentialString(tt.in); got != tt.want {
				t.Errorf("redactCredentialString(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
	u, err := url.Parse("https://dbc:hunter2xyz@host/db")
	if err != nil {
		t.Fatal(err)
	}
	got, err := redactAttributeValue(u, PrivacyConfig{RedactCredentials: true})
	if err != nil {
		t.Fatalf("redactAttributeValue(*url.URL) error: %v", err)
	}
	if s, _ := got.(string); strings.Contains(s, "hunter2xyz") {
		t.Errorf("*url.URL attribute kept the password: %q", s)
	}
}

func TestRedactTextFailsClosedAtEightPasses(t *testing.T) {
	key := "AKIA0000000000000000"
	input := strings.Repeat(key, 9)
	if got := RedactText(input); got != RedactedValue {
		t.Fatalf("nine adjacent credentials = %q, want %q", got, RedactedValue)
	}
	passes := 0
	got := redactUntilStable("initial", func(s string) string {
		passes++
		return s + "x"
	})
	if passes != 8 || got != RedactedValue {
		t.Fatalf("passes = %d, result = %q; want eight passes and %q", passes, got, RedactedValue)
	}
}

func TestRedactSpanCredentialKeysAndPrivacyFlags(t *testing.T) {
	credentials := []string{"accessToken", "refreshToken", "SessionToken", "authToken", "XApiKey", "token_value", "access_token_value"}
	counters := []string{"maxTokens", "inputTokenCount", "max_tokens"}
	attrs := make(map[string]interface{})
	for _, key := range credentials {
		attrs[key] = "opaque-value"
	}
	// A counter is kept for a count. This fixture used the string "counter"
	// until the exemption became value-aware: a counter name with a
	// non-numeric value is now removed (see TestTokenCounterExemptionNeedsCount).
	for _, key := range counters {
		attrs[key] = 4096
	}
	attrs["allowed"] = "password=allowed-secret user@example.com"
	attrs["content"] = `password=hunter2 contact user@example.com`
	eventAttrs := make(map[string]interface{}, len(attrs))
	for key, value := range attrs {
		eventAttrs[key] = value
	}
	span := &Span{
		Attributes:         attrs,
		Events:             []Event{{Attributes: eventAttrs}},
		Status:             Status{Code: StatusError, Message: "password=hunter2 user@example.com"},
		ResourceAttributes: map[string]string{"password": "resource-secret"},
	}
	cfg := PrivacyConfig{RedactCredentials: true, RedactPII: true, AllowedAttributes: []string{"allowed"}}
	out := RedactSpan(span, cfg)
	for _, values := range []map[string]interface{}{out.Attributes, out.Events[0].Attributes} {
		for _, key := range credentials {
			if _, ok := values[key]; ok {
				t.Errorf("credential key %q survived", key)
			}
		}
		for _, key := range counters {
			if values[key] != 4096 {
				t.Errorf("counter %q was changed: %v", key, values[key])
			}
		}
		if values["allowed"] != attrs["allowed"] {
			t.Error("allowed attribute was modified")
		}
		content, _ := values["content"].(string)
		if strings.Contains(content, "hunter2") || strings.Contains(content, "user@example.com") {
			t.Errorf("credential or PII survived: %q", content)
		}
	}
	if strings.Contains(out.Status.Message, "hunter2") || strings.Contains(out.Status.Message, "user@example.com") {
		t.Errorf("status not redacted: %q", out.Status.Message)
	}
	if out.ResourceAttributes["password"] != "resource-secret" {
		t.Error("resource attributes must remain outside the redaction pass")
	}
	if span.Attributes["accessToken"] != "opaque-value" || span.Events[0].Attributes["accessToken"] != "opaque-value" ||
		span.Status.Message != "password=hunter2 user@example.com" {
		t.Error("caller-owned span was modified")
	}
	onlyCredentials := RedactSpan(span, PrivacyConfig{RedactCredentials: true})
	if !strings.Contains(onlyCredentials.Attributes["content"].(string), "user@example.com") {
		t.Error("credential-only redaction changed PII")
	}
	onlyPII := RedactSpan(span, PrivacyConfig{RedactPII: true})
	if !strings.Contains(onlyPII.Attributes["content"].(string), "hunter2") {
		t.Error("PII-only redaction changed credentials")
	}
}

func TestRedactOTelSpan_CredentialsInsideValues(t *testing.T) {
	args := `{"headers":{"Authorization":"Bearer ` + plantedBearer + `"},"url":"https://x.test"}`
	span := &Span{
		Name: "agent.tool_execution",
		Attributes: map[string]interface{}{
			"input.value":  args,
			"output.value": "error: MISSING_API_KEY: key " + plantedTavily + " rejected",
			"tool.args":    map[string]interface{}{"config": map[string]interface{}{"password": plantedPass}},
			"tool.list":    []string{"ok", "token=" + plantedBearer + "&x=1 Bearer " + plantedBearer},
			"tool.name":    "http_request",
		},
		Events: []Event{{Name: "tool.result", Attributes: map[string]interface{}{"body": "Set-Cookie: " + plantedCookie}}},
		Status: Status{Code: StatusError, Message: "401 for Authorization: Bearer " + plantedBearer},
	}
	before := fmt.Sprintf("%v", span.Attributes)

	for _, cfg := range []PrivacyConfig{{RedactCredentials: true}, {RedactCredentials: true, RedactPII: true}} {
		out := RedactSpan(span, cfg)
		dump := fmt.Sprintf("%v %v %v", out.Attributes, out.Events, out.Status)
		for _, s := range []string{plantedBearer, plantedTavily, plantedPass, plantedCookie} {
			if strings.Contains(dump, s) {
				t.Errorf("cfg %+v: secret %q exported: %s", cfg, s, dump)
			}
		}
		if out.Attributes["tool.name"] != "http_request" {
			t.Errorf("cfg %+v: tool.name = %v", cfg, out.Attributes["tool.name"])
		}
		if !strings.Contains(fmt.Sprint(out.Attributes["input.value"]), `"url":"https://x.test"`) {
			t.Errorf("cfg %+v: url lost: %v", cfg, out.Attributes["input.value"])
		}
	}
	if fmt.Sprintf("%v", span.Attributes) != before || !strings.Contains(span.Status.Message, plantedBearer) {
		t.Error("the caller's span was modified")
	}
	if out := RedactSpan(span, PrivacyConfig{}); out.Attributes["input.value"] != args {
		t.Error("nothing may change when redaction is off")
	}
	if RedactSpan(nil, PrivacyConfig{RedactCredentials: true}) != nil {
		t.Error("RedactSpan(nil) must be nil")
	}
}

// TestRedactTextAssignmentChainIsLinear covers F5 on #698: a long chain of
// name=value pairs ("a=a=a=...") took time quadratic in its length on the
// span-end path (16 KB took about 1.3 s). The test checks scaling rather than
// a fixed time; see assertRedactTextLinear for the sizes it compares and why.
func TestRedactTextAssignmentChainIsLinear(t *testing.T) {
	for _, unit := range []string{"a=", "a: ", "a=b ", "x.y="} {
		assertRedactTextLinear(t, fmt.Sprintf("%q chains", unit), func(n int) string {
			return strings.Repeat(unit, n/len(unit))
		})
	}
	chain := strings.Repeat("x.y=", 4<<10) + "password=S3cr3tValue123"
	if got := RedactText(chain); strings.Contains(got, "S3cr3tValue123") {
		t.Error("credential at the end of a chain survived")
	}
	if got, want := redactCredentialString("a=a=password=S3cr3t1 b=c"), "a=a=password="+RedactedValue+" b=c"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
