// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package failurerecovery

import (
	"context"
	"testing"

	"github.com/teradata-labs/loom/pkg/observability"
)

// The LLM abstractor must not be used when memory is not user-scoped: its text
// is only a denylist-gated best effort, so shared memory holds rule output only.
func TestNewEngine_LLMAbstractorRequiresUserScoped(t *testing.T) {
	cases := []struct {
		name       string
		userScoped bool
		wantLLM    bool
	}{
		{"not user scoped keeps rule abstractor", false, false},
		{"user scoped uses the LLM abstractor", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := llmConfig()
			cfg.UserScoped = tc.userScoped
			model := &fakeLessonModel{content: `{"problem":"p","solution":"s"}`}
			e := NewEngine(&fakeStore{}, nil, cfg, WithLLMAbstractor(model))

			_, isLLM := e.abstractor.(*llmAbstractor)
			if isLLM != tc.wantLLM {
				t.Fatalf("LLM abstractor in use = %v, want %v", isLLM, tc.wantLLM)
			}
		})
	}
}

// Background lesson drafting runs on its own span, and Wait drains it, so the
// span is complete once Wait returns.
func TestLearnAsync_RecordsOwnSpanAndWaitDrains(t *testing.T) {
	tracer := observability.NewMockTracer()
	store := &fakeStore{}
	model := &fakeLessonModel{content: `{"problem":"unquoted identifier caused a syntax error","solution":"escape the identifier"}`}
	e := NewEngine(store, nil, llmConfig(), WithLLMAbstractor(model), WithTracer(tracer))

	e.OnToolFailure(testSession, ClassGuardrail, "run_sql", "boom")
	e.OnToolSuccess(context.Background(), testAgent, testSession, "run_sql", nil)
	e.Wait()

	spans := tracer.GetSpansByName("failure_recovery.learn")
	if len(spans) != 1 {
		t.Fatalf("want 1 failure_recovery.learn span, got %d", len(spans))
	}
	if store.count() != 1 {
		t.Fatalf("want 1 stored lesson, got %d", store.count())
	}
}

// A nil tracer must leave learning working (no span, no panic).
func TestLearnAsync_NoTracer(t *testing.T) {
	store := &fakeStore{}
	e := NewEngine(store, nil, enabledConfig(), WithTracer(nil))

	e.OnToolFailure(testSession, ClassToolExec, "run_sql", `syntax error at or near "from"`)
	e.OnToolSuccess(context.Background(), testAgent, testSession, "run_sql", nil)
	e.Wait()

	if store.count() != 1 {
		t.Fatalf("want 1 stored lesson, got %d", store.count())
	}
}
