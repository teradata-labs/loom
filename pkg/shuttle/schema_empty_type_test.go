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

package shuttle

import (
	"encoding/json"
	"strings"
	"testing"
)

// A property an MCP server describes only through anyOf (a nullable string,
// say) has no type of its own. It must reach the model with no "type" key:
// an empty one is not JSON Schema, and Bedrock refuses the whole request.
func TestAnyOfOnlyPropertyCarriesNoEmptyType(t *testing.T) {
	raw := `{"type":"object","properties":{"sql":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null}},"required":[]}`
	s, err := FromJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(NormalizeSchema(s).ToToolMap())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"type":""`) {
		t.Fatalf("empty type sent: %s", out)
	}
	if !strings.Contains(string(out), `"anyOf"`) {
		t.Fatalf("anyOf lost: %s", out)
	}
}
