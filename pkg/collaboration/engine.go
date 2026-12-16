// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package collaboration

import (
	"context"
	"fmt"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/observability"
	"go.uber.org/zap"
)

// AgentProvider retrieves agents by ID.
// This interface allows different agent sources (registry, orchestrator, etc.)
type AgentProvider interface {
	// GetAgent retrieves an agent by ID.
	// Context parameter allows for cancellation and deadlines.
	GetAgent(ctx context.Context, id string) (*agent.Agent, error)
}

// patternRunner runs one collaboration pattern whose configuration is a C.
// Engine holds its pair-programming and teacher-student orchestrators as
// runners, so that a test can put a runner that fails in their place: both
// orchestrators are placeholders that return no error, and the engine's
// handling of a failure must hold for them when they get one.
type patternRunner[C any] interface {
	Execute(ctx context.Context, config C) (*loomv1.WorkflowResult, error)
}

// Engine orchestrates multi-agent collaboration patterns.
// It dispatches to specialized orchestrators based on pattern type.
type Engine struct {
	provider       AgentProvider
	tracer         observability.Tracer
	logger         *zap.Logger
	debater        *DebateOrchestrator
	swarm          *SwarmOrchestrator
	pairProgrammer patternRunner[*loomv1.PairProgrammingPattern]
	teacherStudent patternRunner[*loomv1.TeacherStudentPattern]
}

// NewEngine creates a new collaboration engine.
func NewEngine(provider AgentProvider) *Engine {
	return NewEngineWithObservability(provider, observability.NewNoOpTracer(), zap.NewNop())
}

// NewEngineWithObservability creates a new collaboration engine with observability.
func NewEngineWithObservability(provider AgentProvider, tracer observability.Tracer, logger *zap.Logger) *Engine {
	return &Engine{
		provider:       provider,
		tracer:         tracer,
		logger:         logger,
		debater:        NewDebateOrchestratorWithObservability(provider, tracer, logger),
		swarm:          NewSwarmOrchestratorWithObservability(provider, tracer, logger),
		pairProgrammer: NewPairProgrammingOrchestrator(provider),
		teacherStudent: NewTeacherStudentOrchestrator(provider),
	}
}

// Execute runs a collaboration pattern and returns detailed results.
func (e *Engine) Execute(ctx context.Context, pattern *loomv1.WorkflowPattern) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	// Start tracing
	ctx, span := e.tracer.StartSpan(ctx, observability.SpanWorkflowExecution)
	defer e.tracer.EndSpan(span)

	patternType := getCollaborationPatternType(pattern)
	if span != nil {
		span.SetAttribute("pattern_type", patternType)
		span.SetAttribute("collaboration", "true")
	}

	e.logger.Info("Starting collaboration execution",
		zap.String("pattern_type", patternType))

	var result *loomv1.WorkflowResult
	var err error

	switch p := pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Debate:
		result, err = e.debater.Execute(ctx, p.Debate)
	case *loomv1.WorkflowPattern_Swarm:
		result, err = e.swarm.Execute(ctx, p.Swarm)
	case *loomv1.WorkflowPattern_PairProgramming:
		result, err = e.pairProgrammer.Execute(ctx, p.PairProgramming)
	case *loomv1.WorkflowPattern_TeacherStudent:
		result, err = e.teacherStudent.Execute(ctx, p.TeacherStudent)
	default:
		err = fmt.Errorf("unsupported collaboration pattern: %T", p)
		recordPatternError(span, err)
		return nil, err
	}

	if err != nil {
		e.logger.Error("Collaboration execution failed",
			zap.String("pattern_type", patternType),
			zap.Error(err))
		err = fmt.Errorf("collaboration execution failed: %w", err)
		// The span of the whole pattern says how it ended. Without this a
		// failed pattern showed as a success at the top span of its trace.
		recordPatternError(span, err)
		return nil, err
	}

	// Calculate total duration
	result.DurationMs = time.Since(startTime).Milliseconds()

	e.logger.Info("Collaboration completed",
		zap.String("pattern_type", patternType),
		zap.Int64("duration_ms", result.DurationMs),
		zap.Float64("total_cost_usd", result.Cost.TotalCostUsd))

	return result, nil
}

// recordPatternError marks the workflow.execution span of a collaboration
// pattern that ended on err, with the error the caller gets. Execute calls it
// before it returns an error: an orchestrator's error, and a pattern that is
// not a collaboration pattern.
//
// It is the rule of Orchestrator.ExecutePattern (pkg/orchestration), which
// hands a debate, a pair-programming and a teacher-student pattern to this
// engine before it opens its own workflow.execution span: this span is the
// only one of that name for those runs. That rule leaves the span of a park
// (*orchestration.WorkflowSuspended) unset. Nothing is left unset here: no
// collaboration pattern has a gate or a checkpoint, so none returns a park,
// and this package cannot name that type (pkg/orchestration imports this
// package).
func recordPatternError(span *observability.Span, err error) {
	if span == nil || err == nil {
		return
	}
	span.RecordError(err)
}

// getCollaborationPatternType returns a string representation of the collaboration pattern type.
func getCollaborationPatternType(pattern *loomv1.WorkflowPattern) string {
	switch pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Debate:
		return "debate"
	case *loomv1.WorkflowPattern_Swarm:
		return "swarm"
	case *loomv1.WorkflowPattern_PairProgramming:
		return "pair_programming"
	case *loomv1.WorkflowPattern_TeacherStudent:
		return "teacher_student"
	default:
		return "unknown"
	}
}
