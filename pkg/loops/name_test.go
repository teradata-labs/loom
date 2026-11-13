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

package loops

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A run named from its task carries its name on every read, and naming it is
// not progress: when it last moved stays as it was.
func TestARunIsNamedWithoutMoving(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	moved := time.Unix(1_700_000_000, 0)
	require.NoError(t, s.Create(ctx, &Run{OwnerUserID: owner, ID: "r1", WorkspaceID: "ws-1", SessionID: "c1", SpecName: "bench",
		Brief: "Run the ADE experiment", CreatedAt: moved}))
	_, err := s.db.ExecContext(ctx, `UPDATE loop_runs SET updated_at = ? WHERE id = 'r1'`, moved.Unix())
	require.NoError(t, err)

	require.NoError(t, s.Name(ctx, owner, "r1", "bench run, arm B"))
	got, err := s.Get(ctx, owner, "r1")
	require.NoError(t, err)
	assert.Equal(t, "bench run, arm B", got.Title)
	assert.Equal(t, moved.Unix(), got.UpdatedAt.Unix(), "naming moved the run")

	listed, err := s.List(ctx, owner, "ws-1")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "bench run, arm B", listed[0].Title)

	assert.ErrorIs(t, s.Name(ctx, owner, "no-such-run", "x"), ErrNotFound)
}
