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
package agent

import (
	"encoding/json"
	"fmt"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// Attributes of an agent.tool_execution span. input.value and output.value
// are the OpenInference names a trace viewer shows as the step's input and
// output; gen_ai.* are the OTel GenAI names for a tool execution.
const (
	attrToolInputValue    = "input.value"
	attrToolInputMimeType = "input.mime_type"
	attrToolOutputValue   = "output.value"
	attrGenAIOperation    = "gen_ai.operation.name"
	attrGenAIToolCallID   = "gen_ai.tool.call.id"
	genAIOpExecuteTool    = "execute_tool"
	mimeTypeJSON          = "application/json"

	// eventToolPreviewOmitted is recorded when a tool preview is left out
	// because its value cannot be encoded as JSON. Its attributes name the
	// attribute, never the content.
	eventToolPreviewOmitted = "tool.preview.omitted"
)

// redactToolPreview builds every content preview on tool spans: credentials
// and PII are removed, then the text is bounded, and it reports whether the
// preview holds the whole value. Tests replace it to count preview work.
var redactToolPreview = observability.RedactPreviewWhole //nolint:gochecknoglobals

// setToolSpanInput records the call on an agent.tool_execution span: the tool
// name, the OTel GenAI operation and call ID, and the arguments as canonical
// JSON in input.value, redacted and bounded. input.mime_type is set only when
// the redacted arguments are whole and valid JSON, since a truncated or
// partly replaced document is not JSON. The preview is not built for a span
// that is not recorded.
func setToolSpanInput(span *observability.Span, call ToolCall) {
	span.SetAttribute(observability.AttrToolName, call.Name)
	span.SetAttribute(attrGenAIOperation, genAIOpExecuteTool)
	if call.ID != "" {
		span.SetAttribute(attrGenAIToolCallID, call.ID)
	}
	if !span.IsRecording() {
		return
	}
	args := call.Input
	if args == nil {
		args = map[string]interface{}{}
	}
	// encoding/json sorts map keys, so the encoding is canonical.
	raw, err := json.Marshal(args)
	if err != nil {
		omitToolPreview(span, attrToolInputValue)
		return
	}
	in, whole := redactToolPreview(string(raw))
	span.SetAttribute(attrToolInputValue, in)
	if whole && json.Valid([]byte(in)) {
		span.SetAttribute(attrToolInputMimeType, mimeTypeJSON)
	}
}

// recordToolSpanOutcome records a settled call's outcome on its tool span:
// the error, success as a bool, execution_time_ms as an integer, and the
// result preview as output.value (see toolOutputPreview). It does not end the
// span.
func recordToolSpanOutcome(span *observability.Span, result *shuttle.Result, err error) {
	if err != nil {
		span.RecordError(err)
	} else if result != nil && !result.Success && result.Error != nil {
		span.RecordError(fmt.Errorf("%s: %s", result.Error.Code, result.Error.Message))
		span.SetAttribute("error.code", result.Error.Code)
		span.SetAttribute("error.message", result.Error.Message)
	}
	span.SetAttribute("success", err == nil && (result == nil || result.Success))
	if result != nil {
		span.SetAttribute("execution_time_ms", result.ExecutionTimeMs)
	}
	if !span.IsRecording() {
		return
	}
	out, ok := toolOutputPreview(result, err)
	switch {
	case !ok:
		omitToolPreview(span, attrToolOutputValue)
	case out != "":
		span.SetAttribute(attrToolOutputValue, out)
	}
}

// toolOutputPreview renders a settled call for its span's output.value,
// redacted and bounded: "error: <message>" for a Go error, "error: <code>:
// <message>" for a structured tool failure, else the result data (a string as
// it is, anything else as JSON). A failure without a structured error shows
// its data; no code is invented. It returns "" with ok true when there is
// nothing to show (no result, or no data), and ok false when the data cannot
// be encoded as JSON: the preview is then left out rather than filled with Go
// formatting of the raw value.
func toolOutputPreview(result *shuttle.Result, err error) (preview string, ok bool) {
	var raw string
	switch {
	case err != nil:
		raw = "error: " + err.Error()
	case result == nil:
		return "", true
	case !result.Success && result.Error != nil:
		raw = "error: " + result.Error.Code + ": " + result.Error.Message
	case result.Data == nil:
		return "", true
	default:
		if s, isString := result.Data.(string); isString {
			raw = s
		} else {
			b, mErr := json.Marshal(result.Data)
			if mErr != nil {
				return "", false
			}
			raw = string(b)
		}
	}
	preview, _ = redactToolPreview(raw)
	return preview, true
}

// omitToolPreview reports a tool preview left out because its value cannot be
// encoded as JSON. The event names the attribute only.
func omitToolPreview(span *observability.Span, attribute string) {
	span.AddEvent(eventToolPreviewOmitted, map[string]interface{}{
		"attribute": attribute,
		"reason":    "value is not JSON-serializable",
	})
}
