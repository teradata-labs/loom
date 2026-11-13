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

//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
)

// The turn count on Postgres, as on SQLite: it starts at zero, every counted
// turn adds one, a session with no row is not counted, and another user's
// session reads as having none and is not counted.
func TestTurnCount_CountsTheTurnsOfItsOwnersSession(t *testing.T) {
	pool := testPool(t)
	store := testSessionStore(t, pool)
	user := uniqueID("turns-user")
	ctx := ContextWithUserID(context.Background(), user)
	id := uniqueID("turns-session")
	require.NoError(t, store.SaveSession(ctx, &agent.Session{ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now()}),
		"save the session")

	n, err := store.TurnCount(ctx, id)
	require.NoError(t, err, "read the count of a new session")
	require.EqualValues(t, 0, n, "a new session has had no turns")

	for want := int64(1); want <= 3; want++ {
		got, err := store.CountTurn(ctx, id)
		require.NoError(t, err, "count a turn")
		require.Equal(t, want, got, "CountTurn must report the new count")
	}
	n, err = store.TurnCount(ctx, id)
	require.NoError(t, err)
	require.EqualValues(t, 3, n, "the count must be what CountTurn reported")

	none, err := store.CountTurn(ctx, uniqueID("no-such-session"))
	require.NoError(t, err, "counting a session with no row is not an error")
	require.EqualValues(t, 0, none, "a session with no row must not be counted")

	other := ContextWithUserID(context.Background(), uniqueID("someone-else"))
	theirs, err := store.TurnCount(other, id)
	require.NoError(t, err)
	require.EqualValues(t, 0, theirs, "another user must not read the count")
	counted, err := store.CountTurn(other, id)
	require.NoError(t, err)
	require.EqualValues(t, 0, counted, "another user must not count a turn")
	n, err = store.TurnCount(ctx, id)
	require.NoError(t, err)
	require.EqualValues(t, 3, n, "another user's CountTurn changed the owner's count")
}
