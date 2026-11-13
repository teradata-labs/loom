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

// CanonicalWorkflowContractCase is one entry of canonicalWorkflowCases, for
// the external test package. That package can import pkg/orchestration (this
// one cannot: orchestration imports agent), so it is where the registry
// loader is checked against the engine's own parser.
type CanonicalWorkflowContractCase struct {
	YAML   string
	Agents []string
}

// CanonicalWorkflowContractCases returns canonicalWorkflowCases by pattern
// type. Only config_loader_engine_contract_test.go calls it.
func CanonicalWorkflowContractCases() map[string]CanonicalWorkflowContractCase {
	out := make(map[string]CanonicalWorkflowContractCase, len(canonicalWorkflowCases))
	for typ, c := range canonicalWorkflowCases {
		out[typ] = CanonicalWorkflowContractCase{YAML: c.yaml, Agents: c.wantAgents}
	}
	return out
}
