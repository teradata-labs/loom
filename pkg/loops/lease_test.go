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

// walkingWrites is walkingWritesAs for the usual owner.
func walkingWrites(s Store, id, holder string) map[string]func(ctx context.Context) error {
	return walkingWritesAs(s, owner, id, holder)
}

// walkingWritesAs is every write that belongs to the walk, made for user as
// holder on the run id. The lease tests and the owner tests run each of them
// against a run the caller must not be able to change.
func walkingWritesAs(s Store, user, id, holder string) map[string]func(ctx context.Context) error {
	return map[string]func(ctx context.Context) error{
		"Progress": func(ctx context.Context) error {
			return s.Progress(ctx, user, id, holder, []string{"overwritten"}, 99)
		},
		"Moved": func(ctx context.Context) error {
			return s.Moved(ctx, user, id, holder, []string{"overwritten"}, map[string]string{"stale": "yes"}, 99)
		},
		"Park": func(ctx context.Context) error { return s.Park(ctx, user, id, holder, ReasonGate) },
		"Entered": func(ctx context.Context) error {
			return s.Entered(ctx, user, id, holder, []string{"overwritten"}, "stale words")
		},
		"StoppedOn": func(ctx context.Context) error {
			return s.StoppedOn(ctx, user, id, holder, []string{"overwritten"}, "stale-word", map[string]string{"stale": "yes"})
		},
		"SavePark": func(ctx context.Context) error {
			return s.SavePark(ctx, user, id, holder, []byte("stale park"))
		},
		"AppendStep": func(ctx context.Context) error {
			return s.AppendStep(ctx, user, holder, &Step{RunID: id, State: "stale", Signal: "stale"})
		},
		"Finish": func(ctx context.Context) error {
			return s.Finish(ctx, user, id, holder, Done, "stale-terminal", "stale report")
		},
	}
}

// TestWalkingWrites_AreRefusedOnceTheLeaseIsLost is the stalled process: it
// held the run, went quiet for longer than the stale limit, and another
// process took the run. When the stalled process wakes and writes, every write
// must be refused and the run must stand exactly as its new holder left it.
func TestWalkingWrites_AreRefusedOnceTheLeaseIsLost(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")

	require.NoError(t, s.Acquire(ctx, owner, "r-1", "stalled", time.Minute), "the first process takes the run")
	require.NoError(t, s.Moved(ctx, owner, "r-1", "stalled", []string{"a"}, map[string]string{"k": "1"}, 1), "the holder writes")

	time.Sleep(5 * time.Millisecond)
	require.NoError(t, s.Acquire(ctx, owner, "r-1", "taker", time.Millisecond), "the lease is stale: another process takes the run")
	require.NoError(t, s.Moved(ctx, owner, "r-1", "taker", []string{"b"}, map[string]string{"k": "2"}, 1), "the new holder writes")
	require.NoError(t, s.AppendStep(ctx, owner, "taker", &Step{RunID: "r-1", State: "b", Signal: "ok"}), "the new holder records its step")

	for name, write := range walkingWrites(s, "r-1", "stalled") {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, write(ctx), ErrLeaseHeld, "%s by the stalled process was not refused", name)
		})
	}

	got, err := s.Get(ctx, owner, "r-1")
	require.NoError(t, err, "read the run back")
	assert.Equal(t, Running, got.Status, "the stalled process changed the status")
	assert.Equal(t, "taker", got.LeaseOwner, "the stalled process changed the holder")
	assert.Equal(t, []string{"b"}, got.StatePath, "the stalled process moved the run")
	assert.Equal(t, map[string]string{"k": "2"}, got.Vars, "the stalled process overwrote the vars")
	assert.InDelta(t, 2, got.SpentUSD, 0.001, "the stalled process changed the spend")
	assert.Empty(t, got.ParkRecord, "the stalled process wrote a park record")
	assert.Empty(t, got.StopWord, "the stalled process wrote a stop word")
	assert.Empty(t, got.Message, "the stalled process wrote a message")
	assert.Empty(t, got.Terminal, "the stalled process finished the run")
	walk, err := s.Walk(ctx, owner, "r-1")
	require.NoError(t, err, "read the walk back")
	require.Len(t, walk, 1, "the stalled process added a step")
	assert.Equal(t, "b", walk[0].State, "the step is the new holder's")

	// The new holder is not affected by the refusals.
	require.NoError(t, s.Finish(ctx, owner, "r-1", "taker", Done, "merged", "done by the taker"), "the holder finishes its run")
}

// TestWalkingWrites_MissingRunIsNotFound keeps the two refusals apart: a run
// that is not there is ErrNotFound, never ErrLeaseHeld.
func TestWalkingWrites_MissingRunIsNotFound(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	for name, write := range walkingWrites(s, "no-such-run", "anyone") {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, write(ctx), ErrNotFound, "%s on a missing run", name)
		})
	}
}

// TestWalkingWrites_AreRefusedOnAFinishedRun: a finished run has no lease, so
// an empty holder would match it. Its answer must still not be overwritten.
func TestWalkingWrites_AreRefusedOnAFinishedRun(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")
	require.NoError(t, s.Finish(ctx, owner, "r-1", "", Done, "merged", "the answer"), "finish the run")

	for name, write := range walkingWrites(s, "r-1", "") {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, write(ctx), ErrNotWaiting, "%s on a finished run was not refused", name)
		})
	}
	got, err := s.Get(ctx, owner, "r-1")
	require.NoError(t, err, "read the run back")
	assert.Equal(t, Done, got.Status, "the status of a finished run changed")
	assert.Equal(t, "merged", got.Terminal, "the terminal of a finished run changed")
	assert.Equal(t, "the answer", got.Report, "the report of a finished run changed")
}

// TestAcquire_DoesNotReviveAFinishedRun: taking the lease marks a run running.
// On a finished run that would discard how it ended, so the take is refused,
// for Acquire and for Adopt.
func TestAcquire_DoesNotReviveAFinishedRun(t *testing.T) {
	for _, end := range []Status{Done, Failed} {
		t.Run(string(end), func(t *testing.T) {
			s := openStore(t)
			ctx := context.Background()
			spawn(t, s, "r-1", "ws-a")
			require.NoError(t, s.Finish(ctx, owner, "r-1", "", end, "merged", "the answer"), "finish the run")

			assert.ErrorIs(t, s.Acquire(ctx, owner, "r-1", "proc-2", time.Minute), ErrNotWaiting, "Acquire took a finished run")
			assert.ErrorIs(t, s.Adopt(ctx, owner, "r-1", "proc-2", time.Minute), ErrNotWaiting, "Adopt took a finished run")

			got, err := s.Get(ctx, owner, "r-1")
			require.NoError(t, err, "read the run back")
			assert.Equal(t, end, got.Status, "the finished run was revived")
			assert.Empty(t, got.LeaseOwner, "a finished run was given a holder")
			assert.False(t, got.EndedAt.IsZero(), "the finished run lost its end time")
			assert.Equal(t, "the answer", got.Report, "the finished run lost its report")
		})
	}
}

// TestStop_OnlyActsOnALiveRun: stop is a park from outside. It has a meaning
// for a run that is running or parked, none for one that has ended.
func TestStop_OnlyActsOnALiveRun(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		arrange func(t *testing.T, s Store)
		wantErr error
		want    Status
	}{
		{"running", func(t *testing.T, s Store) {}, nil, Stopped},
		{"waiting", func(t *testing.T, s Store) {
			require.NoError(t, s.Park(ctx, owner, "r-1", "", ReasonGate), "park")
		}, nil, Stopped},
		{"timer wait", func(t *testing.T, s Store) {
			require.NoError(t, s.Park(ctx, owner, "r-1", "", ReasonTimer), "park on a timer")
		}, nil, Stopped},
		{"already stopped", func(t *testing.T, s Store) {
			require.NoError(t, s.Stop(ctx, owner, "r-1"), "first stop")
		}, nil, Stopped},
		{"done", func(t *testing.T, s Store) {
			require.NoError(t, s.Finish(ctx, owner, "r-1", "", Done, "merged", "the answer"), "finish")
		}, ErrNotWaiting, Done},
		{"failed", func(t *testing.T, s Store) {
			require.NoError(t, s.Finish(ctx, owner, "r-1", "", Failed, "broken", "the answer"), "finish")
		}, ErrNotWaiting, Failed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := openStore(t)
			spawn(t, s, "r-1", "ws-a")
			tc.arrange(t, s)

			err := s.Stop(ctx, owner, "r-1")
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr, "stop of a %s run", tc.name)
			} else {
				assert.NoError(t, err, "stop of a %s run", tc.name)
			}
			got, err := s.Get(ctx, owner, "r-1")
			require.NoError(t, err, "read the run back")
			assert.Equal(t, tc.want, got.Status, "status after stop of a %s run", tc.name)
		})
	}
}

// TestHoldWord_NeedsAParkedRun: a word answers a park. A run that is walking
// has no park, and ErrNotWaiting says so.
func TestHoldWord_NeedsAParkedRun(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	spawn(t, s, "r-1", "ws-a")

	assert.ErrorIs(t, s.HoldWord(ctx, owner, "r-1", "approve"), ErrNotWaiting, "a word was held on a running run")
	got, err := s.Get(ctx, owner, "r-1")
	require.NoError(t, err, "read the run back")
	assert.Empty(t, got.Word, "the word was written")

	require.NoError(t, s.Park(ctx, owner, "r-1", "", ReasonGate), "park")
	assert.NoError(t, s.HoldWord(ctx, owner, "r-1", "approve"), "a word on a parked run")
}
