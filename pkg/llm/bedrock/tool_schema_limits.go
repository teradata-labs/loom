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

import "strings"

// openAIMaxLength is the largest maxLength the OpenAI GPT models on Bedrock
// take in a tool's schema. A request whose tools carry a larger one is refused
// whole ("tools[2].parameters: 'maxLength' must not exceed 10000"), before the
// model reads a word of it.
const openAIMaxLength = 10000

// IsOpenAIModel reports whether a Bedrock model ID refers to an OpenAI model,
// including cross-region inference profiles such as "us.openai.gpt-5.4".
func IsOpenAIModel(modelID string) bool {
	return strings.Contains(strings.ToLower(modelID), "openai")
}

// fitToolSchema makes a tool's schema one the model takes. For an OpenAI model
// a maxLength above the limit is left out, wherever in the schema it stands:
// the limit it stated is the tool's own to hold when it runs, and a smaller
// one would tell the model the tool takes less than it does. Every other model
// is sent the schema as it is.
func (c *Client) fitToolSchema(schema map[string]interface{}) {
	if IsOpenAIModel(c.modelID) {
		dropMaxLengthAbove(schema, openAIMaxLength)
	}
}

// dropMaxLengthAbove removes each maxLength greater than limit from schema and
// from the schemas under it.
func dropMaxLengthAbove(schema map[string]interface{}, limit int) {
	switch n := schema["maxLength"].(type) {
	case int:
		if n > limit {
			delete(schema, "maxLength")
		}
	case float64:
		if n > float64(limit) {
			delete(schema, "maxLength")
		}
	}
	// properties holds schemas by name, so a property called maxLength is a
	// schema here, never the keyword.
	if properties, ok := schema["properties"].(map[string]interface{}); ok {
		for _, property := range properties {
			if sub, ok := property.(map[string]interface{}); ok {
				dropMaxLengthAbove(sub, limit)
			}
		}
	}
	for _, keyword := range []string{"items", "not"} {
		if sub, ok := schema[keyword].(map[string]interface{}); ok {
			dropMaxLengthAbove(sub, limit)
		}
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf"} {
		switch alternatives := schema[keyword].(type) {
		case []map[string]interface{}:
			for _, sub := range alternatives {
				dropMaxLengthAbove(sub, limit)
			}
		case []interface{}:
			for _, alternative := range alternatives {
				if sub, ok := alternative.(map[string]interface{}); ok {
					dropMaxLengthAbove(sub, limit)
				}
			}
		}
	}
}
