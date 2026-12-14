package agent

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/types"
)

func TestNativeTrajectoryConversation(t *testing.T) {
	sessions := newSQLiteSessions(t)
	schema, err := os.ReadFile("../storage/sqlite/migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = sessions.db.Exec(string(schema))
	require.NoError(t, err)
	archive := eventlog.NewSQLTrajectoryStore(sessions.db, false)
	recorder, err := eventlog.NewNativeRecorder(archive, "loom", `{"alice":["loom"]}`)
	require.NoError(t, err)
	llm := &scriptedLLM{steps: []func(context.Context) (*LLMResponse, error){
		toolCallStep(ToolCall{ID: "provider-call", Name: "crashy", Input: map[string]any{"marker": "tool-input"}}),
		func(context.Context) (*LLMResponse, error) { return &LLMResponse{Content: "final-answer"}, nil },
	}}
	tool := &crashingTool{}
	a := newEventLogAgent(t, llm, sessions, nil, tool)
	a.trajectory = recorder
	ctx := types.ContextWithUserID(context.Background(), "alice")
	response, err := a.Chat(ctx, "native-session", "user-input")
	require.NoError(t, err)
	require.Equal(t, "final-answer", response.Content)
	require.Equal(t, 1, tool.calls)
	roots, err := archive.List(ctx, "alice", "loom", "", "", 10)
	require.NoError(t, err)
	require.Len(t, roots.Trajectories, 1)
	page, err := archive.ReadPage(ctx, "alice", "loom", roots.Trajectories[0].TraceID, "", 100)
	require.NoError(t, err)
	var kinds []string
	for _, e := range page.Events {
		kinds = append(kinds, e.EventType)
	}
	require.Equal(t, []string{"turn/start", "model/request", "model/response", "tool/call", "tool/result", "model/request", "model/response", "turn/end"}, kinds)
	require.Contains(t, page.Events[1].EventJSON, "user-input")
	require.Contains(t, page.Events[3].EventJSON, "tool-input")
	require.Contains(t, page.Events[4].EventJSON, "ok")
	require.Contains(t, page.Events[7].EventJSON, "final-answer")
}

func TestCrashResumeTrajectoryUsesFreshInvocationWithoutOrdinal(t *testing.T) {
	sessions := newSQLiteSessions(t)
	schema, err := os.ReadFile("../storage/sqlite/migrations/000018_trajectories.up.sql")
	require.NoError(t, err)
	_, err = sessions.db.Exec(string(schema))
	require.NoError(t, err)
	archive := eventlog.NewSQLTrajectoryStore(sessions.db, false)
	recorder, err := eventlog.NewNativeRecorder(archive, "loom", `{"alice":["loom"]}`)
	require.NoError(t, err)
	a := newEventLogAgent(t, &scriptedLLM{}, sessions, nil)
	a.trajectory = recorder
	ctx := types.ContextWithUserID(context.Background(), "alice")
	sess := a.memory.GetOrCreateSessionWithAgent(ctx, "crash-capture", a.GetID(), "")
	original := &agentContext{Context: ctx, session: sess, turnIndex: 7}
	first := a.beginTrajectoryTurn(original, "conversation")
	resumed := a.beginTrajectoryTurn(first, "crash-resume")
	roots, err := archive.List(ctx, "alice", "loom", "", "", 10)
	require.NoError(t, err)
	page, err := archive.ReadPage(ctx, "alice", "loom", roots.Trajectories[0].TraceID, "", 10)
	require.NoError(t, err)
	require.Len(t, page.Events, 2)
	require.Contains(t, page.Events[0].EventJSON, `"turn":7`)
	require.NotContains(t, page.Events[1].EventJSON, `"turn":`)
	require.Contains(t, page.Events[1].EventJSON, `"mode":"crash-resume"`)
	require.NotEqual(t, first.Value(trajectoryTurnKey{}).(trajectoryTurn).id, resumed.Value(trajectoryTurnKey{}).(trajectoryTurn).id)
}
