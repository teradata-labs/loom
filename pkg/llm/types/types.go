// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package types provides type aliases for backward compatibility.
// The actual types are now defined in github.com/teradata-labs/loom/pkg/types
// to break import cycles between pkg/agent and pkg/llm packages.
package types

import (
	"github.com/teradata-labs/loom/pkg/types"
)

// Type aliases for backward compatibility.
// Code that imports pkg/llm/types will continue to work.
type ToolCall = types.ToolCall
type Message = types.Message
type ThinkingBlock = types.ThinkingBlock
type Usage = types.Usage
type LLMResponse = types.LLMResponse
type LLMProvider = types.LLMProvider
type HealthChecker = types.HealthChecker
type MaxTokensReporter = types.MaxTokensReporter

// ThinkingSuppressionReporter re-exports types.ThinkingSuppressionReporter.
type ThinkingSuppressionReporter = types.ThinkingSuppressionReporter

// Thinking forms re-exported from types (ThinkingSuppressionReporter.ThinkingForm).
const (
	ThinkingFormNone      = types.ThinkingFormNone
	ThinkingFormAdaptive  = types.ThinkingFormAdaptive
	ThinkingFormBudget    = types.ThinkingFormBudget
	ThinkingFormReasoning = types.ThinkingFormReasoning
	ThinkingFormUnknown   = types.ThinkingFormUnknown
)

type TokenCallback = types.TokenCallback
type StreamingLLMProvider = types.StreamingLLMProvider

// ToolInputProgress describes a tool call whose arguments are still streaming.
type ToolInputProgress = types.ToolInputProgress

// Stream-activity hook for deltas that never reach TokenCallback (tool-input
// JSON, reasoning text). See types.WithStreamActivity.
var (
	WithStreamActivity      = types.WithStreamActivity
	NotifyStreamActivity    = types.NotifyStreamActivity
	WithToolInputProgress   = types.WithToolInputProgress
	NotifyToolInputProgress = types.NotifyToolInputProgress
	WithThinkingDelta       = types.WithThinkingDelta
	NotifyThinkingDelta     = types.NotifyThinkingDelta
)
