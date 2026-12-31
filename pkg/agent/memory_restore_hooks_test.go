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

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// SetRestoreReFireHooks is exported and takes the one callback it always
// took; the skill reset is a second setter. Setting one leaves the other.
func TestRestoreReFireHooksKeepTheirOneArgumentForm(t *testing.T) {
	m := NewMemory()
	var fired, reset []string

	m.SetRestoreReFireHooks(func(sessionID, skillName string) { fired = append(fired, sessionID+"/"+skillName) })
	require.NotNil(t, m.restoreActivateSkill)
	require.Nil(t, m.restoreResetSkills, "a host that sets only the re-fire hook got a reset hook")

	m.SetRestoreSkillResetHook(func(sessionID string) { reset = append(reset, sessionID) })
	require.NotNil(t, m.restoreActivateSkill, "setting the reset hook dropped the re-fire hook")

	m.restoreResetSkills("s1")
	m.restoreActivateSkill("s1", "sql")
	require.Equal(t, []string{"s1"}, reset)
	require.Equal(t, []string{"s1/sql"}, fired)
}
