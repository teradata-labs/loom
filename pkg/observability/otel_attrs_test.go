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
	"errors"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
)

type attrTestStringer struct{ label string }

func (s attrTestStringer) String() string { return "stringer-" + s.label }

type attrTestPtrStringer struct{ label string }

func (s *attrTestPtrStringer) String() string { return "ptr-" + s.label }

// attrTestErrorStringer implements both interfaces; %v prints Error().
type attrTestErrorStringer struct{}

func (attrTestErrorStringer) Error() string  { return "error-text" }
func (attrTestErrorStringer) String() string { return "stringer-text" }

func TestToOTelAttrStringForms(t *testing.T) {
	when := time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)
	tests := []struct {
		name  string
		value interface{}
		want  string
	}{
		{"error", errors.New("boom"), "boom"},
		{"wrapped error", errors.Join(errors.New("a"), errors.New("b")), "a\nb"},
		{"value Stringer", attrTestStringer{label: "x"}, "stringer-x"},
		{"pointer Stringer", &attrTestPtrStringer{label: "y"}, "ptr-y"},
		{"error and Stringer uses Error", attrTestErrorStringer{}, "error-text"},
		{"time.Duration", 1500 * time.Millisecond, "1.5s"},
		// time.Time is a Stringer but defines MarshalJSON; it exports its
		// RFC 3339 JSON string without the JSON quotes.
		{"time.Time exports RFC 3339 unquoted", when, "2026-12-02T10:30:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attr, err := toOTelAttr("k", tt.value)
			if err != nil {
				t.Fatalf("toOTelAttr(%T) error: %v", tt.value, err)
			}
			if attr.Value.Type() != attribute.STRING {
				t.Fatalf("type = %v, want STRING", attr.Value.Type())
			}
			if got := attr.Value.AsString(); got != tt.want {
				t.Fatalf("value = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToOTelAttrStringFormPanicIsOmitted(t *testing.T) {
	var nilStringer *attrTestPtrStringer
	if _, err := toOTelAttr("k", nilStringer); err == nil {
		t.Fatal("toOTelAttr(nil *Stringer) error = nil, want error so the attribute is omitted")
	}
	if _, err := redactAttributeValue(nilStringer, PrivacyConfig{RedactCredentials: true}); err == nil {
		t.Fatal("redactAttributeValue(nil *Stringer) error = nil, want error so the attribute is omitted")
	}
}

func TestToOTelAttrCompositeStillJSON(t *testing.T) {
	attr, err := toOTelAttr("k", map[string]int{"a": 1})
	if err != nil {
		t.Fatalf("toOTelAttr(map) error: %v", err)
	}
	if got := attr.Value.AsString(); got != `{"a":1}` {
		t.Fatalf("value = %q, want %q", got, `{"a":1}`)
	}
}

// TestToOTelAttrStringSliceIsArray pins the documented format change: a
// []string exports as an OTLP string array, not one "%v" string.
func TestToOTelAttrStringSliceIsArray(t *testing.T) {
	attr, err := toOTelAttr("llm.tools.names", []string{"file_read", "graph_memory"})
	if err != nil {
		t.Fatalf("toOTelAttr([]string) error: %v", err)
	}
	if attr.Value.Type() != attribute.STRINGSLICE {
		t.Fatalf("type = %v, want STRINGSLICE", attr.Value.Type())
	}
	got := attr.Value.AsStringSlice()
	if len(got) != 2 || got[0] != "file_read" || got[1] != "graph_memory" {
		t.Fatalf("value = %q, want [file_read graph_memory]", got)
	}
}

func TestRedactAttributeValueStringSliceElements(t *testing.T) {
	cfg := PrivacyConfig{RedactCredentials: true}
	got, err := redactAttributeValue([]string{"ok", "password=hunter2"}, cfg)
	if err != nil {
		t.Fatalf("redactAttributeValue error: %v", err)
	}
	out, ok := got.([]string)
	if !ok || len(out) != 2 {
		t.Fatalf("got %#v, want []string of 2", got)
	}
	if out[0] != "ok" || strings.Contains(out[1], "hunter2") {
		t.Fatalf("got %q, want first kept and password redacted", out)
	}
}

func TestRedactAttributeValueStringForms(t *testing.T) {
	cfg := PrivacyConfig{RedactCredentials: true, RedactPII: true}
	tests := []struct {
		name  string
		value interface{}
		want  string
	}{
		{"error", errors.New("boom"), "boom"},
		{"Stringer", attrTestStringer{label: "x"}, "stringer-x"},
		{"time.Duration", 1500 * time.Millisecond, "1.5s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := redactAttributeValue(tt.value, cfg)
			if err != nil {
				t.Fatalf("redactAttributeValue(%T) error: %v", tt.value, err)
			}
			if got != tt.want {
				t.Fatalf("value = %#v, want %q", got, tt.want)
			}
		})
	}
}

func TestRedactAttributeValueRedactsStringForm(t *testing.T) {
	const secret = "S3cr3tValue123"
	cfg := PrivacyConfig{RedactCredentials: true, RedactPII: true}
	values := map[string]interface{}{
		"error":    errors.New("password=" + secret + " rejected for jane.doe@example.com"),
		"Stringer": attrTestStringer{label: "password=" + secret},
	}
	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			got, err := redactAttributeValue(value, cfg)
			if err != nil {
				t.Fatalf("redactAttributeValue error: %v", err)
			}
			s, ok := got.(string)
			if !ok {
				t.Fatalf("value type = %T, want string", got)
			}
			if strings.Contains(s, secret) {
				t.Fatalf("value %q still contains the secret", s)
			}
			if strings.Contains(s, "jane.doe@example.com") {
				t.Fatalf("value %q still contains the email", s)
			}
		})
	}
}

// TestToOTelAttrMarshalerMatchesRedactionPath checks that a JSON-string
// Marshaler exports the same text with and without privacy redaction.
func TestToOTelAttrMarshalerMatchesRedactionPath(t *testing.T) {
	when := time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)
	plain, err := toOTelAttr("k", when)
	if err != nil {
		t.Fatalf("toOTelAttr error: %v", err)
	}
	redacted := RedactSpan(&Span{Attributes: map[string]interface{}{"k": when}},
		PrivacyConfig{RedactCredentials: true, RedactPII: true})
	viaRedaction, err := toOTelAttr("k", redacted.Attributes["k"])
	if err != nil {
		t.Fatalf("toOTelAttr after RedactSpan error: %v", err)
	}
	if plain.Value.AsString() != viaRedaction.Value.AsString() {
		t.Fatalf("plain %q != redacted %q", plain.Value.AsString(), viaRedaction.Value.AsString())
	}
}

func TestRedactSpanThenToOTelAttrKeepsReadableErrors(t *testing.T) {
	span := &Span{Attributes: map[string]interface{}{
		"error.detail": errors.New("boom"),
		"latency":      250 * time.Millisecond,
	}}
	redacted := RedactSpan(span, PrivacyConfig{RedactCredentials: true, RedactPII: true})
	want := map[string]string{"error.detail": "boom", "latency": "250ms"}
	for key, w := range want {
		attr, err := toOTelAttr(key, redacted.Attributes[key])
		if err != nil {
			t.Fatalf("%s: toOTelAttr error: %v", key, err)
		}
		if got := attr.Value.AsString(); got != w {
			t.Fatalf("%s = %q, want %q", key, got, w)
		}
	}
}
