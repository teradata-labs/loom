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

package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/orchestration"
	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// contractLLM is the provider LoadWorkflowAgents names in the configs it
// builds. It is never called.
type contractLLM struct{}

func (contractLLM) Chat(context.Context, []types.Message, []shuttle.Tool) (*types.LLMResponse, error) {
	return &types.LLMResponse{Content: "unused"}, nil
}
func (contractLLM) Name() string  { return "contract" }
func (contractLLM) Model() string { return "contract-model" }

// The registry loader (pkg/agent) and the engine's parser (pkg/orchestration)
// read one workflow file each in their own way: pkg/agent cannot import the
// engine. Each canonical spec must load through the engine's parser, and the
// registry loader must register exactly the agents the engine names
// (orchestration.ExtractAgentIDs). A spec that only one of them accepts, or a
// body key that only one of them reads, fails here.
func TestTheRegistryLoaderNamesTheAgentsTheEngineNames(t *testing.T) {
	cases := agent.CanonicalWorkflowContractCases()
	kinds := make([]string, 0, len(cases))
	for typ := range cases {
		kinds = append(kinds, typ)
	}
	sort.Strings(kinds)
	require.NotEmpty(t, kinds, "the contract table is empty")

	for _, typ := range kinds {
		tc := cases[typ]
		t.Run(typ, func(t *testing.T) {
			pattern, err := orchestration.LoadWorkflowFromYAMLBytes([]byte(tc.YAML))
			require.NoError(t, err, "the engine's parser refused the canonical %s spec", typ)
			engineAgents := orchestration.ExtractAgentIDs(pattern)
			assert.ElementsMatch(t, tc.Agents, engineAgents, "the engine names other agents than the table")

			name := "contract-" + typ
			path := filepath.Join(t.TempDir(), name+".yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.YAML), 0o600), "write the spec")
			configs, err := agent.LoadWorkflowAgents(path, contractLLM{})
			require.NoError(t, err, "the registry loader refused the canonical %s spec", typ)
			var registered []string
			for _, c := range configs {
				if c.Metadata["role"] == "coordinator" {
					continue
				}
				registered = append(registered, strings.TrimPrefix(c.Name, name+":"))
			}
			assert.ElementsMatch(t, engineAgents, registered, "the registry loader registers other agents than the engine names")
		})
	}
}
