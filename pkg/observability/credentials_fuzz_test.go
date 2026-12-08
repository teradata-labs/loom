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
	"strings"
	"testing"
)

// FuzzRedactCredentialString fuzzes the credential-redaction regexes and
// JSON/text cleaners in credentials.go over arbitrary untrusted text (F3).
// Properties checked:
//  1. Never panics on arbitrary text, JSON, escaped JSON, or attribute maps.
//  2. Idempotent: redacting an already-redacted string produces the exact same output.
//  3. Planted secrets (Bearer tokens, sk-/tvly-/AKIA keys, JSON credential
//     fields under plain and escaped keys, a secret under a token-counter
//     name) appear nowhere in the redacted output. The whole output is
//     searched. An earlier version searched only the text between two
//     sentinels and skipped the check when redaction removed a sentinel, so an
//     input such as `password="` switched the assertion off.
//  4. Diagnostic text that holds no credential comes back unchanged, alone
//     and next to the planted secrets. Without this, a redactor that removed
//     everything would pass property 3.
func FuzzRedactCredentialString(f *testing.F) {
	// A backslash and "u", joined at run time so that no tool that handles
	// this file reads the seeds below as escapes and decodes them.
	const bsU = "\\" + "u"

	f.Add("")
	f.Add("plain prose with basic understanding and bearer authentication")
	f.Add(`{"api_key":"sk-ant-api03-abcdefghijklmnop123456","nested":{"password":"hunter2password99"},"count":42}`)
	f.Add(`"{\"authorization\":\"Bearer tok_1234567890abcdef\",\"x_api_key\":\"secret_value_12345\"}"`)
	f.Add("Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c")
	f.Add("Set-Cookie: session_id=abc123def456; HttpOnly\r\nX-API-Key: key-9876543210")
	f.Add("api_key=my_secret_key_12345 token: tok9876543210abcdef")
	f.Add("the password is hunter2secret99 and the api key was sk-1234567890abcdefghij")
	f.Add("https://example.com/v1/search?q=loom&api_key=tvly-1234567890abcdefghij&sig=deadbeef1234")
	f.Add("AWS key AKIAIOSFODNN7EXAMPLE and GitHub ghp_1234567890abcdefghijklmnopqrstuvwxyzABCD")
	f.Add("0AKIAIOSFODNN7EXAMPLE0")
	f.Add("0000000 AKIA0000000000000000ghp_000000000000000000000000000000")
	f.Add("auth failed: password=S3cr3tValue123 for x")                // #710
	f.Add("error: connect: api_key=S3cr3tValue123")                    // #710
	f.Add("dial postgres://user:hunter2xyz@db:5432/app: refused")      // URL userinfo
	f.Add(`{"access_token_value":"opaque123","max_tokens":4096}`)      // token keys
	f.Add(`{"github_tokens":"opaque123","tokens":1500}`)               // plural token keys
	f.Add("https://u:p@ss@host/db and root:pa/ss@tcp(db:3306)/app")    // userinfo edge cases
	f.Add(strings.Repeat("a=", 512) + "password=S3cr3tValue123")       // F5: assignment chain
	f.Add("root:pa:ss@tcp(db:3306)/app https://host:8080/p?e=a@b.com") // F7, Q7
	// Independent review of be024048.
	f.Add("password=test" + strings.Repeat(")", 512))                          // unbalanced parentheses
	f.Add(`{"max_tokens":"opaque123","read_tokens":7} input_tokens=opaque123`) // counter names, non-count values
	f.Add(`result: {"pass` + bsU + `0077ord":"opaque123"} done`)               // escaped key in text
	f.Add(`"{\"pass\` + bsU + `0077ord\":\"opaque123\"}"`)                     // escaped key in escaped JSON
	f.Add(`{"a":1,"` + bsU + `0070assword":{"x":"opaque123`)                   // escaped key, value cut
	f.Add(`result: {"api key":"opaque123","api\/key":"opaque456"} done`)       // separators in keys
	f.Add(`password="`)                                                        // removed a sentinel before
	f.Add(`secret='`)
	f.Add(`{"credentials":[`)

	const (
		plantedSk   = "sk-plantedFuzzSecret1234567890abcdef"
		plantedTvly = "tvly-plantedFuzzSecret1234567890abcd"
		// Not the AWS documentation example key: seeds and corpus entries
		// spell that one out, and the input guard below would skip them.
		plantedAKIA    = "AKIAPLANTEDFUZZKEY12"
		plantedBearer  = "plantedBearerToken1234567890"
		plantedJSON    = "plantedJsonApiKey9876543210"
		plantedEscaped = "plantedEscapedKeyValue9876543210"
		plantedCounter = "plantedCounterNameValue9876543210"
		plantedNested  = "plantedNestedCredential9876543210"
		sentinelStart  = "\n<<<PLANTED_START>>>\n"
		sentinelEnd    = "\n<<<PLANTED_END>>>\n"
	)
	planted := []string{plantedSk, plantedTvly, plantedAKIA, plantedBearer, plantedJSON, plantedEscaped, plantedCounter}
	plantedBlock := fmt.Sprintf(
		"%s | %s | %s | Authorization: Bearer %s | {\"api_key\":%q} | {\"pass%s0077ord\":%q} | max_tokens=%s",
		plantedSk, plantedTvly, plantedAKIA, plantedBearer, plantedJSON, bsU, plantedEscaped, plantedCounter,
	)
	// Positive control: each secret is in the unredacted block exactly once,
	// so "not found" below can only mean "redacted".
	for _, secret := range planted {
		if strings.Count(plantedBlock, secret) != 1 {
			f.Fatalf("planted secret %q is not in the planted block exactly once", secret)
		}
	}
	assertNoPlanted := func(t *testing.T, where, text string) {
		t.Helper()
		for _, secret := range planted {
			if strings.Contains(text, secret) {
				t.Fatalf("planted secret %q survived in %s: %q", secret, where, text)
			}
		}
	}

	// Diagnostic text with no credential and no PII in it.
	const diagnostics = " status=200 duration_ms=42 max_tokens=4096 llm.tokens.input=1200 model=test-model"

	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 16384 {
			input = input[:16384]
		}
		// The whole-output check needs the secrets to come from the planted
		// block only. An input that spells one out itself is not a failure
		// of the redactor (glued to a word, a key no longer matches).
		for _, secret := range append(planted, plantedNested) {
			if strings.Contains(input, secret) {
				t.Skip("input contains a planted secret")
			}
		}

		// 1. Direct string redaction and idempotence.
		first := redactCredentialString(input)
		second := redactCredentialString(first)
		if first != second {
			t.Fatalf("redactCredentialString is not idempotent:\ninput:  %q\nfirst:  %q\nsecond: %q", input, first, second)
		}

		// 2. Combined credential + PII text redaction idempotence.
		textFirst := RedactText(input)
		textSecond := RedactText(textFirst)
		if textFirst != textSecond {
			t.Fatalf("RedactText is not idempotent:\ninput:  %q\nfirst:  %q\nsecond: %q", input, textFirst, textSecond)
		}

		// Exercise the window path with a nested value visible in the control
		// and a document extending beyond the redaction window.
		context := input
		if len(context) > 12 {
			context = context[:12]
		}
		contextJSON, err := json.Marshal(context)
		if err != nil {
			t.Fatal(err)
		}
		nestedPrefix := `tool: {"context":` + string(contextJSON) +
			`,"credentials":{"meta":{"v":1},"value":"` + plantedNested + `","padding":"`
		nested := nestedPrefix + strings.Repeat("x", 5000) + `"}}`
		if !strings.Contains(TruncateContent(nested), plantedNested) {
			t.Fatal("planted nested credential is not visible in the unredacted control")
		}
		if got := RedactPreview(nested); strings.Contains(got, plantedNested) {
			t.Fatalf("nested credential survived RedactPreview: %q", got)
		}
		if got := RedactText(nestedPrefix + `"}}`); strings.Contains(got, plantedNested) {
			t.Fatalf("nested credential survived RedactText: %q", got)
		}

		// 3. Planted secrets must not survive anywhere in the output, whatever
		// the input around them does to the sentinels.
		composite := input + sentinelStart + plantedBlock + sentinelEnd + input
		assertNoPlanted(t, "redactCredentialString", redactCredentialString(composite))
		assertNoPlanted(t, "RedactText", RedactText(composite))
		assertNoPlanted(t, "RedactWindow", RedactWindow(composite))

		// 4. Diagnostics survive. The run of consonants is derived from the
		// input, so its length and content vary; consonants alone cannot
		// spell a credential name or a PII pattern.
		benign := "request_id=" + consonants(input) + diagnostics
		if got := RedactText(benign); got != benign {
			t.Fatalf("diagnostic text was changed:\n in: %q\nout: %q", benign, got)
		}
		mixed := RedactText(benign + sentinelStart + plantedBlock)
		assertNoPlanted(t, "RedactText of diagnostics and secrets", mixed)
		if !strings.HasPrefix(mixed, benign+sentinelStart) {
			t.Fatalf("diagnostic text next to secrets was changed:\n in: %q\nout: %q", benign, mixed)
		}

		// 5. Span-level redaction over structured values must not panic, must
		// not leak a planted copy anywhere in the span, and must keep the
		// counters and plain values.
		sp := &Span{
			Name:    "agent.tool_execution",
			TraceID: "t1",
			SpanID:  "s1",
			Attributes: map[string]interface{}{
				"input.value": composite,
				"slice":       []string{input, plantedSk},
				"nested": map[string]interface{}{
					"api_key":    plantedJSON,
					"max_tokens": plantedCounter,
					"note":       input,
				},
				"read_tokens":      plantedCounter,
				"llm.tokens.input": 1200,
				"tool.name":        "http_request",
			},
			Events: []Event{{Name: "tool.result", Attributes: map[string]interface{}{
				"body":          composite,
				"write_tokens":  plantedCounter,
				"output_tokens": 85,
			}}},
			Status: Status{Code: StatusError, Message: "failed with " + plantedSk + sentinelStart + input},
		}
		redactedSpan := RedactSpan(sp, PrivacyConfig{RedactCredentials: true, RedactPII: true})
		assertNoPlanted(t, "RedactSpan", fmt.Sprintf("%v | %v | %v", redactedSpan.Attributes, redactedSpan.Events, redactedSpan.Status))
		if nested, ok := redactedSpan.Attributes["nested"].(map[string]interface{}); ok {
			if fmt.Sprint(nested["api_key"]) != RedactedValue {
				t.Fatalf("planted nested api_key = %v, want %s", nested["api_key"], RedactedValue)
			}
		} else {
			t.Fatalf("nested attribute was dropped: %v", redactedSpan.Attributes)
		}
		if redactedSpan.Attributes["llm.tokens.input"] != 1200 || redactedSpan.Attributes["tool.name"] != "http_request" ||
			redactedSpan.Events[0].Attributes["output_tokens"] != 85 {
			t.Fatalf("counters or plain attributes were dropped: %v %v", redactedSpan.Attributes, redactedSpan.Events)
		}
	})
}

// consonants maps the first bytes of s to a run of consonants, two per byte.
func consonants(s string) string {
	const letters = "bcdfghjklmnpqrst"
	if len(s) > 48 {
		s = s[:48]
	}
	out := make([]byte, 0, 2*len(s))
	for i := 0; i < len(s); i++ {
		out = append(out, letters[s[i]>>4], letters[s[i]&0x0f])
	}
	return string(out)
}
