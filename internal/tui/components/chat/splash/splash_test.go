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

package splash

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The splash used to read a client stub and always say "Claude Sonnet 4",
// whatever the agent ran on (found in a demo rehearsal on Opus 5.5).
func TestCurrentModelBlock_ShowsServerReportedModel(t *testing.T) {
	s := &splashCmp{}
	assert.Empty(t, s.currentModelBlock(), "nothing until the server reports a model")

	s.SetModelLabel("Claude Opus 5.5 (Bedrock, global)")
	out := s.currentModelBlock()
	assert.Contains(t, out, "Claude Opus 5.5 (Bedrock, global)")
	assert.NotContains(t, out, "Sonnet 4")
}
