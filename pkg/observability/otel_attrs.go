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
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// Target vocabularies. The OTel GenAI conventions are Development status, not
// Stable: recheck this revision before changing a gen_ai.* name or value.
//   - OTel GenAI registry, revision e6658f14c9d9ea0760825f029cb82e7673f48fab (2026-11-06):
//     https://github.com/open-telemetry/semantic-conventions-genai/tree/e6658f14c9d9ea0760825f029cb82e7673f48fab
//   - OpenInference semantic conventions (read by Arize Phoenix):
//     https://github.com/Arize-ai/openinference/blob/main/spec/semantic_conventions.md
//   - OTel Exceptions: https://opentelemetry.io/docs/specs/semconv/exceptions/
//   - OTel RPC (for MCP): https://opentelemetry.io/docs/specs/semconv/rpc/
//   - Opik reads gen_ai.prompt / gen_ai.completion for its Input/Output columns.

// loomToGenAI maps Loom attribute keys to OTel semantic convention keys on
// every span. Token and cost keys are not here: llmUsageToGenAI maps them on
// LLM spans only. A key in neither map and not in openInferencePassthrough is
// exported with a "loom." prefix, so no data is dropped.
//
// Agent-level turn totals (conversation.tokens.*, conversation.cost.usd,
// conversation.stop_reason) are deliberately not mapped: a backend that sums
// gen_ai.usage.* over a trace would count them on top of the llm.completion
// spans they aggregate. They export as loom.conversation.*.
//
//nolint:gochecknoglobals
var loomToGenAI = map[string]string{ // #nosec G101 -- keys and values are OTel attribute names (user.id among them), not credentials
	// LLM identity
	AttrLLMProvider: attrGenAISystem,
	AttrLLMModel:    "gen_ai.request.model",
	"llm.operation": "gen_ai.operation.name",

	// LLM request parameters
	AttrLLMTemperature: "gen_ai.request.temperature",
	AttrLLMMaxTokens:   "gen_ai.request.max_tokens",

	// Response metadata
	"llm.stop_reason": "gen_ai.response.finish_reasons",

	// Input/output text for Opik's columns; OpenInference input.value and
	// output.value are derived from the same keys.
	attrLoomMessagePreview:  "gen_ai.prompt",
	attrLoomResponsePreview: "gen_ai.completion",

	// Tool execution
	AttrToolName:    "gen_ai.tool.name",
	AttrMCPToolName: "gen_ai.tool.name",
	"mcp.tool.args": "gen_ai.tool.call.arguments",

	// MCP server identity (OTel RPC semconv)
	AttrMCPServerName:    "server.address",
	"mcp.server.version": "server.version",

	// Agent identity
	"agent_id":          "gen_ai.agent.id",
	ResourceAttrAgentID: "gen_ai.agent.id",

	// Error / exception semconv
	AttrErrorMessage: "exception.message",
	AttrErrorType:    "exception.type",
	AttrErrorStack:   "exception.stacktrace",

	// Session / user / trace: exported unprefixed so backends index them.
	AttrSessionID: AttrSessionID,
	AttrUserID:    AttrUserID,
	AttrTraceID:   AttrTraceID,
}

// llmUsageToGenAI maps Loom's per-call usage keys on LLM spans. On any other
// span these keys export as loom.*, so a backend summing gen_ai.usage.* over a
// trace counts each provider call once. llm.tokens.input and llm.tokens.total
// are not listed: exportAttributes normalizes them (see normalizedInputTokens).
var llmUsageToGenAI = map[string]string{ //nolint:gochecknoglobals
	attrLoomTokensOutput:     attrGenAIOutputTokens,
	attrLoomTokensCacheRead:  attrGenAICacheRead,
	attrLoomTokensCacheWrite: attrGenAICacheWrite,
	attrLoomCostUSD:          "gen_ai.usage.cost",
}

// loomAlsoExport lists Loom keys exported under a second key in addition to
// their primary one.
var loomAlsoExport = map[string]string{ //nolint:gochecknoglobals
	// gen_ai.system is the older name of gen_ai.provider.name. Both carry the
	// normalized provider value.
	AttrLLMProvider: "gen_ai.provider.name",
	// agent.name is the OpenInference key (passthrough); this is the GenAI key.
	"agent.name": "gen_ai.agent.name",
	// gen_ai.tool.name is primary; tool.name is the OpenInference key that
	// names a TOOL span's tool.
	AttrToolName: AttrToolName,
}

// openInferencePassthrough lists keys (exact, or prefixes ending in ".") that
// already have OpenInference or OTel names and export unchanged instead of
// being "loom."-prefixed. Loom's own llm.cost.usd is matched by
// llmUsageToGenAI first and never passes through.
var openInferencePassthrough = []string{ //nolint:gochecknoglobals
	"openinference.",
	"input.",
	"output.",
	"llm.token_count.",
	"llm.cost.",
	"llm.invocation_parameters",
	"llm.input_messages.",
	"llm.output_messages.",
	"llm.prompt_template.",
	"tool.parameters",
	"tool.description",
	"tool.id",
	"retrieval.documents.",
	"reranker.",
	"embedding.",
	"graph.node.",
	"agent.name",
	"metadata", // one JSON object string; metadata.* keys are Loom's own and stay prefixed
	"tag.tags",
	"gen_ai.",
}

// genAISystemNorm normalizes Loom provider names to the provider values of the
// pinned GenAI registry, exported as gen_ai.provider.name and gen_ai.system.
// anthropic, openai, ollama and mistral already match.
var genAISystemNorm = map[string]string{ //nolint:gochecknoglobals
	"bedrock":        "aws.bedrock",
	"bedrock-mantle": "aws.bedrock", // same service, second endpoint surface
	"azure-openai":   "azure.ai.openai",
	"gemini":         "gcp.gemini",
	"huggingface":    "hugging_face",
}

// OpenInference span kinds (openinference.span.kind).
const (
	oiKindLLM       = "LLM"
	oiKindAgent     = "AGENT"
	oiKindTool      = "TOOL"
	oiKindRetriever = "RETRIEVER"
	oiKindReranker  = "RERANKER"
	oiKindChain     = "CHAIN"
)

// openInferenceSpanKinds assigns an OpenInference span kind by exact Loom
// span name. Every other name is CHAIN. A non-empty openinference.span.kind
// attribute on the span takes precedence.
var openInferenceSpanKinds = map[string]string{ //nolint:gochecknoglobals
	SpanLLMCompletion: oiKindLLM,

	"agent.chat":                     oiKindAgent,
	"agent.chat_with_progress":       oiKindAgent,
	"agent.chat_with_content_blocks": oiKindAgent,
	"agent.conversation.resume":      oiKindAgent,

	"agent.tool_execution": oiKindTool,
	SpanToolExecute:        oiKindTool,
	"mcp.tools.call":       oiKindTool,

	"graph_memory.recall":          oiKindRetriever,
	"memory.search_messages":       oiKindRetriever,
	"memory.rerank_search_results": oiKindReranker,
}

const (
	loomAttrPrefix = "loom."

	attrGenAISystem       = "gen_ai.system"
	attrGenAIInputTokens  = "gen_ai.usage.input_tokens"             // #nosec G101 -- attribute key name, not a credential
	attrGenAIOutputTokens = "gen_ai.usage.output_tokens"            // #nosec G101 -- attribute key name, not a credential
	attrGenAITotalTokens  = "gen_ai.usage.total_tokens"             // #nosec G101 -- attribute key name, not a credential
	attrGenAICacheRead    = "gen_ai.usage.cache_read.input_tokens"  // #nosec G101 -- attribute key name, not a credential
	attrGenAICacheWrite   = "gen_ai.usage.cache_write.input_tokens" // #nosec G101 -- attribute key name, not a credential

	attrOpenInferenceKind = "openinference.span.kind"
	attrOIInputValue      = "input.value"
	attrOIOutputValue     = "output.value"
	attrOITokenPrompt     = "llm.token_count.prompt"                     // #nosec G101 -- attribute key name, not a credential
	attrOITokenCompletion = "llm.token_count.completion"                 // #nosec G101 -- attribute key name, not a credential
	attrOITokenTotal      = "llm.token_count.total"                      // #nosec G101 -- attribute key name, not a credential
	attrOITokenCacheRead  = "llm.token_count.prompt_details.cache_read"  // #nosec G101 -- attribute key name, not a credential
	attrOITokenCacheWrite = "llm.token_count.prompt_details.cache_write" // #nosec G101 -- attribute key name, not a credential
	attrOICostTotal       = "llm.cost.total"

	attrLoomTokensInput      = "llm.tokens.input"       // #nosec G101 -- attribute key name, not a credential
	attrLoomTokensOutput     = "llm.tokens.output"      // #nosec G101 -- attribute key name, not a credential
	attrLoomTokensTotal      = "llm.tokens.total"       // #nosec G101 -- attribute key name, not a credential
	attrLoomTokensCacheRead  = "llm.tokens.cache_read"  // #nosec G101 -- attribute key name, not a credential
	attrLoomTokensCacheWrite = "llm.tokens.cache_write" // #nosec G101 -- attribute key name, not a credential
	attrLoomCostUSD          = "llm.cost.usd"
	attrLoomMessagePreview   = "message.preview"
	attrLoomResponsePreview  = "response.preview"
)

// exportedAttr is one exported attribute and whether a span key set it under
// its exported name (direct), which wins over a mapped alias or a derived value.
type exportedAttr struct {
	kv     attribute.KeyValue
	direct bool
}

// attrExport collects a span's exported attributes, one per key.
type attrExport struct {
	out  map[string]exportedAttr
	errs []interface{}
}

// put records v under key. An existing direct value is never replaced; a
// direct value replaces a mapped one; between two mapped values the first
// (lexically first Loom key, since callers go in sorted order) is kept.
func (e *attrExport) put(key string, v interface{}, direct bool) {
	if prev, ok := e.out[key]; ok && (prev.direct || !direct) {
		return
	}
	kv, err := toOTelAttr(key, v)
	if err != nil {
		e.errs = append(e.errs, v)
		return
	}
	e.out[key] = exportedAttr{kv: kv, direct: direct}
}

// derive records v under key only if no span key exports there.
func (e *attrExport) derive(key string, v interface{}) {
	if _, ok := e.out[key]; ok {
		return
	}
	e.put(key, v, false)
}

// exportAttributes returns the OTel attributes exported for a Loom span, one
// per key and sorted by key, plus the values it could not convert (the caller
// reports them; they are omitted, never formatted with %v).
//
// Each Loom key exports under its OTel name, unchanged if it already has an
// OpenInference or OTel name, or "loom."-prefixed. When several keys export to
// one key, a key the span sets under that exact name wins over a mapped alias,
// then the lexically first Loom key. Derived OpenInference attributes
// (openInferenceAttrs) fill only keys the span does not export. The result
// does not depend on map iteration order.
func exportAttributes(spanName string, attrs map[string]interface{}) ([]attribute.KeyValue, []interface{}) {
	e := &attrExport{out: make(map[string]exportedAttr, len(attrs)+12)}
	kind := openInferenceKind(spanName, attrs)
	isLLM := kind == oiKindLLM

	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == attrOpenInferenceKind {
			continue // exported once below, from this value or the span name
		}
		v := attrs[k]
		if isLLM && (k == attrLoomTokensInput || k == attrLoomTokensTotal) {
			continue // normalized below
		}
		if k == AttrLLMProvider {
			v = normalizeGenAISystem(v)
		}
		otelKey, direct := exportKey(k, isLLM)
		e.put(otelKey, v, direct)
		if extra, ok := loomAlsoExport[k]; ok {
			e.put(extra, v, extra == k)
		}
	}

	e.derive(attrOpenInferenceKind, kind)
	if s, ok := attrs[attrLoomMessagePreview].(string); ok {
		e.derive(attrOIInputValue, s)
	}
	if s, ok := attrs[attrLoomResponsePreview].(string); ok {
		e.derive(attrOIOutputValue, s)
	}
	if isLLM {
		exportLLMUsage(e, attrs)
	}

	exportedKeys := make([]string, 0, len(e.out))
	for k := range e.out {
		exportedKeys = append(exportedKeys, k)
	}
	sort.Strings(exportedKeys)
	result := make([]attribute.KeyValue, 0, len(e.out))
	for _, k := range exportedKeys {
		result = append(result, e.out[k].kv)
	}
	return result, e.errs
}

// exportLLMUsage exports the token and cost attributes of an LLM span.
//
// gen_ai.usage.input_tokens is the prompt total including cached input, as the
// pinned GenAI registry defines it. It is exported only when it is known: an
// explicit gen_ai.usage.input_tokens, or llm.tokens.input normalized with the
// span's declared cache semantics. Otherwise llm.tokens.input exports as
// loom.llm.tokens.input and no input count is claimed. The same holds for
// gen_ai.usage.total_tokens (a compatibility key the registry does not define)
// and loom.llm.tokens.total.
//
// OpenInference counts: an explicit llm.token_count.* value wins for its key;
// otherwise prompt and completion come from an explicit gen_ai.usage.* value,
// then from the normalized Loom counters. A total is derived only when prompt
// and completion are both known, from the values just chosen, so only derived
// counts are guaranteed to equal the component arithmetic. Missing counts and
// cost are omitted, never exported as zero.
func exportLLMUsage(e *attrExport, attrs map[string]interface{}) {
	input, inputKnown := normalizedInputTokens(attrs)
	if inputKnown {
		e.derive(attrGenAIInputTokens, input)
	} else if raw, ok := attrs[attrLoomTokensInput]; ok {
		e.put(loomAttrPrefix+attrLoomTokensInput, raw, false)
	}

	genAIIn, genAIInKnown := attrInt64(attrs, attrGenAIInputTokens)
	if !genAIInKnown {
		genAIIn, genAIInKnown = input, inputKnown
	}
	genAIOut, genAIOutKnown := attrInt64(attrs, attrGenAIOutputTokens)
	if !genAIOutKnown {
		genAIOut, genAIOutKnown = attrInt64(attrs, attrLoomTokensOutput)
	}
	if genAIInKnown && genAIOutKnown {
		e.derive(attrGenAITotalTokens, genAIIn+genAIOut)
	} else if raw, ok := attrs[attrLoomTokensTotal]; ok {
		e.put(loomAttrPrefix+attrLoomTokensTotal, raw, false)
	}

	prompt, promptKnown := attrInt64(attrs, attrOITokenPrompt)
	if !promptKnown {
		prompt, promptKnown = genAIIn, genAIInKnown
		if promptKnown {
			e.derive(attrOITokenPrompt, prompt)
		}
	}
	completion, completionKnown := attrInt64(attrs, attrOITokenCompletion)
	if !completionKnown {
		completion, completionKnown = genAIOut, genAIOutKnown
		if completionKnown {
			e.derive(attrOITokenCompletion, completion)
		}
	}
	if promptKnown && completionKnown {
		e.derive(attrOITokenTotal, prompt+completion)
	}

	if n, ok := firstInt64(attrs, attrLoomTokensCacheRead, attrGenAICacheRead); ok {
		e.derive(attrOITokenCacheRead, n)
	}
	if n, ok := firstInt64(attrs, attrLoomTokensCacheWrite, attrGenAICacheWrite); ok {
		e.derive(attrOITokenCacheWrite, n)
	}
	if cost, ok := attrFloat64(attrs, attrLoomCostUSD); ok {
		e.derive(attrOICostTotal, cost)
	}
}

// normalizedInputTokens returns the span's prompt total including cached
// input, from llm.tokens.input and the semantics the span declares in
// AttrLLMTokensInputIncludesCache:
//   - true: llm.tokens.input already includes cached input; it is the total.
//   - false: llm.tokens.input excludes the cache buckets; the total adds each
//     bucket the span reports once. A bucket it does not report separated no
//     tokens from llm.tokens.input (the declaration's contract).
//
// With no declaration the semantics are unknown and the total is not known:
// they are never inferred from the numbers.
func normalizedInputTokens(attrs map[string]interface{}) (int64, bool) {
	input, ok := attrInt64(attrs, attrLoomTokensInput)
	if !ok {
		return 0, false
	}
	includesCache, declared := attrs[AttrLLMTokensInputIncludesCache].(bool)
	if !declared {
		return 0, false
	}
	if includesCache {
		return input, true
	}
	if n, ok := attrInt64(attrs, attrLoomTokensCacheRead); ok {
		input += n
	}
	if n, ok := attrInt64(attrs, attrLoomTokensCacheWrite); ok {
		input += n
	}
	return input, true
}

// openInferenceKind returns the span's OpenInference kind: a non-empty
// explicit openinference.span.kind, else the kind for its exact name, else
// CHAIN.
func openInferenceKind(spanName string, attrs map[string]interface{}) string {
	if explicit, ok := attrs[attrOpenInferenceKind].(string); ok && explicit != "" {
		return explicit
	}
	if kind, ok := openInferenceSpanKinds[spanName]; ok {
		return kind
	}
	return oiKindChain
}

// exportKey returns the key a Loom attribute exports under and whether that is
// the attribute's own name.
func exportKey(k string, isLLM bool) (string, bool) {
	if mapped, ok := loomToGenAI[k]; ok {
		return mapped, mapped == k
	}
	if mapped, ok := llmUsageToGenAI[k]; ok {
		if isLLM {
			return mapped, false
		}
		return loomAttrPrefix + k, false
	}
	if k == attrLoomTokensInput || k == attrLoomTokensTotal {
		return loomAttrPrefix + k, false // non-LLM span
	}
	if isPassthrough(k) || strings.HasPrefix(k, loomAttrPrefix) {
		return k, true
	}
	return loomAttrPrefix + k, false
}

func isPassthrough(key string) bool {
	for _, p := range openInferencePassthrough {
		if strings.HasSuffix(p, ".") {
			if strings.HasPrefix(key, p) {
				return true
			}
		} else if key == p {
			return true
		}
	}
	return false
}

func normalizeGenAISystem(v interface{}) interface{} {
	if s, ok := v.(string); ok {
		if norm, ok := genAISystemNorm[s]; ok {
			return norm
		}
	}
	return v
}

// attrInt64 returns an integer attribute. Floats are not counts and are
// rejected, so a malformed value is treated as missing, not truncated.
func attrInt64(attrs map[string]interface{}, key string) (int64, bool) {
	switch v := attrs[key].(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	default:
		return 0, false
	}
}

func firstInt64(attrs map[string]interface{}, keys ...string) (int64, bool) {
	for _, k := range keys {
		if n, ok := attrInt64(attrs, k); ok {
			return n, true
		}
	}
	return 0, false
}

func attrFloat64(attrs map[string]interface{}, key string) (float64, bool) {
	switch v := attrs[key].(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}

// toOTelAttr converts a value to a typed OTel attribute.KeyValue.
func toOTelAttr(key string, v interface{}) (attribute.KeyValue, error) {
	switch val := v.(type) {
	case string:
		return attribute.String(key, val), nil
	case int:
		return attribute.Int64(key, int64(val)), nil
	case int32:
		return attribute.Int64(key, int64(val)), nil
	case int64:
		return attribute.Int64(key, val), nil
	case float32:
		if _, err := marshalAttributeJSON(val); err != nil {
			return attribute.KeyValue{}, err
		}
		return attribute.Float64(key, float64(val)), nil
	case float64:
		if _, err := marshalAttributeJSON(val); err != nil {
			return attribute.KeyValue{}, err
		}
		return attribute.Float64(key, val), nil
	case bool:
		return attribute.Bool(key, val), nil
	case []string:
		return attribute.StringSlice(key, val), nil
	case []int:
		return attribute.IntSlice(key, val), nil
	case []int64:
		return attribute.Int64Slice(key, val), nil
	case []float64:
		if _, err := marshalAttributeJSON(val); err != nil {
			return attribute.KeyValue{}, err
		}
		return attribute.Float64Slice(key, val), nil
	case []bool:
		return attribute.BoolSlice(key, val), nil
	default:
		if s, ok, err := attributeStringForm(val); ok {
			if err != nil {
				return attribute.KeyValue{}, err
			}
			return attribute.String(key, s), nil
		}
		encoded, err := marshalAttributeJSON(val)
		if err != nil {
			return attribute.KeyValue{}, err
		}
		// A value whose JSON form is a string, such as time.Time, exports as
		// that string without the JSON quotes. The redaction path decodes the
		// JSON first, so this keeps both paths' output the same.
		var scalar string
		if len(encoded) > 0 && encoded[0] == '"' && json.Unmarshal(encoded, &scalar) == nil {
			return attribute.String(key, scalar), nil
		}
		return attribute.String(key, string(encoded)), nil
	}
}

// attributeStringForm returns the text of an error or fmt.Stringer value, the
// same text %v prints for it. These values are exported as that text and not
// as their JSON encoding: an error marshals as "{}" and a time.Duration as a
// nanosecond count. A type that defines its own JSON or text encoding, such as
// time.Time, keeps that encoding. ok is false for any value that does not use
// its string form. A method that panics, for example on a nil pointer
// receiver, returns an error so the caller omits the attribute.
func attributeStringForm(v interface{}) (s string, ok bool, err error) {
	switch v.(type) {
	case json.Marshaler, encoding.TextMarshaler:
		return "", false, nil
	}
	defer func() {
		if recover() != nil {
			s, ok, err = "", true, errors.New("attribute string method panicked")
		}
	}()
	switch val := v.(type) {
	case error:
		return val.Error(), true, nil
	case fmt.Stringer:
		return val.String(), true, nil
	default:
		return "", false, nil
	}
}

func marshalAttributeJSON(v interface{}) (encoded []byte, err error) {
	defer func() {
		if recover() != nil {
			encoded = nil
			err = errors.New("attribute JSON encoding panicked")
		}
	}()
	return json.Marshal(v)
}

// spanKindFor returns the OTel SpanKind for a given Loom span name.
// LLM, backend, and MCP spans are modelled as client calls (outbound I/O);
// everything else is internal.
func spanKindFor(name string) oteltrace.SpanKind {
	switch {
	case strings.HasPrefix(name, "llm."):
		return oteltrace.SpanKindClient
	case strings.HasPrefix(name, "backend."):
		return oteltrace.SpanKindClient
	case strings.HasPrefix(name, "mcp."):
		return oteltrace.SpanKindClient
	default:
		return oteltrace.SpanKindInternal
	}
}

// OpenInference keys, which Phoenix reads for its span kind and Input/Output
// columns. Spec: https://github.com/Arize-ai/openinference/blob/main/spec/semantic_conventions.md
const (
	oiSpanKind      = "openinference.span.kind"
	oiInputValue    = "input.value"
	oiInputMIME     = "input.mime_type"
	oiOutputValue   = "output.value"
	oiOutputMIME    = "output.mime_type"
	oiMIMETextPlain = "text/plain"
	// oiInputMessagesPrefix keys (llm.input_messages.<i>.message.*) are
	// exported unprefixed so Phoenix shows the full chat input.
	oiInputMessagesPrefix = "llm.input_messages."
)

// openInferenceKindFor returns the OpenInference span kind for a Loom span name.
func openInferenceKindFor(name string) string {
	switch {
	case strings.HasPrefix(name, "llm."):
		return "LLM"
	case name == "agent.tool_execution", strings.HasPrefix(name, "tool."), strings.HasPrefix(name, "mcp.tool"):
		return "TOOL"
	case strings.HasPrefix(name, "agent.chat"), name == "agent.conversation_loop":
		return "AGENT"
	default:
		return "CHAIN"
	}
}

// setOpenInferenceAttrs adds the OpenInference kind, input and output to an
// OTel span. Input and output come from the same previews that feed
// gen_ai.prompt and gen_ai.completion, so they are bounded and already redacted.
func setOpenInferenceAttrs(otelSpan oteltrace.Span, name string, attrs map[string]interface{}) {
	otelSpan.SetAttributes(attribute.String(oiSpanKind, openInferenceKindFor(name)))
	if in, ok := attrs["message.preview"].(string); ok && in != "" {
		otelSpan.SetAttributes(attribute.String(oiInputValue, in), attribute.String(oiInputMIME, oiMIMETextPlain))
	}
	if out, ok := attrs["response.preview"].(string); ok && out != "" {
		otelSpan.SetAttributes(attribute.String(oiOutputValue, out), attribute.String(oiOutputMIME, oiMIMETextPlain))
	}
}
