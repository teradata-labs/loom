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
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Regression tests for the independent review of be024048 on #698: the
// quadratic parenthesis suffix, the name-only token-counter exemption, and
// JSON keys written with escapes.

// scalingBytes is the smaller input of a scaling check; the larger is four
// times as long. Both must be long enough that every pattern runs on the same
// regexp engine: Go's regexp uses a faster backtracker on short inputs, so a
// 4 KB and a 16 KB input can differ by far more than four times without any
// quadratic behaviour (this made the earlier 4 KB / 16 KB check fail on a
// host where the first size took the fast path).
const scalingBytes = 32 << 10

// scalingTimerFloor is the smallest duration a scaling check trusts. The
// monotonic clock on Windows can advance in steps of about 16 ms, so a shorter
// run can read as zero.
const scalingTimerFloor = 20 * time.Millisecond

// assertRedactTextLinear checks that RedactText on gen(4n) takes less than
// eight times as long as on gen(n); a quadratic path takes about sixteen
// times as long. It compares scaling, not a fixed time, so it holds under
// -race and on slow hosts. A check that fails is measured again, twice, so
// one scheduling pause does not fail the test.
func assertRedactTextLinear(t *testing.T, name string, gen func(n int) string) {
	t.Helper()
	small, large := gen(scalingBytes), gen(4*scalingBytes)
	var ds, dl time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		start := time.Now()
		RedactText(small)
		ds = time.Since(start)
		start = time.Now()
		RedactText(large)
		dl = time.Since(start)
		if dl <= 8*max(ds, scalingTimerFloor) {
			return
		}
	}
	t.Errorf("RedactText on %s: %d bytes took %v, %d bytes took %v (more than 8x)",
		name, len(small), ds, len(large), dl)
}

// allocatedBytes returns the bytes allocated while f runs. The test must not
// run in parallel with others.
func allocatedBytes(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestRedactTextUnbalancedParensIsLinear covers finding 1: the suffix of
// unbalanced closing parentheses was built one ")" at a time, so
// "password=test" followed by 100,000 ")" took 1.7 s and allocated about
// 10 GB on the span-end path.
func TestRedactTextUnbalancedParensIsLinear(t *testing.T) {
	gen := func(n int) string { return "password=test" + strings.Repeat(")", n) }
	assertRedactTextLinear(t, `"password=test" + n*")"`, gen)

	const n = 100_000
	in := gen(n)
	var out string
	alloc := allocatedBytes(func() { out = RedactText(in) })
	// A linear pass allocates a few copies of the input. The quadratic
	// suffix allocated n*n/2 bytes for each of two passes.
	if limit := uint64(64 << 20); alloc > limit {
		t.Errorf("RedactText allocated %d MB for a %d-byte input, want less than %d MB", alloc>>20, len(in), limit>>20)
	}
	if want := "password=" + RedactedValue + strings.Repeat(")", n); out != want {
		t.Errorf("output changed: got %d bytes starting %q, want %d bytes starting %q", len(out), out[:40], len(want), want[:40])
	}
}

// referenceAssignmentSuffix is the loop redactAssignmentValue used before
// finding 1 was fixed. It is kept here as the specification of which closing
// parentheses belong to the surrounding call.
func referenceAssignmentSuffix(val string) string {
	suffix := ""
	openParens := strings.Count(val, "(")
	closeParens := strings.Count(val, ")")
	for closeParens > openParens && strings.HasSuffix(val, ")") {
		val = val[:len(val)-1]
		suffix += ")"
		closeParens--
	}
	return suffix
}

// TestRedactAssignmentValueKeepsCallParens checks that the linear suffix keeps
// exactly the parentheses the earlier loop kept, for balanced and unbalanced
// values.
func TestRedactAssignmentValueKeepsCallParens(t *testing.T) {
	for in, want := range map[string]string{
		"connect(password=hunter2)":         "connect(password=" + RedactedValue + ")",
		"f(g(password=ab(cd)))":             "f(g(password=" + RedactedValue + "))",
		"password=x)))":                     "password=" + RedactedValue + ")))",
		"password=((x)))":                   "password=" + RedactedValue + ")",
		"password=a)b":                      "password=" + RedactedValue,
		"password=(ab":                      "password=" + RedactedValue,
		"password=)":                        "password=" + RedactedValue + ")",
		`connect(user="dbc", password="p")`: `connect(user="dbc", password="` + RedactedValue + `")`,
	} {
		if got := redactCredentialString(in); got != want {
			t.Errorf("redactCredentialString(%q) = %q, want %q", in, got, want)
		}
	}
	// Every value of up to seven characters over "(", ")" and "x".
	const alphabet = "()x"
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		if prefix != "" {
			want := "k=" + RedactedValue + referenceAssignmentSuffix(prefix)
			if got := redactAssignmentValue("k", "=", prefix); got != want {
				t.Fatalf("redactAssignmentValue(%q) = %q, want %q", prefix, got, want)
			}
		}
		if depth == 0 {
			return
		}
		for i := 0; i < len(alphabet); i++ {
			walk(prefix+alphabet[i:i+1], depth-1)
		}
	}
	walk("", 7)
}

// TestRedactTextPathologicalInputsScaleLinearly runs the scaling check over
// input shapes that repeat one construct the redactor scans for. Redaction
// runs synchronously when a span ends, so none of them may be quadratic. The
// shapes are the ones the scans changed for this review read: assignments
// with parentheses, counter names, keys with escapes or separators, and
// nested credential containers.
func TestRedactTextPathologicalInputsScaleLinearly(t *testing.T) {
	if testing.Short() {
		// About half a minute under -race. The two paths that were
		// quadratic keep their own tests, which always run.
		t.Skip("scaling sweep skipped in short mode")
	}
	repeat := func(unit string) func(int) string {
		return func(n int) string { return strings.Repeat(unit, n/len(unit)+1) }
	}
	for name, gen := range map[string]func(int) string{
		"credential assignments":      repeat("password=x) "),
		"token counter name chain":    repeat("max_tokens="),
		"unclosed credential objects": repeat(`{"password":`),
		"escaped-key pairs":           repeat(`"pass\u0077ord":"v",`),
		"string-escaped pairs":        repeat(`\"pass\\u0077ord\":\"v\",`),
		"keys with separators":        repeat(`"a b/c:d":1,`),
		// In text, so that both sizes take the pattern path: as a bare
		// document, the larger one is nested deeper than encoding/json
		// decodes (10,000 levels) and the two sizes would take different
		// paths.
		"closed nested credential map": func(n int) string {
			return "result: " + strings.Repeat(`{"password":`, n/12) + "1" + strings.Repeat("}", n/12)
		},
	} {
		assertRedactTextLinear(t, name, gen)
	}
}

// TestTokenCounterExemptionNeedsCount covers finding 2: a token-counter name
// exempted its value from credential filtering whatever the value was, so
// {"max_tokens":"<secret>"} was exported unchanged by every path. The
// exemption now needs a whole number. Each path is checked with a secret (must
// go) and with a count (must stay).
func TestTokenCounterExemptionNeedsCount(t *testing.T) {
	const secret = "opaqueSecretValue"
	cfg := PrivacyConfig{RedactCredentials: true, RedactPII: true}
	for _, k := range []string{"read_tokens", "write_tokens", "max_tokens", "input_tokens", "token_count", "llm.tokens.input", "tokens"} {
		t.Run(k, func(t *testing.T) {
			// OTLP span and event attributes, and a nested attribute value.
			span := &Span{
				Attributes: map[string]interface{}{
					k:            secret,
					"count." + k: 4096,
					"usage." + k: "4096",
					"input.value": map[string]interface{}{
						k:       secret,
						"usage": map[string]interface{}{k: 4096},
					},
				},
				Events: []Event{{Attributes: map[string]interface{}{k: secret, "count." + k: int64(7)}}},
			}
			out := RedactSpan(span, cfg)
			if dump := fmt.Sprintf("%v %v", out.Attributes, out.Events); strings.Contains(dump, secret) {
				t.Errorf("secret under %q exported: %s", k, dump)
			}
			if out.Attributes["count."+k] != 4096 || out.Attributes["usage."+k] != "4096" || out.Events[0].Attributes["count."+k] != int64(7) {
				t.Errorf("count under %q dropped: %v %v", k, out.Attributes, out.Events)
			}
			nested, _ := out.Attributes["input.value"].(map[string]interface{})
			usage, _ := nested["usage"].(map[string]interface{})
			if fmt.Sprint(usage[k]) != "4096" {
				t.Errorf("nested count under %q dropped: %v", k, out.Attributes["input.value"])
			}

			// Text: a complete document, JSON embedded in text, JSON escaped
			// inside a string, assignments, an object value, and a value cut
			// by a preview window.
			for _, in := range []string{
				`{"` + k + `":"` + secret + `"}`,
				`result: {"` + k + `":"` + secret + `"} done`,
				`"{\"` + k + `\":\"` + secret + `\"}"`,
				k + "=" + secret,
				k + ": " + secret + " next=1",
				`{"` + k + `":{"v":"` + secret + `"}}`,
				`result: {"` + k + `":["` + secret + `"]} done`,
				`{"a":1,"` + k + `":"` + secret,
			} {
				if got := RedactText(in); strings.Contains(got, secret) {
					t.Errorf("RedactText(%q) = %q: secret kept", in, got)
				}
			}
			for _, in := range []string{
				`{"` + k + `":4096}`,
				`result: {"` + k + `":4096} done`,
				`"{\"` + k + `\":4096,\"n\":\"4096\"}"`,
				`"{\"` + k + `\":\"4096\"}"`,
				k + "=4096",
				k + ": 4096 next=1",
				`{"a":1,"` + k + `":"409`,
			} {
				if got := RedactText(in); got != in {
					t.Errorf("RedactText(%q) = %q: a count must be kept", in, got)
				}
			}
		})
	}
	// The limit stated on isCredentialPair: a numeric credential under a
	// counter name cannot be told apart from a count.
	if in := `{"max_tokens":123456}`; RedactText(in) != in {
		t.Errorf("a number under a counter name is kept: %q", RedactText(in))
	}
}

// TestRedactTextEscapedJSONKeys covers finding 4: a key written with JSON
// escapes was decoded and redacted in a complete document, and exported when
// the same document was embedded in text, escaped inside a string, or cut by
// a preview window, because the text patterns accepted name characters only.
func TestRedactTextEscapedJSONKeys(t *testing.T) {
	const v = "opaquevalue"
	for name, in := range map[string]string{
		"complete document":           `{"pass\u0077ord":"` + v + `"}`,
		"nested document":             `{"a":{"b":[{"pass\u0077ord":"` + v + `"}]}}`,
		"embedded in text":            `result: {"pass\u0077ord":"` + v + `"} done`,
		"embedded, upper-case hex":    `result: {"\u0050ASSWORD":"` + v + `"} done`,
		"embedded, first character":   `result: {"\u0070assword":"` + v + `"} done`,
		"embedded, every character":   `result: {"\u0074\u006f\u006b\u0065\u006e":"` + v + `"} done`,
		"embedded, object value":      `result: {"pass\u0077ord":{"v":"` + v + `"}} done`,
		"embedded, array value":       `result: {"pass\u0077ord":["` + v + `"]} done`,
		"escaped inside a string":     `"{\"pass\\u0077ord\":\"` + v + `\"}"`,
		"escaped JSON in text":        `tool said {\"pass\\u0077ord\":\"` + v + `\"} ok`,
		"escaped JSON, object value":  `tool said {\"pass\\u0077ord\":{\"v\":\"` + v + `\"}} ok`,
		"incomplete string value":     `{"a":1,"pass\u0077ord":"` + v,
		"incomplete object value":     `{"a":1,"pass\u0077ord":{"x":"` + v,
		"incomplete escaped JSON":     `"{\"a\":1,\"pass\\u0077ord\":\"` + v,
		"key with a space":            `result: {"api key":"` + v + `"} done`,
		"key with a slash":            `result: {"api/key":"` + v + `"} done`,
		"key with an escaped slash":   `result: {"api\/key":"` + v + `"} done`,
		"key with a colon":            `result: {"api:key":"` + v + `"} done`,
		"key with an escaped space":   `result: {"api\u0020key":"` + v + `"} done`,
		"unbalanced quote before key": `she said "ok, pass\u0077ord": "` + v + `" then`,
	} {
		t.Run(name, func(t *testing.T) {
			got := RedactText(in)
			if strings.Contains(got, v) {
				t.Errorf("RedactText(%q) = %q: credential kept", in, got)
			}
			if !strings.Contains(got, RedactedValue) {
				t.Errorf("RedactText(%q) = %q: no redaction marker", in, got)
			}
			if again := RedactText(got); again != got {
				t.Errorf("not idempotent: %q then %q", got, again)
			}
		})
	}

	// A scalar under an escaped key, plain and escaped inside a string.
	for _, in := range []string{
		`result: {"pass\u0077ord":12345678} done`,
		`"{\"pass\\u0077ord\":12345678}"`,
		`"{\"password\":12345678}"`,
	} {
		if got := RedactText(in); strings.Contains(got, "12345678") {
			t.Errorf("RedactText(%q) = %q: numeric credential kept", in, got)
		}
	}

	// Both paths decide on the decoded name, so an escape that does not
	// spell a credential changes nothing.
	for _, in := range []string{
		`result: {"key\u0077ord":"visible","\u0070ath":"/tmp/x"} done`,
		`{"key\u0077ord":"visible"}`,
		`"{\"key\\u0077ord\":\"visible\"}"`,
		`result: {"content type":"text/plain","a/b":1,"t:1":"x"} done`,
	} {
		if got := RedactText(in); got != in {
			t.Errorf("RedactText(%q) = %q: a non-credential key was changed", in, got)
		}
	}

	// The value is cut by the redaction window: the unterminated-value rule
	// must recognize the escaped key too, and the preview stays bounded.
	in := `{"p":"x","pass\u0077ord":"` + strings.Repeat("S3cr3t", 2000) + `"}`
	got := RedactPreview(in)
	if strings.Contains(got, "S3cr3t") {
		t.Errorf("RedactPreview kept a credential cut by the window: %q", got)
	}
	if n := len([]rune(got)); n > DefaultMaxContentLength+1 {
		t.Errorf("preview has %d runes, want at most %d", n, DefaultMaxContentLength+1)
	}
}

func TestDecodeJSONKey(t *testing.T) {
	for in, want := range map[string]string{
		"password":                       "password",
		`pass\u0077ord`:                  "password",
		`pass\\u0077ord`:                 "password",
		`pass\\\\u0077ord`:               "password",
		`\u0050ASSWORD`:                  "PASSWORD",
		`api\/key`:                       "api/key",
		`api\\/key`:                      "api/key",
		`\u0074\u006F\u006b\u0065\u006E`: "token",
		`trailing\`:                      `trailing\`,
		`bad\u00zz`:                      `bad\u00zz`,
		`short\u00`:                      `short\u00`,
	} {
		if got := decodeJSONKey(in); got != want {
			t.Errorf("decodeJSONKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRedactTextKeepsDiagnostics is the negative control for the tests above:
// a redactor that removed everything would pass every "secret is gone" check.
// Text that holds no credential and no PII must come back unchanged.
func TestRedactTextKeepsDiagnostics(t *testing.T) {
	for _, in := range []string{
		"request_id=req-7f3a status=200 duration_ms=42 retries=3",
		`{"model":"claude-sonnet","max_tokens":4096,"temperature":0.2,"stop_reason":"end_turn"}`,
		"llm.tokens.input=1200 llm.tokens.output=85 total_tokens=1285",
		"tool file_read returned 3 rows in 12ms (cache hit)",
		"error: connect: dial tcp 10.0.0.5:5432: connection refused",
		"SELECT name, city FROM customers WHERE region = 'EMEA' LIMIT 10",
		"https://host:8080/v1/items?page=2&limit=50",
		"call f(a, b) failed (see note) ))",
		`result: {"rows":[{"id":1,"name":"a"}],"truncated":false} done`,
		"turn 3: stop_reason=tool_use tool_calls=2 has_content=true",
	} {
		if got := RedactText(in); got != in {
			t.Errorf("RedactText(%q) = %q: diagnostic text was changed", in, got)
		}
	}

	// Secrets and diagnostics in one value: the secrets go, the rest stays.
	const in = `status=200 password=hunter2xyz max_tokens=4096 result: {"pass\u0077ord":"opaquevalue","rows":3} read_tokens=opaqueSecretValue duration_ms=42`
	const want = `status=200 password=[REDACTED] max_tokens=4096 result: {"pass\u0077ord":"[REDACTED]","rows":3} read_tokens=[REDACTED] duration_ms=42`
	if got := RedactText(in); got != want {
		t.Errorf("RedactText mixed value:\n got %q\nwant %q", got, want)
	}
}

// BenchmarkRedactText_UnbalancedParens reports time and allocation for
// finding 1 at three sizes. Linear scaling shows as a steady MB/s and a B/op
// that grows with the size, not with its square.
func BenchmarkRedactText_UnbalancedParens(b *testing.B) {
	for _, n := range []int{1_000, 10_000, 100_000} {
		in := "password=test" + strings.Repeat(")", n)
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				RedactText(in)
			}
		})
	}
}
