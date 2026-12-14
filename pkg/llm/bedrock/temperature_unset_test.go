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
)

// An unset temperature (0) stays 0 through client construction and is left
// out of the request on both Bedrock paths. Some models (OpenAI's on Bedrock,
// gpt-6-astra among them) reject the field, so a filled-in default broke every
// request to them; a configured value still rides.
func TestNewClientForModel_UnsetTemperatureIsOmitted(t *testing.T) {
	base := Config{Region: "us-west-2", BearerToken: "test-token-not-real", MaxTokens: 256}

	t.Run("converse path", func(t *testing.T) {
		cfg := base
		cfg.ModelID = "us.openai.gpt-6-astra"
		p, err := NewClientForModel(cfg)
		require.NoError(t, err)
		c, ok := p.(*Client)
		require.True(t, ok, "non-Anthropic models use the Converse client")
		assert.Equal(t, 0.0, c.temperature)
		assert.Nil(t, c.converseInferenceConfig().Temperature, "no temperature field in the request")

		cfg.Temperature = 0.3
		p, err = NewClientForModel(cfg)
		require.NoError(t, err)
		set := p.(*Client).converseInferenceConfig()
		require.NotNil(t, set.Temperature)
		assert.InDelta(t, 0.3, *set.Temperature, 1e-6)
	})

	t.Run("anthropic sdk path", func(t *testing.T) {
		cfg := base
		cfg.ModelID = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
		p, err := NewClientForModel(cfg)
		require.NoError(t, err)
		c, ok := p.(*SDKClient)
		require.True(t, ok, "Anthropic models use the SDK client")
		assert.Equal(t, 0.0, c.temperature)
		assert.False(t, c.temperatureParam(context.Background()).Valid(), "no temperature field in the request")

		cfg.Temperature = 0.3
		p, err = NewClientForModel(cfg)
		require.NoError(t, err)
		param := p.(*SDKClient).temperatureParam(context.Background())
		require.True(t, param.Valid())
		assert.InDelta(t, 0.3, param.Value, 1e-6)
	})
}
