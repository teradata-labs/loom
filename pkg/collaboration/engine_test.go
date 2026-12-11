// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package collaboration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
)

// errPatternBroke is what failingRunner ends a pattern with.
var errPatternBroke = errors.New("the pattern broke")

// failingRunner is a pattern runner that fails. The pair-programming and
// teacher-student orchestrators are placeholders that return no error, so a
// test of a failure of those kinds puts this in their place.
type failingRunner[C any] struct{}

func (failingRunner[C]) Execute(context.Context, C) (*loomv1.WorkflowResult, error) {
	return nil, errPatternBroke
}

// A collaboration pattern that fails marks the workflow.execution span of
// Engine.Execute with the error; one that ends leaves the span unset. For a
// debate, a pair-programming and a teacher-student pattern this is the only
// workflow.execution span of the run: Orchestrator.ExecutePattern hands them
// to the engine before it opens its own. Before, the span ended unset for
// every failure, so a trace showed a failed pattern as a success.
func TestEngineMarksItsSpanWhenAPatternFails(t *testing.T) {
	t.Parallel()
	debate := func(agents ...string) *loomv1.WorkflowPattern {
		return &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Debate{
			Debate: &loomv1.DebatePattern{Topic: "indexes or partitions", AgentIds: agents, Rounds: 1}}}
	}
	pair := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_PairProgramming{
		PairProgramming: &loomv1.PairProgrammingPattern{Task: "write the handler"}}}
	teach := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_TeacherStudent{
		TeacherStudent: &loomv1.TeacherStudentPattern{Objective: "joins"}}}
	swarm := &loomv1.WorkflowPattern{Pattern: &loomv1.WorkflowPattern_Swarm{
		Swarm: &loomv1.SwarmPattern{Question: "which index", AgentIds: []string{"a1"}}}}

	for _, tc := range []struct {
		name    string
		pattern *loomv1.WorkflowPattern
		// breaks puts a runner that fails in the place of the pattern's own.
		breaks func(e *Engine)
		// wantErr is a part of the error the pattern ends on; "" is a
		// pattern that ends.
		wantErr string
		kind    string
	}{
		{name: "a debate that ends", pattern: debate("a1", "a2"), kind: "debate"},
		{name: "a debate with one agent", pattern: debate("a1"), kind: "debate",
			wantErr: "debate requires at least 2 agents"},
		{name: "a debate whose agent is not found", pattern: debate("a1", "missing"), kind: "debate",
			wantErr: `no agent "missing"`},
		{name: "a pair-programming pattern that ends", pattern: pair, kind: "pair_programming"},
		{name: "a pair-programming pattern that fails", pattern: pair, kind: "pair_programming",
			breaks:  func(e *Engine) { e.pairProgrammer = failingRunner[*loomv1.PairProgrammingPattern]{} },
			wantErr: errPatternBroke.Error()},
		{name: "a teacher-student pattern that ends", pattern: teach, kind: "teacher_student"},
		{name: "a teacher-student pattern that fails", pattern: teach, kind: "teacher_student",
			breaks:  func(e *Engine) { e.teacherStudent = failingRunner[*loomv1.TeacherStudentPattern]{} },
			wantErr: errPatternBroke.Error()},
		{name: "a swarm with one agent", pattern: swarm, kind: "swarm",
			wantErr: "swarm requires at least 2 agents"},
		{name: "a pattern that is not a collaboration", pattern: &loomv1.WorkflowPattern{}, kind: "unknown",
			wantErr: "unsupported collaboration pattern"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := observability.NewMockTracer()
			core, logs := observer.New(zap.ErrorLevel)
			provider := mapProvider{agents: map[string]*agent.Agent{
				"a1": agent.NewAgent(nil, positionLLM{"use indexes"}, agent.WithName("a1")),
				"a2": agent.NewAgent(nil, positionLLM{"use partitions"}, agent.WithName("a2")),
			}}
			engine := NewEngineWithObservability(provider, tracer, zap.New(core))
			if tc.breaks != nil {
				tc.breaks(engine)
			}

			result, err := engine.Execute(context.Background(), tc.pattern)
			if tc.wantErr == "" {
				require.NoError(t, err, "precondition: the pattern ends")
				require.NotNil(t, result, "precondition: the pattern has a result")
			} else {
				require.ErrorContains(t, err, tc.wantErr, "precondition: the pattern ends on the error of this case")
				require.Nil(t, result, "precondition: a failed pattern has no result")
			}

			spans := tracer.GetSpansByName(observability.SpanWorkflowExecution)
			require.Len(t, spans, 1, "Engine.Execute opens one workflow.execution span")
			span := spans[0]
			require.False(t, span.EndTime.IsZero(), "the span is ended")
			assert.Equal(t, tc.kind, span.Attributes["pattern_type"], "the span names the kind of pattern")
			if tc.wantErr == "" {
				assert.NotEqual(t, observability.StatusError, span.Status.Code, "a pattern that ends does not mark the span as a failure")
				assert.NotContains(t, span.Attributes, observability.AttrErrorMessage, "a pattern that ends puts no error on the span")
				assert.Zero(t, logs.Len(), "a pattern that ends logs nothing at Error level")
				return
			}
			assert.Equal(t, observability.StatusError, span.Status.Code, "the span is marked with the failure")
			assert.Equal(t, err.Error(), span.Status.Message, "the span carries the error the caller gets")
			assert.Equal(t, err.Error(), span.Attributes[observability.AttrErrorMessage], "the span has the error message as an attribute")
			if tc.breaks != nil {
				assert.ErrorIs(t, err, errPatternBroke, "the error of the pattern stays reachable")
			}
		})
	}
}
