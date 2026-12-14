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
	"context"
	"strings"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// TestOTLPPayloadCarriesNoPlantedSecret checks redaction where it matters: in
// the bytes an OTLP receiver gets. Tests on RedactSpan inspect the Go value
// before it is translated and serialized; this one exports a span over
// OTLP/HTTP and searches the whole decompressed request body.
//
// The same span is exported twice. With privacy off, every planted secret must
// be in the body (the positive control: the secrets were planted, and the
// search finds them in protobuf bytes). With privacy on, none may be, and the
// diagnostic values must still be there (the negative control: an exporter
// that sent nothing would otherwise pass).
func TestOTLPPayloadCarriesNoPlantedSecret(t *testing.T) {
	for _, k := range []string{"OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS", "LOOM_OTLP_HEADERS"} {
		t.Setenv(k, "")
	}
	// Joined at run time so the escape stays an escape in this source file.
	const escapedW = "\\" + "u0077"

	secrets := map[string]string{
		"assignment":             "plantedAssignmentValue111",
		"bearer":                 "plantedBearerValue2222222222",
		"known key":              "sk-plantedKnownKeyValue3333333333",
		"escaped JSON key":       "plantedEscapedKeyValue444",
		"counter name on span":   "plantedCounterSpanValue555",
		"key with a space":       "plantedSpacedKeyValue666",
		"escaped JSON in event":  "plantedEventJSONValue777",
		"counter name on event":  "plantedCounterEventValue888",
		"status, parentheses":    "plantedStatusValue999",
		"counter name in text":   "plantedCounterTextValue000",
		"nested typed attribute": "plantedNestedTypedValue123",
	}
	diagnostics := []string{"http_request", "status=200 retries=3", "end_turn", "rows=3"}

	build := func() *Span {
		return &Span{
			Attributes: map[string]interface{}{
				"response.preview": "status=200 retries=3 password=" + secrets["assignment"] +
					" Authorization: Bearer " + secrets["bearer"] + " key " + secrets["known key"],
				"input.value": `result: {"pass` + escapedW + `ord":"` + secrets["escaped JSON key"] + `","rows=3":true} input_tokens=` +
					secrets["counter name in text"],
				"max_tokens": secrets["counter name on span"],
				"tool.args": map[string]interface{}{
					"config": map[string]string{"api key": secrets["key with a space"]},
					"usage":  map[string]interface{}{"read_tokens": secrets["nested typed attribute"], "write_tokens": 7},
				},
				"llm.tokens.input": 1234,
				"llm.stop_reason":  "end_turn",
				"tool.name":        "http_request",
			},
			Events: []Event{{
				Name:      "tool.result",
				Timestamp: time.Now(),
				Attributes: map[string]interface{}{
					"body":        `{\"access_token\":\"` + secrets["escaped JSON in event"] + `\"}`,
					"read_tokens": secrets["counter name on event"],
					"duration_ms": 42,
				},
			}},
			Status: Status{Code: StatusError, Message: "auth failed: connect(password=" + secrets["status, parentheses"] + "))) retry"},
		}
	}

	export := func(t *testing.T, privacy PrivacyConfig) []byte {
		t.Helper()
		rcv := newOTLPReceiver(t)
		tr, err := NewOTelTracer(OTelConfig{
			Endpoint:    rcv.srv.URL + "/v1/traces",
			ServiceName: "payload-redaction-test",
			Insecure:    true,
			Privacy:     privacy,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Shutdown(context.Background()) })

		_, span := tr.StartSpan(context.Background(), "agent.tool_execution")
		planted := build()
		span.Attributes, span.Events, span.Status = planted.Attributes, planted.Events, planted.Status
		tr.EndSpan(span)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := tr.Flush(ctx); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		select {
		case rec := <-rcv.first:
			if rec.err != nil {
				t.Fatalf("reading request body: %v", rec.err)
			}
			return rec.body
		case <-time.After(5 * time.Second):
			t.Fatal("receiver got no request after Flush")
			return nil
		}
	}

	raw := export(t, PrivacyConfig{})
	for name, secret := range secrets {
		if !bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("positive control: %s secret %q is not in the unredacted payload", name, secret)
		}
	}

	body := export(t, PrivacyConfig{RedactCredentials: true, RedactPII: true})
	for name, secret := range secrets {
		if bytes.Contains(body, []byte(secret)) {
			t.Errorf("%s: secret %q is in the serialized OTLP payload", name, secret)
		}
	}
	for _, want := range append(diagnostics, RedactedValue) {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("diagnostic value %q is missing from the serialized OTLP payload", want)
		}
	}

	// The payload still decodes, and the counters kept their numbers.
	var payload coltracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decoding OTLP payload: %v", err)
	}
	ints := map[int64]bool{}
	var status string
	for _, rs := range payload.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				status = s.GetStatus().GetMessage()
				for _, kv := range s.GetAttributes() {
					ints[kv.GetValue().GetIntValue()] = true
				}
				for _, ev := range s.GetEvents() {
					for _, kv := range ev.GetAttributes() {
						ints[kv.GetValue().GetIntValue()] = true
					}
				}
			}
		}
	}
	if !ints[1234] || !ints[42] {
		t.Errorf("token count 1234 or duration 42 is missing from the exported attributes: %v", ints)
	}
	if want := "auth failed: connect(password=" + RedactedValue + "))) retry"; status != want {
		t.Errorf("status message = %q, want %q", status, want)
	}
	if strings.Contains(status, secrets["status, parentheses"]) {
		t.Errorf("status message kept its secret: %q", status)
	}
}
