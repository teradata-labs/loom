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

package bedrock

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// What the client leaves out of a request to an OpenAI model is recorded, and
// the model is recognised under every form of id that carries its name.

const (
	arnFoundationGPT = "arn:aws:bedrock:us-east-1::foundation-model/openai.gpt-5.4"
	arnProfileGPT    = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.openai.gpt-5.4"
	// An application inference profile and a provisioned model are named by
	// an opaque id: nothing in the ARN says which model is behind it.
	arnApplicationProfile = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/5n2r8hy3x1qv"
	arnProvisionedModel   = "arn:aws:bedrock:us-east-1:123456789012:provisioned-model/9kd1m4tz7w0b"
)

// observedLogs replaces the global logger for the test and returns what is
// logged through it at level and above.
func observedLogs(t *testing.T, level zapcore.Level) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(level)
	previous := zap.L()
	zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(func() { zap.ReplaceGlobals(previous) })
	return logs
}

func spanEvents(span *observability.Span, name string) []map[string]interface{} {
	var found []map[string]interface{}
	for _, event := range span.Events {
		if event.Name == name {
			found = append(found, event.Attributes)
		}
	}
	return found
}

// An ARN that carries the model id is the model: no temperature, and no
// maxLength above the limit.
func TestAnARNThatNamesAnOpenAIModelIsSentWhatTheModelTakes(t *testing.T) {
	for _, model := range []string{arnFoundationGPT, arnProfileGPT} {
		cfg := (&Client{modelID: model, maxTokens: 32000, temperature: 0.7}).inferenceConfig()
		assert.Nil(t, cfg.Temperature, "%s was sent a temperature", model)

		got := maxLengths(converseSchemas(t, model, lengthLimitedTool())["write"], "", map[string]float64{})
		assert.Equal(t, map[string]float64{
			"/atLimit":          10000,
			"/small":            200,
			"/files/items/path": 4096,
			"/one/oneOf/1":      50,
		}, got, "%s was sent a maxLength above the limit", model)
	}
}

// An ARN that names no model cannot be recognised. Whatever is behind it is
// sent what every other model is sent.
func TestAnARNThatNamesNoModelIsSentWhatEveryOtherModelIs(t *testing.T) {
	for _, model := range []string{arnApplicationProfile, arnProvisionedModel} {
		cfg := (&Client{modelID: model, maxTokens: 32000, temperature: 0.7}).inferenceConfig()
		require.NotNil(t, cfg.Temperature, "%s: a configured temperature is sent", model)
		assert.InDelta(t, 0.7, float64(*cfg.Temperature), 1e-6)

		got := maxLengths(converseSchemas(t, model, lengthLimitedTool())["write"], "", map[string]float64{})
		assert.Equal(t, float64(51200), got["/over"], "%s: the schema is sent as it is", model)
	}
}

// The maxLength rule goes by the OpenAI id, so the open-weight gpt-oss models
// are under it with the GPT models.
func TestAGPTOSSModelIsSentNoMaxLengthAboveTheLimit(t *testing.T) {
	got := maxLengths(converseSchemas(t, temperatureTestGPTOSS, lengthLimitedTool())["write"], "", map[string]float64{})
	assert.Equal(t, map[string]float64{
		"/atLimit":          10000,
		"/small":            200,
		"/files/items/path": 4096,
		"/one/oneOf/1":      50,
	}, got)
}

// A maxLength left out is logged once per tool for the life of the client,
// and is on the span of every request it was left out of.
func TestAMaxLengthLeftOutIsLoggedOncePerToolAndOnEverySpan(t *testing.T) {
	logs := observedLogs(t, zap.InfoLevel)
	c := &Client{modelID: schemaLimitTestGPT}
	second := &mockTool{name: "note", description: "notes", schema: shuttle.NewObjectSchema("in",
		map[string]*shuttle.JSONSchema{"text": lengthLimited("over the limit", 20000)}, nil)}
	under := &mockTool{name: "label", description: "labels", schema: shuttle.NewObjectSchema("in",
		map[string]*shuttle.JSONSchema{"text": lengthLimited("under the limit", 200)}, nil)}

	var spans []*observability.Span
	for request := 0; request < 3; request++ {
		span := &observability.Span{}
		spans = append(spans, span)
		_, err := c.convertToolsToConverse(observability.ContextWithSpan(context.Background(), span),
			[]shuttle.Tool{lengthLimitedTool(), second, under}, nil)
		require.NoError(t, err)
	}

	require.Equal(t, 2, logs.Len(), "one line per tool that lost a maxLength, whatever the number of requests")
	byTool := map[string]map[string]interface{}{}
	for _, entry := range logs.All() {
		assert.Equal(t, zap.InfoLevel, entry.Level)
		fields := entry.ContextMap()
		byTool[fields["tool"].(string)] = fields
	}
	require.Contains(t, byTool, "write")
	require.Contains(t, byTool, "note")
	assert.EqualValues(t, 8, byTool["write"]["left_out"], "every maxLength above the limit in the tool is counted")
	assert.EqualValues(t, 1, byTool["note"]["left_out"])
	assert.EqualValues(t, 10000, byTool["write"]["limit"])
	assert.Equal(t, schemaLimitTestGPT, byTool["write"]["model"])

	for _, span := range spans {
		events := spanEvents(span, "llm.tool.schema.max_length_left_out")
		require.Len(t, events, 2, "each request's span says what was left out of it")
		assert.Equal(t, "write", events[0]["tool"])
		assert.Equal(t, 8, events[0]["left_out"])
		assert.Equal(t, "note", events[1]["tool"])
	}
}

// A model that is sent the schema as it is has nothing to record.
func TestNoMaxLengthLeftOutIsNotRecorded(t *testing.T) {
	logs := observedLogs(t, zap.DebugLevel)
	span := &observability.Span{}
	_, err := (&Client{modelID: schemaLimitTestNova}).convertToolsToConverse(
		observability.ContextWithSpan(context.Background(), span), []shuttle.Tool{lengthLimitedTool()}, nil)
	require.NoError(t, err)
	assert.Zero(t, logs.Len())
	assert.Empty(t, span.Events)
}

// A temperature somebody chose and the model refuses is logged once for the
// life of the client and is on the span of every request. 1.0 is what the
// server and the factory hand over when nobody chose one: it is not reported.
func TestATemperatureLeftOutIsLoggedOnceAndOnEverySpan(t *testing.T) {
	logs := observedLogs(t, zap.DebugLevel)
	c := &Client{modelID: temperatureTestGPT, temperature: 0.3}
	var spans []*observability.Span
	for request := 0; request < 3; request++ {
		span := &observability.Span{}
		spans = append(spans, span)
		c.noteTemperatureLeftOut(observability.ContextWithSpan(context.Background(), span))
	}
	require.Equal(t, 1, logs.Len(), "one line for the client, whatever the number of requests")
	entry := logs.All()[0]
	assert.Equal(t, zap.WarnLevel, entry.Level)
	assert.Equal(t, temperatureTestGPT, entry.ContextMap()["model"])
	assert.Equal(t, 0.3, entry.ContextMap()["temperature"])
	for _, span := range spans {
		events := spanEvents(span, "llm.temperature.left_out")
		require.Len(t, events, 1)
		assert.Equal(t, 0.3, events[0]["temperature"])
		assert.Equal(t, temperatureTestGPT, events[0]["model"])
	}
	// With no span on the context the line is still written once, and nothing fails.
	c.noteTemperatureLeftOut(context.Background())
	assert.Equal(t, 1, logs.Len())
}

func TestATemperatureThatIsSentOrWasNotChosenIsNotRecorded(t *testing.T) {
	for _, tc := range []struct {
		name        string
		model       string
		temperature float64
	}{
		{"a GPT model with none configured", temperatureTestGPT, 0},
		{"a GPT model at the server's default", temperatureTestGPT, 1.0},
		{"a gpt-oss model, which is sent it", temperatureTestGPTOSS, 0.3},
		{"another Converse model, which is sent it", temperatureTestNova, 0.3},
		{"an ARN that names no model, which is sent it", arnApplicationProfile, 0.3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := observedLogs(t, zap.DebugLevel)
			span := &observability.Span{}
			(&Client{modelID: tc.model, temperature: tc.temperature}).
				noteTemperatureLeftOut(observability.ContextWithSpan(context.Background(), span))
			assert.Zero(t, logs.Len())
			assert.Empty(t, span.Events)
		})
	}
}

// The exported constant is kept for code that names it. No client reads it:
// TestConstructorsFillNoTemperature holds that.
func TestTheOldDefaultTemperatureConstantStillBuilds(t *testing.T) {
	assert.Equal(t, 1.0, DefaultBedrockTemperature)
}
