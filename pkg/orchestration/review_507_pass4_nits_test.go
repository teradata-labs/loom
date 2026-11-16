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
package orchestration

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An entry with two bad fields names both, in field-name order, and gives the
// same refusal on every read. Before, it named one field, picked by Go's map
// order, so the refusal changed from run to run.
func TestParseList_AnEntryWithTwoBadFieldsNamesBothInOrder(t *testing.T) {
	t.Parallel()
	raw := `[{"item":true,"dir":7,"zone":{}}]`
	_, err := parseList(raw)
	require.Error(t, err, "the entry is refused")
	first := err.Error()
	dir, item := strings.Index(first, `"dir" is a number`), strings.Index(first, `"item" is true or false`)
	require.GreaterOrEqual(t, dir, 0, "the refusal names the bad dir: %s", first)
	require.GreaterOrEqual(t, item, 0, "the refusal names the bad item: %s", first)
	assert.Less(t, dir, item, "the fields are named in name order: %s", first)
	assert.Contains(t, first, `"zone" is an object or an array`, "a bad constant is named too")
	for range 50 {
		_, again := parseList(raw)
		require.Error(t, again, "the entry is refused every time")
		assert.Equal(t, first, again.Error(), "the refusal is the same on every read")
	}
}
