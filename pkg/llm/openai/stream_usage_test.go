// SPDX-License-Identifier: Apache-2.0

package openai_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/llm/azureopenai"
	"github.com/teradata-labs/loom/pkg/llm/openai"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

func TestChatStreamIncompleteUsage(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		early                  bool
		usage                  string
		prompt, output, cached int
	}{
		{"missing total", false, `{"prompt_tokens":3,"completion_tokens":40}`, 3, 40, 0},
		{"zero total", false, `{"prompt_tokens":3,"completion_tokens":40,"total_tokens":0}`, 3, 40, 0},
		{"reported zero", false, `{"prompt_tokens":3,"completion_tokens":0}`, 3, 0, 0},
		{"cached prompt", false, `{"prompt_tokens":3,"completion_tokens":40,"cache_read_input_tokens":2}`, 3, 40, 2},
		{"missing completion", true, `{"prompt_tokens":3}`, 3, 2, 0},
		{"reported zero without prompt", false, `{"completion_tokens":0}`, 0, 0, 0},
		{"no usage", false, "null", 0, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.early {
					_, _ = fmt.Fprintf(w, `data: {"choices":[],"usage":%s}`+"\n\n", tc.usage)
				}
				for _, delta := range []string{"one", "two"} {
					_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":%q}}]}`+"\n\n", delta)
				}
				if !tc.early {
					_, _ = fmt.Fprintf(w, `data: {"choices":[],"usage":%s}`+"\n\n", tc.usage)
				}
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			client := openai.NewClient(openai.Config{
				Endpoint: server.URL, Model: "gpt-4o", APIKey: "test",
			})
			azure, err := azureopenai.NewClient(azureopenai.Config{
				Endpoint: server.URL, DeploymentID: "gpt-4o", APIKey: "test", APIVersion: "2024-10-21",
			})
			require.NoError(t, err)
			for _, provider := range []llmtypes.StreamingLLMProvider{client, azure} {
				t.Run(provider.Name(), func(t *testing.T) {
					resp, err := provider.ChatStream(context.Background(), nil, nil, nil)
					require.NoError(t, err)
					input := tc.prompt
					if provider == client {
						input -= tc.cached
						if tc.usage != "null" {
							assert.Equal(t, tc.prompt+tc.output, resp.Usage.RateLimitTokens)
						}
					}
					assert.Equal(t, input, resp.Usage.InputTokens)
					assert.Equal(t, tc.output, resp.Usage.OutputTokens)
					assert.Equal(t, input+tc.output, resp.Usage.TotalTokens)
				})
			}
		})
	}
}
