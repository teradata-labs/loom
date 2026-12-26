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
	"encoding/json"
	"fmt"
	"testing"

	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/shuttle/builtin"
)

// The OpenAI GPT models on Bedrock refuse a request whose tools carry a
// maxLength above 10000 ("tools[2].parameters: 'maxLength' must not exceed
// 10000"), so a conversation with the file_write tool, whose content is
// limited to 50KB, could not be put on one. These tests hold what such a model
// is sent, and that every other model is sent the schema as it is.

const (
	schemaLimitTestGPT  = "us.openai.gpt-6.2-astra"
	schemaLimitTestNova = "us.amazon.nova-pro-v1:0"
)

// converseSchemas is what the Converse request carries for tools, by tool
// name, as it goes on the wire.
func converseSchemas(t *testing.T, modelID string, tools ...shuttle.Tool) map[string]map[string]interface{} {
	t.Helper()
	config, err := (&Client{modelID: modelID}).convertToolsToConverse(context.Background(), tools, nil)
	require.NoError(t, err)
	require.NotNil(t, config)
	schemas := map[string]map[string]interface{}{}
	for _, tool := range config.Tools {
		spec, ok := tool.(*bedrocktypes.ToolMemberToolSpec)
		require.True(t, ok)
		doc, ok := spec.Value.InputSchema.(*bedrocktypes.ToolInputSchemaMemberJson)
		require.True(t, ok)
		wire, err := doc.Value.MarshalSmithyDocument()
		require.NoError(t, err)
		var schema map[string]interface{}
		require.NoError(t, json.Unmarshal(wire, &schema))
		schemas[*spec.Value.Name] = schema
	}
	return schemas
}

// maxLengths is every maxLength keyword in a schema read off the wire, by the
// path it stands at; an alternative is named by its place in its list.
func maxLengths(schema map[string]interface{}, path string, found map[string]float64) map[string]float64 {
	for key, value := range schema {
		switch v := value.(type) {
		case float64:
			if key == "maxLength" {
				found[path] = v
			}
		case map[string]interface{}:
			if key == "properties" {
				for name, property := range v {
					maxLengths(property.(map[string]interface{}), path+"/"+name, found)
				}
			} else {
				maxLengths(v, path+"/"+key, found)
			}
		case []interface{}:
			for index, item := range v {
				if sub, ok := item.(map[string]interface{}); ok {
					maxLengths(sub, fmt.Sprintf("%s/%s/%d", path, key, index), found)
				}
			}
		}
	}
	return found
}

func lengthLimited(description string, limit int) *shuttle.JSONSchema {
	return shuttle.NewStringSchema(description).WithLength(nil, &limit)
}

// A schema with a length limit at every place one can stand: the root's
// properties, an array's items, each kind of alternative, a negation, and a
// property that is itself named maxLength.
func lengthLimitedTool() shuttle.Tool {
	return &mockTool{name: "write", description: "writes", schema: shuttle.NewObjectSchema("in",
		map[string]*shuttle.JSONSchema{
			"over":      lengthLimited("over the limit", 51200),
			"justOver":  lengthLimited("one over the limit", 10001),
			"atLimit":   lengthLimited("at the limit", 10000),
			"small":     lengthLimited("well under", 200),
			"maxLength": lengthLimited("a property with the keyword's name", 51200),
			"files": {Type: "array", Items: &shuttle.JSONSchema{Type: "object", Properties: map[string]*shuttle.JSONSchema{
				"content": lengthLimited("nested over", 51200),
				"path":    lengthLimited("nested under", 4096),
			}}},
			"any": {AnyOf: []*shuttle.JSONSchema{lengthLimited("any over", 20000), {Type: "null"}}},
			"one": {OneOf: []*shuttle.JSONSchema{lengthLimited("one over", 20000), lengthLimited("one under", 50)}},
			"all": {AllOf: []*shuttle.JSONSchema{lengthLimited("all over", 20000)}},
			"not": {Type: "string", Not: lengthLimited("not over", 20000)},
		}, nil)}
}

func TestAnOpenAIModelIsSentNoMaxLengthItRefuses(t *testing.T) {
	got := maxLengths(converseSchemas(t, schemaLimitTestGPT, lengthLimitedTool())["write"], "", map[string]float64{})
	assert.Equal(t, map[string]float64{
		"/atLimit":          10000,
		"/small":            200,
		"/files/items/path": 4096,
		"/one/oneOf/1":      50,
	}, got, "a maxLength above 10000 is left out wherever it stands; one at or under it is sent")
}

func TestEveryOtherModelIsSentTheSchemaAsItIs(t *testing.T) {
	got := maxLengths(converseSchemas(t, schemaLimitTestNova, lengthLimitedTool())["write"], "", map[string]float64{})
	assert.Equal(t, map[string]float64{
		"/over":                51200,
		"/justOver":            10001,
		"/atLimit":             10000,
		"/small":               200,
		"/maxLength":           51200,
		"/files/items/content": 51200,
		"/files/items/path":    4096,
		"/any/anyOf/0":         20000,
		"/one/oneOf/0":         20000,
		"/one/oneOf/1":         50,
		"/all/allOf/0":         20000,
		"/not/not":             20000,
	}, got)
}

// Only the length limit goes: the property it stood on, its type and its
// description are still sent.
func TestOnlyTheLimitIsLeftOut(t *testing.T) {
	schema := converseSchemas(t, schemaLimitTestGPT, lengthLimitedTool())["write"]
	properties := schema["properties"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"type": "string", "description": "over the limit"}, properties["over"])
	assert.Equal(t, map[string]interface{}{"type": "string", "description": "a property with the keyword's name"}, properties["maxLength"])
	assert.Len(t, properties, 10)
}

// The tool that was refused: the model is sent file_write without the limit,
// and the tool still holds the limit itself.
func TestFileWriteReachesAnOpenAIModel(t *testing.T) {
	tool := builtin.NewFileWriteTool("")
	gpt := converseSchemas(t, schemaLimitTestGPT, tool)["file_write"]
	assert.Empty(t, maxLengths(gpt, "", map[string]float64{}))
	assert.Contains(t, gpt["properties"], "content")

	nova := converseSchemas(t, schemaLimitTestNova, tool)["file_write"]
	assert.Equal(t, map[string]float64{"/content": float64(builtin.MaxSafeContentSize)}, maxLengths(nova, "", map[string]float64{}))
	assert.Greater(t, builtin.MaxSafeContentSize, openAIMaxLength, "the tool's limit is above what the model takes")
}

// A limit that arrives as a JSON number, as a schema read from a wire does, is
// held to the same rule, in either list shape alternatives come in.
func TestALimitReadFromJSONIsHeldToTheSameRule(t *testing.T) {
	var schema map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{
		"a":{"type":"string","maxLength":10001},
		"b":{"type":"string","maxLength":10000},
		"c":{"anyOf":[{"type":"string","maxLength":99999},{"type":"null"}]}}}`), &schema))
	dropMaxLengthAbove(schema, openAIMaxLength)
	assert.Equal(t, map[string]float64{"/b": 10000}, maxLengths(schema, "", map[string]float64{}))
}

func TestIsOpenAIModel(t *testing.T) {
	for id, want := range map[string]bool{
		"us.openai.gpt-6.2-astra": true,
		"global.openai.gpt-5.5":   true,
		"openai.gpt-oss-120b-1:0": true,
		"US.OpenAI.GPT-5.4":       true,
		"us.openai.o5-mini":       true,
		// An ARN that carries the model id, and two that carry none.
		"arn:aws:bedrock:us-east-1::foundation-model/openai.gpt-5.4":                        true,
		"arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.openai.gpt-5.4":        true,
		"arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/5n2r8hy3x1qv": false,
		"arn:aws:bedrock:us-east-1:123456789012:provisioned-model/9kd1m4tz7w0b":             false,
		"us.example.gpt-like-1":        false,
		"us.amazon.nova-pro-v1:0":      false,
		"us.anthropic.claude-opus-5-5": false,
		"":                             false,
	} {
		assert.Equal(t, want, IsOpenAIModel(id), id)
	}
}
