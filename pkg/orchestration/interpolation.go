// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"fmt"
	"strings"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"google.golang.org/protobuf/proto"
)

// InterpolateVariables replaces {{var}} placeholders in pattern prompts with provided values.
// Returns a new WorkflowPattern with interpolated prompts (does not modify original).
// This is used by the ExecuteWorkflow RPC to inject user-provided variables into workflow prompts.
func InterpolateVariables(pattern *loomv1.WorkflowPattern, vars map[string]string) *loomv1.WorkflowPattern {
	if len(vars) == 0 {
		return pattern // No variables to interpolate
	}

	// Clone the whole pattern so the workflow ID and other fields outside
	// the oneof survive substitution, including on conditional branches.
	out := proto.CloneOf(pattern)
	interpolatePrompts(out, vars)
	return out
}

func interpolatePrompts(pattern *loomv1.WorkflowPattern, vars map[string]string) {
	switch p := pattern.Pattern.(type) {
	case *loomv1.WorkflowPattern_Pipeline:
		interpolatePipeline(p.Pipeline, vars)
	case *loomv1.WorkflowPattern_ForkJoin:
		p.ForkJoin.Prompt = interpolateString(p.ForkJoin.Prompt, vars)
	case *loomv1.WorkflowPattern_Parallel:
		for _, task := range p.Parallel.Tasks {
			task.Prompt = interpolateString(task.Prompt, vars)
		}
	case *loomv1.WorkflowPattern_Debate:
		p.Debate.Topic = interpolateString(p.Debate.Topic, vars)
	case *loomv1.WorkflowPattern_Conditional:
		conditional := p.Conditional
		conditional.ConditionPrompt = interpolateString(conditional.ConditionPrompt, vars)
		for _, branch := range conditional.Branches {
			interpolatePrompts(branch, vars)
		}
		if conditional.DefaultBranch != nil {
			interpolatePrompts(conditional.DefaultBranch, vars)
		}
	case *loomv1.WorkflowPattern_Swarm:
		p.Swarm.Question = interpolateString(p.Swarm.Question, vars)
	case *loomv1.WorkflowPattern_Iterative:
		if p.Iterative.Pipeline != nil {
			interpolatePipeline(p.Iterative.Pipeline, vars)
		}
	case *loomv1.WorkflowPattern_PairProgramming:
		p.PairProgramming.Task = interpolateString(p.PairProgramming.Task, vars)
	case *loomv1.WorkflowPattern_TeacherStudent:
		p.TeacherStudent.Objective = interpolateString(p.TeacherStudent.Objective, vars)
	}
}

func interpolatePipeline(pipeline *loomv1.PipelinePattern, vars map[string]string) {
	pipeline.InitialPrompt = interpolateString(pipeline.InitialPrompt, vars)
	for _, stage := range pipeline.Stages {
		stage.PromptTemplate = interpolateString(stage.PromptTemplate, vars)
		stage.ValidationPrompt = interpolateString(stage.ValidationPrompt, vars)
	}
}

// interpolateString replaces all {{key}} placeholders with corresponding values from vars.
// Example: "Hello {{name}}!" with {"name": "World"} becomes "Hello World!"
func interpolateString(s string, vars map[string]string) string {
	if s == "" || len(vars) == 0 {
		return s
	}

	result := s
	for key, value := range vars {
		placeholder := fmt.Sprintf("{{%s}}", key)
		result = strings.ReplaceAll(result, placeholder, value)
	}

	return result
}
