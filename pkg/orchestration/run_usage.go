// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"sync"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/types"
)

// resultLLMCalls is the number of LLM calls behind one result's cost. A
// producer that predates llm_calls leaves it 0; such a result counts as one
// call, which is what the totals assumed before.
func resultLLMCalls(c *loomv1.AgentExecutionCost) int32 {
	if c.GetLlmCalls() > 0 {
		return c.GetLlmCalls()
	}
	return 1
}

// auxUsage collects the LLM calls of a run that no returned AgentResult
// carries: calls the executor makes itself (a merge, a stage validation, a
// swarm judge, a conditional classifier) and the cost of stage attempts that a
// retry replaced or discarded. Executors are built per run, so one auxUsage
// covers one run. It adds to the run totals only; agent_costs_usd stays the
// sum of the returned results. Safe for concurrent use.
//
// A pipeline checkpoint carries it (WorkflowCheckpoint.carried_usage), so a
// run that suspends at a review gate or on an agent's question and resumes
// still counts these calls, along with the parked turn's own (addParked). The
// iterative executor's restart loop does not carry it yet.
type auxUsage struct {
	mu      sync.Mutex
	costUSD float64
	tokens  int
	calls   int
}

// addCall records one raw LLM call.
func (a *auxUsage) addCall(u types.Usage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.costUSD += u.CostUSD
	a.tokens += u.TotalTokens
	a.calls++
}

// addTurn records every call of one agent turn.
func (a *auxUsage) addTurn(r *agent.Response) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.costUSD += r.TurnUsage.CostUSD
	a.tokens += r.TurnUsage.TotalTokens
	a.calls += r.TurnLLMCalls
}

// addResultCost records the cost of a stage attempt whose AgentResult the
// run discards (a retry replaced it, or the retry failed validation). A nil
// cost carries nothing and is skipped, as calculateCost skips it.
func (a *auxUsage) addResultCost(c *loomv1.AgentExecutionCost) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.costUSD += c.CostUsd
	a.tokens += int(c.TotalTokens)
	a.calls += int(resultLLMCalls(c))
}

// applyTo adds the collected calls to a run's totals.
func (a *auxUsage) applyTo(c *loomv1.WorkflowCost) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c.TotalCostUsd += a.costUSD
	c.TotalTokens += types.SafeInt32(a.tokens)
	c.LlmCalls += types.SafeInt32(a.calls)
}

// addParked records the LLM calls of a turn that parked on a person's
// question. The turn returned no Response, so no AgentResult carries them.
// An older agent that does not count calls reports 0; a parked turn made at
// least the parking call, so it counts as one whenever it reports usage.
func (a *auxUsage) addParked(p *agent.TurnParkedError) {
	if p == nil {
		return
	}
	calls := p.TurnLLMCalls
	if calls == 0 && (p.TurnUsage.TotalTokens > 0 || p.TurnUsage.CostUSD > 0) {
		calls = 1
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.costUSD += p.TurnUsage.CostUSD
	a.tokens += p.TurnUsage.TotalTokens
	a.calls += calls
}

// snapshot is what the collector holds, for a checkpoint. Nil when it holds
// nothing, so a checkpoint with no carried usage stays as it was.
func (a *auxUsage) snapshot() *loomv1.AgentExecutionCost {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls == 0 && a.tokens == 0 && a.costUSD == 0 {
		return nil
	}
	return &loomv1.AgentExecutionCost{
		CostUsd:     a.costUSD,
		TotalTokens: types.SafeInt32(a.tokens),
		LlmCalls:    types.SafeInt32(a.calls),
	}
}

// seed starts the collector from a checkpoint's carried usage, so a resumed
// run counts what the run used before it suspended.
func (a *auxUsage) seed(c *loomv1.AgentExecutionCost) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.costUSD += c.GetCostUsd()
	a.tokens += int(c.GetTotalTokens())
	a.calls += int(c.GetLlmCalls())
}
