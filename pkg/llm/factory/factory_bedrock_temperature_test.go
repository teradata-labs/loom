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

package factory

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// converseRecorder stands in for the Bedrock runtime endpoint: it keeps the
// body of each Converse request and answers with a one-line reply.
type converseRecorder struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]interface{}
}

func (r *converseRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, _ := io.ReadAll(req.Body)
	var body map[string]interface{}
	_ = json.Unmarshal(raw, &body)
	r.mu.Lock()
	r.paths = append(r.paths, req.URL.Path)
	r.bodies = append(r.bodies, body)
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},` +
		`"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1,"totalTokens":2},"metrics":{"latencyMs":1}}`))
}

// sentInferenceConfig runs one Chat through a provider the factory built for
// model and returns the inferenceConfig of the Converse request it sent.
func sentInferenceConfig(t *testing.T, temperature float64, model string) map[string]interface{} {
	t.Helper()
	rec := &converseRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT_URL_BEDROCK_RUNTIME", srv.URL)
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")

	f := NewProviderFactory(FactoryConfig{
		DefaultProvider:        "bedrock",
		BedrockRegion:          "us-west-2",
		BedrockAccessKeyID:     "test",
		BedrockSecretAccessKey: "test",
		Temperature:            temperature,
	})
	raw, err := f.CreateProvider("bedrock", model)
	require.NoError(t, err)
	provider, ok := raw.(llmtypes.LLMProvider)
	require.True(t, ok, "the factory built %T", raw)

	_, err = provider.Chat(context.Background(), []llmtypes.Message{{Role: "user", Content: "hi"}}, nil)
	require.NoError(t, err)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.Len(t, rec.bodies, 1, "one Converse request")
	require.Contains(t, rec.paths[0], "/converse", "the request is a Converse call")
	cfg, ok := rec.bodies[0]["inferenceConfig"].(map[string]interface{})
	require.True(t, ok, "the request carries an inferenceConfig: %v", rec.bodies[0])
	return cfg
}

// The factory turns an unset temperature into 1.0, as the server's
// llm.temperature default does, so every Bedrock client it builds is handed
// a configured value. An OpenAI GPT model on Bedrock refuses any request that
// carries the field: the request the factory's client sends it must carry
// none, at the default and at a value someone set.
func TestFactoryBedrock_AGPTModelIsSentNoTemperature(t *testing.T) {
	for _, temperature := range []float64{0, 1.0, 0.3} {
		cfg := sentInferenceConfig(t, temperature, "us.openai.gpt-5.4")
		assert.NotContains(t, cfg, "temperature", "factory temperature %v reached an OpenAI GPT model", temperature)
		assert.Contains(t, cfg, "maxTokens")
	}
}

// Every other Converse model is sent what the factory holds, as before.
func TestFactoryBedrock_OtherConverseModelsAreSentTheTemperature(t *testing.T) {
	cfg := sentInferenceConfig(t, 0, "us.amazon.nova-pro-v1:0")
	assert.InDelta(t, 1.0, cfg["temperature"], 1e-6, "the factory default is sent")

	cfg = sentInferenceConfig(t, 0.3, "us.amazon.nova-pro-v1:0")
	assert.InDelta(t, 0.3, cfg["temperature"], 1e-6, "a configured temperature is sent")
}
