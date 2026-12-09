// Copyright © 2026 Teradata Corporation - All Rights Reserved.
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

package validation

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The demo rehearsal's td-analyst listed six teradata:<tool> names, and
// validation returned six "will be loaded from MCP server" warnings, which
// the weaver relayed to the user. Those names are MCP tool references.
func TestValidateTools_ServerToolNamesAreMCPReferences(t *testing.T) {
	tests := []struct {
		name         string
		tools        []interface{}
		wantErrors   int
		wantWarnings int
	}{
		{name: "server:tool names", tools: []interface{}{"teradata:execute_query", "teradata:list_tables", "shell_execute"}},
		{name: "unknown bare name still warns", tools: []interface{}{"my_custom_thing"}, wantWarnings: 1},
		{name: "empty server is not a reference", tools: []interface{}{":execute_query"}, wantWarnings: 1},
		{name: "empty tool is not a reference", tools: []interface{}{"teradata:"}, wantWarnings: 1},
		{name: "known typo of a builtin is still an error", tools: []interface{}{"shell_exec"}, wantErrors: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs, warns := validateTools(tt.tools)
			assert.Len(t, errs, tt.wantErrors, "errors: %v", errs)
			assert.Len(t, warns, tt.wantWarnings, "warnings: %v", warns)
		})
	}
}
