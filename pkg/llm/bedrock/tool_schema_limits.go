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
	"strings"

	"go.uber.org/zap"

	"github.com/teradata-labs/loom/pkg/observability"
)

// openAIMaxLength is the largest maxLength the OpenAI GPT models on Bedrock
// take in a tool's schema. A request whose tools carry a larger one is refused
// whole ("tools[2].parameters: 'maxLength' must not exceed 10000"), before the
// model reads a word of it.
const openAIMaxLength = 10000

// IsOpenAIModel reports whether a Bedrock model ID refers to an OpenAI model.
// It looks for "openai" in the id, so it holds for a plain id
// ("openai.gpt-5.4"), a cross-region inference profile ("us.openai.gpt-5.4")
// and an ARN that carries the id (a foundation-model ARN, or the ARN of a
// cross-region inference profile).
//
// An ARN that carries no model name is not recognised: an application
// inference profile (arn:aws:bedrock:…:application-inference-profile/<opaque-id>)
// or a provisioned model. IsAnthropicModel has the same limit. An OpenAI
// model behind one is sent what every other model is sent: a configured
// temperature, and its tools' schemas unchanged.
func IsOpenAIModel(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "openai")
}

// fitToolSchema makes a tool's schema one the model takes. For an OpenAI model
// a maxLength above the limit is left out, wherever in the schema it stands:
// the limit it stated is the tool's own to hold when it runs, and a smaller
// one would tell the model the tool takes less than it does. Every other model
// is sent the schema as it is.
//
// This goes by IsOpenAIModel, so the open-weight gpt-oss models are included
// with the GPT models: leaving the keyword out can get no request refused,
// and a model that takes the larger value loses nothing the tool does not
// check itself.
//
// What was left out is recorded: a span event on each request, and one log
// line per tool for the life of the client.
func (c *Client) fitToolSchema(ctx context.Context, tool string, schema map[string]interface{}) {
	if !IsOpenAIModel(c.modelID) {
		return
	}
	dropped := dropMaxLengthAbove(schema, openAIMaxLength)
	if dropped == 0 {
		return
	}
	if _, logged := c.maxLengthLeftOut.LoadOrStore(tool, struct{}{}); !logged {
		zap.L().Info("bedrock: a tool schema's maxLength is not sent; the model takes none above the limit, and the tool still holds its own",
			zap.String("model", c.modelID), zap.String("tool", tool),
			zap.Int("left_out", dropped), zap.Int("limit", openAIMaxLength))
	}
	if span := observability.SpanFromContext(ctx); span != nil {
		span.AddEvent("llm.tool.schema.max_length_left_out", map[string]interface{}{
			"model": c.modelID, "tool": tool, "left_out": dropped, "limit": openAIMaxLength,
		})
	}
}

// dropMaxLengthAbove removes each maxLength greater than limit from schema and
// from the schemas under it, and returns how many it removed.
func dropMaxLengthAbove(schema map[string]interface{}, limit int) int {
	dropped := 0
	switch n := schema["maxLength"].(type) {
	case int:
		if n > limit {
			delete(schema, "maxLength")
			dropped++
		}
	case float64:
		if n > float64(limit) {
			delete(schema, "maxLength")
			dropped++
		}
	}
	// properties holds schemas by name, so a property called maxLength is a
	// schema here, never the keyword.
	if properties, ok := schema["properties"].(map[string]interface{}); ok {
		for _, property := range properties {
			if sub, ok := property.(map[string]interface{}); ok {
				dropped += dropMaxLengthAbove(sub, limit)
			}
		}
	}
	for _, keyword := range []string{"items", "not"} {
		if sub, ok := schema[keyword].(map[string]interface{}); ok {
			dropped += dropMaxLengthAbove(sub, limit)
		}
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
		switch alternatives := schema[keyword].(type) {
		case []map[string]interface{}:
			for _, sub := range alternatives {
				dropped += dropMaxLengthAbove(sub, limit)
			}
		case []interface{}:
			for _, alternative := range alternatives {
				if sub, ok := alternative.(map[string]interface{}); ok {
					dropped += dropMaxLengthAbove(sub, limit)
				}
			}
		}
	}
	return dropped
}
