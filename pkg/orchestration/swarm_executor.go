// Copyright © 2026 Teradata Corporation - All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package orchestration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/decision"
	"github.com/teradata-labs/loom/pkg/decision/sites"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// SwarmExecutor executes a swarm pattern (collective voting).
type SwarmExecutor struct {
	orchestrator *Orchestrator
	pattern      *loomv1.SwarmPattern
	workflowID   string
	// aux collects the LLM calls this executor makes itself (run_usage.go).
	aux auxUsage
}

// NewSwarmExecutor creates a new swarm executor.
func NewSwarmExecutor(orchestrator *Orchestrator, pattern *loomv1.SwarmPattern, workflowID string) *SwarmExecutor {
	return &SwarmExecutor{
		orchestrator: orchestrator,
		pattern:      pattern,
		workflowID:   workflowID,
	}
}

// Execute runs the swarm pattern and returns the voting result.
func (e *SwarmExecutor) Execute(ctx context.Context) (*loomv1.WorkflowResult, error) {
	startTime := time.Now()

	// Use the workflow ID provided at construction (stable or random)
	workflowID := e.workflowID

	// Start workflow-level span
	ctx, workflowSpan := e.orchestrator.tracer.StartSpan(ctx, "workflow.swarm")
	defer e.orchestrator.tracer.EndSpan(workflowSpan)

	if workflowSpan != nil {
		workflowSpan.SetAttribute("workflow.type", "swarm")
		workflowSpan.SetAttribute("workflow.id", workflowID)
		workflowSpan.SetAttribute("swarm.question", truncateForLog(e.pattern.Question, 100))
		workflowSpan.SetAttribute("swarm.agent_count", fmt.Sprintf("%d", len(e.pattern.AgentIds)))
		workflowSpan.SetAttribute("swarm.strategy", e.pattern.Strategy.String())
		workflowSpan.SetAttribute("swarm.share_votes", fmt.Sprintf("%t", e.pattern.ShareVotes))
	}

	e.orchestrator.logger.Info("Starting swarm voting execution",
		zap.String("question", truncateForLog(e.pattern.Question, 100)),
		zap.Int("agents", len(e.pattern.AgentIds)),
		zap.String("strategy", e.pattern.Strategy.String()))

	// Validate agents exist
	for _, agentID := range e.pattern.AgentIds {
		if _, err := e.orchestrator.GetAgent(ctx, agentID); err != nil {
			return nil, fmt.Errorf("agent not found: %s: %w", agentID, err)
		}
	}

	// Execute voting (parallel or sequential based on share_votes)
	var votes []*loomv1.SwarmVote
	var modelsUsed map[string]string
	var voteCosts map[string]*loomv1.AgentExecutionCost
	var err error

	if e.pattern.ShareVotes {
		// Sequential voting - agents see previous votes
		votes, modelsUsed, voteCosts, err = e.executeSequentialVoting(ctx, workflowID)
	} else {
		// Parallel voting - independent votes
		votes, modelsUsed, voteCosts, err = e.executeVoting(ctx, workflowID)
	}

	if err != nil {
		return nil, fmt.Errorf("voting execution failed: %w", err)
	}

	// Aggregate votes based on strategy
	result, err := e.aggregateVotes(ctx, votes)
	if err != nil {
		return nil, fmt.Errorf("vote aggregation failed: %w", err)
	}

	// Format swarm result as agent results
	agentResults := e.formatAgentResults(votes, voteCosts)

	// Calculate total cost
	cost := e.calculateCost(agentResults)

	duration := time.Since(startTime)
	e.orchestrator.logger.Info("Swarm voting completed",
		zap.Duration("duration", duration),
		zap.String("decision", result.Decision),
		zap.Bool("threshold_met", result.ThresholdMet),
		zap.Float64("total_cost_usd", cost.TotalCostUsd))

	return &loomv1.WorkflowResult{
		PatternType:  "swarm",
		AgentResults: agentResults,
		MergedOutput: result.Decision,
		Metadata: map[string]string{
			"agent_count":        fmt.Sprintf("%d", len(e.pattern.AgentIds)),
			"voting_strategy":    e.pattern.Strategy.String(),
			"threshold_met":      fmt.Sprintf("%t", result.ThresholdMet),
			"average_confidence": fmt.Sprintf("%.2f", result.AverageConfidence),
		},
		DurationMs: duration.Milliseconds(),
		Cost:       cost,
		ModelsUsed: modelsUsed,
	}, nil
}

// executeSequentialVoting runs agents sequentially, sharing previous votes (collaborative voting).
func (e *SwarmExecutor) executeSequentialVoting(ctx context.Context, workflowID string) ([]*loomv1.SwarmVote, map[string]string, map[string]*loomv1.AgentExecutionCost, error) {
	votes := make([]*loomv1.SwarmVote, 0, len(e.pattern.AgentIds))
	modelsUsed := make(map[string]string)
	voteCosts := make(map[string]*loomv1.AgentExecutionCost)

	// Vote sequentially
	for idx, agentID := range e.pattern.AgentIds {
		// Create vote span
		voteCtx, voteSpan := e.orchestrator.tracer.StartSpan(ctx, fmt.Sprintf("swarm.vote.%d", idx+1))
		if voteSpan != nil {
			voteSpan.SetAttribute("vote.number", fmt.Sprintf("%d", idx+1))
			voteSpan.SetAttribute("vote.agent_id", agentID)
			voteSpan.SetAttribute("collaborative", "true")
		}

		// Collect vote with previous votes visible
		vote, model, cost, err := e.collectVoteWithContext(voteCtx, workflowID, agentID, idx+1, votes)
		e.orchestrator.tracer.EndSpan(voteSpan)

		if err != nil {
			e.orchestrator.logger.Error("Collaborative vote collection failed",
				zap.String("agent_id", agentID),
				zap.Int("vote_number", idx+1),
				zap.Error(err))
			return nil, nil, nil, fmt.Errorf("agent %s: %w", agentID, err)
		}

		votes = append(votes, vote)
		voteCosts[agentID] = cost

		if model != "" {
			modelsUsed[agentID] = model
		}

		e.orchestrator.logger.Debug("Collaborative vote collected",
			zap.String("agent_id", agentID),
			zap.String("choice", vote.Choice),
			zap.Float32("confidence", vote.Confidence))
	}

	return votes, modelsUsed, voteCosts, nil
}

// executeVoting runs all agents in parallel to collect votes (independent voting).
func (e *SwarmExecutor) executeVoting(ctx context.Context, workflowID string) ([]*loomv1.SwarmVote, map[string]string, map[string]*loomv1.AgentExecutionCost, error) {
	var wg sync.WaitGroup
	var modelsMu sync.Mutex
	votesChan := make(chan *loomv1.SwarmVote, len(e.pattern.AgentIds))
	// voteErrs has one slot for each voter: the voter's error, or nil.
	voteErrs := make([]error, len(e.pattern.AgentIds))
	costsChan := make(chan struct {
		agentID string
		cost    *loomv1.AgentExecutionCost
	}, len(e.pattern.AgentIds))
	modelsUsed := make(map[string]string)

	// Launch goroutine for each agent
	for idx, agentID := range e.pattern.AgentIds {
		wg.Add(1)
		go func(voteIdx int, id string) {
			defer wg.Done()

			// The voter starts as failed, as a tool does in pkg/agent's
			// dispatchBatch. A goroutine that ends through runtime.Goexit
			// returns nothing and recover does not see it; without this the
			// swarm decides with one vote fewer. A voter that returns
			// overwrites the slot below.
			voteErrs[voteIdx] = fmt.Errorf("agent %s: %w", id, &agentNoResultError{agentID: id})

			// Collect the vote under its span. A panic of the agent comes
			// back as this voter's error (runAgentBranch), so it fails the
			// vote below like any other failed voter.
			var vote *loomv1.SwarmVote
			var model string
			var cost *loomv1.AgentExecutionCost
			err := e.orchestrator.runAgentBranch(ctx, fmt.Sprintf("swarm.vote.%d", voteIdx+1), id,
				func(voteCtx context.Context, voteSpan *observability.Span) error {
					if voteSpan != nil {
						voteSpan.SetAttribute("vote.number", fmt.Sprintf("%d", voteIdx+1))
						voteSpan.SetAttribute("vote.agent_id", id)
					}
					var voteErr error
					vote, model, cost, voteErr = e.collectVote(voteCtx, workflowID, id, voteIdx+1)
					return voteErr
				})

			if err != nil {
				e.orchestrator.logger.Error("Vote collection failed",
					zap.String("agent_id", id),
					zap.Error(err))
				voteErrs[voteIdx] = fmt.Errorf("agent %s: %w", id, err)
				return
			}
			voteErrs[voteIdx] = nil

			votesChan <- vote
			costsChan <- struct {
				agentID string
				cost    *loomv1.AgentExecutionCost
			}{id, cost}

			// Track model used
			if model != "" {
				modelsMu.Lock()
				modelsUsed[id] = model
				modelsMu.Unlock()
			}
		}(idx, agentID)
	}

	// Wait for all votes
	wg.Wait()
	close(votesChan)
	close(costsChan)

	// Check for errors: the first failed voter, in configured order
	for _, err := range voteErrs {
		if err != nil {
			return nil, nil, nil, err
		}
	}

	// Collect all votes
	votes := make([]*loomv1.SwarmVote, 0, len(e.pattern.AgentIds))
	for vote := range votesChan {
		votes = append(votes, vote)
	}

	// Collect all costs
	voteCosts := make(map[string]*loomv1.AgentExecutionCost)
	for costInfo := range costsChan {
		voteCosts[costInfo.agentID] = costInfo.cost
	}

	return votes, modelsUsed, voteCosts, nil
}

// chatUnderAgentSpan runs a voter's chat under its swarm.agent.<id> span,
// with attrs on the span beside agent.id. collectVote and
// collectVoteWithContext call it. The span's end is deferred, so the span
// ends on every exit: a voter that panics or ends its goroutine would
// otherwise leave it open, and an open span is never exported.
func (e *SwarmExecutor) chatUnderAgentSpan(ctx context.Context, agt *agent.Agent, agentID, sessionID, prompt string, attrs map[string]string) (*agent.Response, error) {
	ctx, agentSpan := e.orchestrator.tracer.StartSpan(ctx, fmt.Sprintf("swarm.agent.%s", agentID))
	defer e.orchestrator.tracer.EndSpan(agentSpan)
	if agentSpan != nil {
		agentSpan.SetAttribute("agent.id", agentID)
		for k, v := range attrs {
			agentSpan.SetAttribute(k, v)
		}
	}
	return agt.Chat(ctx, sessionID, prompt)
}

// collectVoteWithContext executes an agent with previous votes visible (collaborative voting).
func (e *SwarmExecutor) collectVoteWithContext(ctx context.Context, workflowID, agentID string, voteNumber int, previousVotes []*loomv1.SwarmVote) (*loomv1.SwarmVote, string, *loomv1.AgentExecutionCost, error) {
	// Get agent
	agt, err := e.orchestrator.GetAgent(ctx, agentID)
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to get agent: %w", err)
	}

	// Build voting prompt with previous votes
	prompt := e.buildCollaborativeVotingPrompt(agentID, voteNumber, previousVotes)

	// Create unique session ID
	sessionID := fmt.Sprintf("%s-vote-%d", workflowID, voteNumber)

	// Execute agent. The agent span ends before the retry below, which runs
	// under ctx, the span's parent.
	response, err := e.chatUnderAgentSpan(ctx, agt, agentID, sessionID, prompt, map[string]string{
		"vote.number":    fmt.Sprintf("%d", voteNumber),
		"previous_votes": fmt.Sprintf("%d", len(previousVotes)),
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("agent chat failed: %w", err)
	}

	// Parse vote from output
	vote := e.parseVote(agentID, response.Content)

	// Retry if vote parsing failed and retry policy is configured
	if !isValidVote(vote, response.Content) && e.pattern.RetryPolicy != nil && e.pattern.RetryPolicy.MaxRetries > 0 {
		retryVote := e.retryVoteCollection(ctx, workflowID, agentID, voteNumber, response.Content)
		if retryVote != nil {
			vote = retryVote
		}
	}

	// Get model info from agent
	modelName := agt.GetLLMModel()

	// Build cost info
	cost := &loomv1.AgentExecutionCost{
		TotalTokens:  types.SafeInt32(response.TurnUsage.TotalTokens),
		InputTokens:  types.SafeInt32(response.TurnUsage.InputTokens),
		OutputTokens: types.SafeInt32(response.TurnUsage.OutputTokens),
		CostUsd:      response.TurnUsage.CostUSD,
		LlmCalls:     types.SafeInt32(response.TurnLLMCalls),
	}

	return vote, modelName, cost, nil
}

// collectVote executes a single agent to collect its vote (independent voting).
func (e *SwarmExecutor) collectVote(ctx context.Context, workflowID, agentID string, voteNumber int) (*loomv1.SwarmVote, string, *loomv1.AgentExecutionCost, error) {
	// Get agent
	agt, err := e.orchestrator.GetAgent(ctx, agentID)
	if err != nil {
		return nil, "", nil, fmt.Errorf("failed to get agent: %w", err)
	}

	// Build voting prompt
	prompt := e.buildVotingPrompt(agentID, voteNumber)

	// Create unique session ID
	sessionID := fmt.Sprintf("%s-vote-%d", workflowID, voteNumber)

	// Execute agent. The agent span ends before the retry below, which runs
	// under ctx, the span's parent.
	response, err := e.chatUnderAgentSpan(ctx, agt, agentID, sessionID, prompt, map[string]string{
		"vote.number": fmt.Sprintf("%d", voteNumber),
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("agent chat failed: %w", err)
	}

	// Parse vote from output
	vote := e.parseVote(agentID, response.Content)

	// Retry if vote parsing failed and retry policy is configured
	if !isValidVote(vote, response.Content) && e.pattern.RetryPolicy != nil && e.pattern.RetryPolicy.MaxRetries > 0 {
		retryVote := e.retryVoteCollection(ctx, workflowID, agentID, voteNumber, response.Content)
		if retryVote != nil {
			vote = retryVote
		}
	}

	// Get model info from agent
	modelName := agt.GetLLMModel()

	// Build cost info
	cost := &loomv1.AgentExecutionCost{
		TotalTokens:  types.SafeInt32(response.TurnUsage.TotalTokens),
		InputTokens:  types.SafeInt32(response.TurnUsage.InputTokens),
		OutputTokens: types.SafeInt32(response.TurnUsage.OutputTokens),
		CostUsd:      response.TurnUsage.CostUSD,
		LlmCalls:     types.SafeInt32(response.TurnLLMCalls),
	}

	return vote, modelName, cost, nil
}

// buildCollaborativeVotingPrompt constructs a prompt with previous votes visible.
func (e *SwarmExecutor) buildCollaborativeVotingPrompt(agentID string, voteNumber int, previousVotes []*loomv1.SwarmVote) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Cast a vote (vote #%d) on the question below, with sight of the votes already cast.\n\n", voteNumber))
	sb.WriteString(fmt.Sprintf("Question: %s\n\n", e.pattern.Question))
	sb.WriteString(votingStandpoint)

	// Include previous votes
	if len(previousVotes) > 0 {
		sb.WriteString("Previous votes from other agents:\n")
		for i, vote := range previousVotes {
			sb.WriteString(fmt.Sprintf("%d. Agent %s voted: %s (confidence: %.2f)\n", i+1, vote.AgentId, vote.Choice, vote.Confidence))
			if vote.Reasoning != "" {
				// Truncate long reasoning
				reasoning := vote.Reasoning
				if len(reasoning) > 100 {
					reasoning = reasoning[:100] + "..."
				}
				sb.WriteString(fmt.Sprintf("   Reasoning: %s\n", reasoning))
			}
		}
		sb.WriteString("\n")
	}

	sb.WriteString("Weigh the previous votes' reasoning, then reply in exactly this format:\n\n")
	sb.WriteString("VOTE: <your choice>\n")
	sb.WriteString("CONFIDENCE: <0.0-1.0>\n")
	sb.WriteString("REASONING: <your reasoning>\n\n")
	sb.WriteString("The VOTE is a single, clear answer to the question, spelled as the question spells it.\n")
	sb.WriteString("Confidence is a number between 0.0 (no confidence) and 1.0 (complete confidence).\n")
	sb.WriteString("Give the reasoning behind your vote, including what in the previous votes you weighed.\n")

	return sb.String()
}

// votingStandpoint is the one instruction every voting prompt carries about
// how to vote. The standpoint comes from the agent's own instructions; the
// swarm does not assign one. Without it, voters configured to take opposite
// sides voted the same way in 34 of 40 swarms on the rig, because the prompt
// read as "evaluate the question", which every voter did on the merits.
const votingStandpoint = "Vote from the standpoint set out in your own instructions. Where those instructions assign you a side or a preference, vote for it and argue for it honestly, even if you would personally choose otherwise. Each voter answers independently; disagreeing with other voters is expected.\n\n"

// buildVotingPrompt constructs the prompt for an agent to cast an independent vote.
func (e *SwarmExecutor) buildVotingPrompt(agentID string, voteNumber int) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Cast an independent vote (vote #%d) on the question below.\n\n", voteNumber))
	sb.WriteString(fmt.Sprintf("Question: %s\n\n", e.pattern.Question))
	sb.WriteString(votingStandpoint)
	sb.WriteString("Reply in exactly this format:\n\n")
	sb.WriteString("VOTE: <your choice>\n")
	sb.WriteString("CONFIDENCE: <0.0-1.0>\n")
	sb.WriteString("REASONING: <your reasoning>\n\n")
	sb.WriteString("The VOTE is a single, clear answer to the question, spelled as the question spells it.\n")
	sb.WriteString("Confidence is a number between 0.0 (no confidence) and 1.0 (complete confidence).\n")
	sb.WriteString("Give the reasoning behind your vote.\n")

	return sb.String()
}

// parseVote extracts voting information from agent output.
func (e *SwarmExecutor) parseVote(agentID, output string) *loomv1.SwarmVote {
	vote := &loomv1.SwarmVote{
		AgentId:    agentID,
		Choice:     "abstain",
		Confidence: 0.5,
		Reasoning:  output,
	}

	lines := strings.Split(output, "\n")
	reasoningLines := make([]string, 0)
	inReasoning := false

	for _, line := range lines {
		line = strings.TrimSpace(line)
		lineUpper := strings.ToUpper(line)

		if strings.HasPrefix(lineUpper, "VOTE:") {
			// Extract choice (case-insensitive)
			vote.Choice = strings.TrimSpace(line[5:]) // Skip "VOTE:"
			inReasoning = false
		} else if strings.HasPrefix(lineUpper, "CONFIDENCE:") {
			// Extract confidence (case-insensitive)
			confStr := strings.TrimSpace(line[11:]) // Skip "CONFIDENCE:"
			var conf float32
			n, _ := fmt.Sscanf(confStr, "%f", &conf)
			// Only update confidence if parsing succeeded and value is valid
			if n == 1 && conf >= 0.0 && conf <= 1.0 {
				vote.Confidence = conf
			}
			inReasoning = false
		} else if strings.HasPrefix(lineUpper, "REASONING:") {
			// Extract reasoning (case-insensitive)
			reasoningText := strings.TrimSpace(line[10:]) // Skip "REASONING:"
			if reasoningText != "" {
				reasoningLines = append(reasoningLines, reasoningText)
			}
			inReasoning = true
		} else if inReasoning && line != "" {
			// Continue collecting multiline reasoning
			reasoningLines = append(reasoningLines, line)
		}
	}

	// Join multiline reasoning
	if len(reasoningLines) > 0 {
		vote.Reasoning = strings.Join(reasoningLines, "\n")
	}

	return vote
}

// aggregateVotes applies the voting strategy to determine the result.
func (e *SwarmExecutor) aggregateVotes(ctx context.Context, votes []*loomv1.SwarmVote) (*loomv1.SwarmResult, error) {
	if len(votes) == 0 {
		return nil, fmt.Errorf("no votes collected")
	}

	// Count votes and track distribution
	voteDistribution := make(map[string]int32)
	var totalConfidence float32
	for _, vote := range votes {
		voteDistribution[vote.Choice]++
		totalConfidence += vote.Confidence
	}

	avgConfidence := totalConfidence / float32(len(votes))

	// Apply voting strategy
	decision, thresholdMet := e.applyVotingStrategy(votes, voteDistribution)

	// Check for tie and invoke judge if needed
	if e.pattern.JudgeAgentId != "" && e.hasTie(voteDistribution) {
		e.orchestrator.logger.Info("Tie detected, invoking judge agent",
			zap.String("judge_agent_id", e.pattern.JudgeAgentId))

		judgeDecision, err := e.breakTie(ctx, votes, voteDistribution)
		if err != nil {
			e.orchestrator.logger.Warn("Judge invocation failed, using original decision",
				zap.Error(err))
		} else {
			e.orchestrator.logger.Info("Judge decision received",
				zap.String("original_decision", decision),
				zap.String("judge_decision", judgeDecision))
			decision = judgeDecision
			// Recalculate threshold for judge's decision
			if count, ok := voteDistribution[decision]; ok {
				thresholdMet = count > (types.SafeInt32(len(votes)) / 2)
			}
		}
	}

	// Generate consensus analysis
	consensusAnalysis := e.generateConsensusAnalysis(votes, voteDistribution, decision)

	return &loomv1.SwarmResult{
		Decision:          decision,
		Votes:             votes,
		VoteDistribution:  voteDistribution,
		AverageConfidence: avgConfidence,
		ThresholdMet:      thresholdMet,
		ConsensusAnalysis: consensusAnalysis,
	}, nil
}

// applyVotingStrategy determines the winning choice based on the configured strategy.
func (e *SwarmExecutor) applyVotingStrategy(votes []*loomv1.SwarmVote, distribution map[string]int32) (string, bool) {
	totalVotes := types.SafeInt32(len(votes))

	// Find the choice with most votes
	var winningChoice string
	var maxVotes int32
	for choice, count := range distribution {
		if count > maxVotes {
			maxVotes = count
			winningChoice = choice
		}
	}

	// Apply strategy-specific threshold
	var thresholdMet bool
	switch e.pattern.Strategy {
	case loomv1.VotingStrategy_MAJORITY:
		// Simple majority (>50%)
		thresholdMet = maxVotes > (totalVotes / 2)

	case loomv1.VotingStrategy_SUPERMAJORITY:
		// Supermajority (>=2/3)
		thresholdMet = maxVotes >= ((totalVotes * 2) / 3)

	case loomv1.VotingStrategy_UNANIMOUS:
		// Unanimous (100%)
		thresholdMet = maxVotes == totalVotes

	case loomv1.VotingStrategy_WEIGHTED:
		// Weighted by confidence - check if confidence threshold met
		var weightedScore float32
		for _, vote := range votes {
			if vote.Choice == winningChoice {
				weightedScore += vote.Confidence
			}
		}
		avgWeightedConf := weightedScore / float32(maxVotes)
		thresholdMet = avgWeightedConf >= e.pattern.ConfidenceThreshold

	case loomv1.VotingStrategy_RANKED_CHOICE:
		// Ranked choice - select choice with highest cumulative confidence score
		// (different from WEIGHTED which checks average confidence of winner against threshold)
		confidenceScores := make(map[string]float32)
		for _, vote := range votes {
			confidenceScores[vote.Choice] += vote.Confidence
		}

		// Find choice with highest total confidence
		var highestScore float32
		rankedWinner := winningChoice
		for choice, score := range confidenceScores {
			if score > highestScore {
				highestScore = score
				rankedWinner = choice
			}
		}

		// Use ranked winner instead of count-based winner
		winningChoice = rankedWinner

		// Threshold met if winner has >50% of total confidence points available
		totalConfidenceAvailable := float32(totalVotes) // Max possible confidence is 1.0 per vote
		thresholdMet = highestScore > (totalConfidenceAvailable / 2)

	default:
		// Simple majority as fallback
		thresholdMet = maxVotes > (totalVotes / 2)
	}

	return winningChoice, thresholdMet
}

// hasTie checks if there's a tie in the vote distribution (two or more choices with same max votes).
func (e *SwarmExecutor) hasTie(distribution map[string]int32) bool {
	var maxVotes int32
	maxCount := 0

	for _, count := range distribution {
		if count > maxVotes {
			maxVotes = count
			maxCount = 1
		} else if count == maxVotes {
			maxCount++
		}
	}

	return maxCount > 1
}

// tiedChoices returns the choices sharing the highest vote count.
func tiedChoices(distribution map[string]int32) map[string]int32 {
	var maxVotes int32
	for _, count := range distribution {
		if count > maxVotes {
			maxVotes = count
		}
	}
	tied := make(map[string]int32)
	for choice, count := range distribution {
		if count == maxVotes {
			tied[choice] = count
		}
	}
	return tied
}

// breakTie resolves a tie (site swarm.tie_break). The judge agent's decision
// layer is borrowed: with a live band the decider picks among the tied
// choices first and the judge's turn is skipped when the band is cleared;
// otherwise the judge decides and the decider's answer is recorded against
// it. A decider answer of none_of_these is never acted on, since a tie-break
// has to name a choice.
func (e *SwarmExecutor) breakTie(ctx context.Context, votes []*loomv1.SwarmVote, distribution map[string]int32) (string, error) {
	judge, err := e.orchestrator.GetAgent(ctx, e.pattern.JudgeAgentId)
	if err != nil {
		return "", fmt.Errorf("failed to get judge agent: %w", err)
	}
	sessionID := fmt.Sprintf("%s-judge", e.workflowID)
	tied := tiedChoices(distribution)

	dreq, dout, winner, acted := e.liveTieBreak(ctx, judge, sessionID, tied, votes)
	if acted {
		e.orchestrator.logger.Info("Tie broken by decision layer",
			zap.String("winner", winner),
			zap.Float64("confidence", dout.Confidence),
			zap.Duration("latency", dout.Latency))
		judge.RecordDecisionAsync(ctx, sessionID, dreq, dout, nil)
		return winner, nil
	}

	decisionKey, judgeErr := e.invokeJudge(ctx, judge, sessionID, votes, distribution)
	// A judge that produced no valid choice is recorded as none_of_these.
	refs := sites.TieBreakReference(decisionKey)
	switch {
	case dreq != nil:
		judge.RecordDecisionAsync(ctx, sessionID, dreq, dout, refs)
	case judge.DecisionRouter() != nil:
		if req, rerr := sites.TieBreakRequest(e.pattern.Question, tied, tieVotes(votes)); rerr == nil {
			judge.RunDecisionShadow(ctx, sessionID, req, refs)
		} else {
			e.orchestrator.logger.Debug("decision shadow: tie-break request", zap.Error(rerr))
		}
	}
	return decisionKey, judgeErr
}

// liveTieBreak is the decision layer's live path for swarm.tie_break. acted
// is true when the judge agent's band is live, the decider cleared it, and
// the pick is one of the tied choices. When the decider answered but did not
// clear the band, req and out come back non-nil for recording.
func (e *SwarmExecutor) liveTieBreak(ctx context.Context, judge *agent.Agent, sessionID string, tied map[string]int32, votes []*loomv1.SwarmVote) (req *loomv1.DecisionRequest, out decision.Outcome, winner string, acted bool) {
	router := judge.DecisionRouter()
	if router == nil || router.Band(sites.SiteSwarmTieBreak).Shadow {
		return nil, decision.Outcome{}, "", false
	}
	req, err := sites.TieBreakRequest(e.pattern.Question, tied, tieVotes(votes))
	if err != nil {
		e.orchestrator.logger.Debug("decision: tie-break request", zap.Error(err))
		return nil, decision.Outcome{}, "", false
	}
	out = judge.LiveDecide(ctx, sessionID, req)
	if !out.Act() {
		return req, out, "", false
	}
	key, ok := sites.TieBreakWinner(out.Response, out.Band)
	if !ok {
		out.Path = loomv1.DecisionPath_DECISION_PATH_FALLBACK
		return req, out, "", false
	}
	if _, isTied := tied[key]; !isTied {
		// none_of_these, or an answer outside the option set: never act.
		out.Path = loomv1.DecisionPath_DECISION_PATH_FALLBACK
		return req, out, "", false
	}
	return req, out, key, true
}

// tieVotes renders swarm votes for the decider.
func tieVotes(votes []*loomv1.SwarmVote) []sites.TieVote {
	out := make([]sites.TieVote, 0, len(votes))
	for _, v := range votes {
		if v == nil {
			continue
		}
		out = append(out, sites.TieVote{Choice: v.Choice, Confidence: float64(v.Confidence), Reasoning: v.Reasoning})
	}
	return out
}

// invokeJudge calls the judge agent to break a tie.
func (e *SwarmExecutor) invokeJudge(ctx context.Context, judge *agent.Agent, sessionID string, votes []*loomv1.SwarmVote, distribution map[string]int32) (string, error) {
	// Build prompt for judge
	var sb strings.Builder
	sb.WriteString("Break the tie in this swarm vote.\n\n")
	sb.WriteString(fmt.Sprintf("Question: %s\n\n", e.pattern.Question))
	sb.WriteString("Vote distribution (tied):\n")

	// Show tied options
	for choice, count := range distribution {
		sb.WriteString(fmt.Sprintf("- %s: %d votes\n", choice, count))
	}
	sb.WriteString("\n")

	// Show all votes with reasoning
	sb.WriteString("Individual votes:\n")
	for i, vote := range votes {
		sb.WriteString(fmt.Sprintf("%d. %s (confidence: %.2f)\n", i+1, vote.Choice, vote.Confidence))
		if vote.Reasoning != "" {
			reasoning := vote.Reasoning
			if len(reasoning) > 150 {
				reasoning = reasoning[:150] + "..."
			}
			sb.WriteString(fmt.Sprintf("   Reasoning: %s\n", reasoning))
		}
	}
	sb.WriteString("\n")
	sb.WriteString("Make the final decision. Respond with only the choice you select, nothing else.\n")

	// Execute judge
	response, err := judge.Chat(ctx, sessionID, sb.String())
	if err != nil {
		return "", fmt.Errorf("judge chat failed: %w", err)
	}
	e.aux.addTurn(response)

	// Parse judge's decision (should be a simple choice)
	decision := strings.TrimSpace(response.Content)

	// Validate that judge picked one of the actual choices
	if _, exists := distribution[decision]; !exists {
		// Try case-insensitive matching
		for choice := range distribution {
			if strings.EqualFold(decision, choice) {
				return choice, nil
			}
		}

		// Try coercion: extract a valid choice from verbose output
		validChoices := make([]string, 0, len(distribution))
		for choice := range distribution {
			validChoices = append(validChoices, choice)
		}
		if coerced, ok := coerceBranchKey(decision, validChoices); ok {
			return coerced, nil
		}

		// Retry judge if retry policy is configured
		if e.pattern.RetryPolicy != nil && e.pattern.RetryPolicy.MaxRetries > 0 {
			retryDecision := e.retryJudge(ctx, distribution, decision)
			if retryDecision != "" {
				return retryDecision, nil
			}
		}

		e.orchestrator.logger.Warn("Judge selected invalid choice",
			zap.String("judge_choice", decision))
		return "", fmt.Errorf("judge selected invalid choice: %s", decision)
	}

	return decision, nil
}

// generateConsensusAnalysis creates a summary of the voting results.
func (e *SwarmExecutor) generateConsensusAnalysis(votes []*loomv1.SwarmVote, distribution map[string]int32, decision string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Swarm voting completed with %d agents.\n", len(votes)))
	sb.WriteString(fmt.Sprintf("Winning decision: %s\n\n", decision))
	sb.WriteString("Vote distribution:\n")
	for choice, count := range distribution {
		percentage := float32(count) / float32(len(votes)) * 100
		sb.WriteString(fmt.Sprintf("  - %s: %d votes (%.1f%%)\n", choice, count, percentage))
	}
	return sb.String()
}

// formatAgentResults converts swarm votes to agent results for workflow result.
func (e *SwarmExecutor) formatAgentResults(votes []*loomv1.SwarmVote, voteCosts map[string]*loomv1.AgentExecutionCost) []*loomv1.AgentResult {
	results := make([]*loomv1.AgentResult, len(votes))
	for i, vote := range votes {
		results[i] = &loomv1.AgentResult{
			AgentId: vote.AgentId,
			Output:  fmt.Sprintf("VOTE: %s\nCONFIDENCE: %.2f\nREASONING: %s", vote.Choice, vote.Confidence, vote.Reasoning),
			Cost:    voteCosts[vote.AgentId],
		}
	}
	return results
}

// isValidVote checks if a vote was parsed correctly (not defaulted to abstain).
// Returns false when parsing likely failed — the agent didn't follow the format.
func isValidVote(vote *loomv1.SwarmVote, rawOutput string) bool {
	// If the output contained "VOTE:" the agent at least attempted the format
	if strings.Contains(strings.ToUpper(rawOutput), "VOTE:") {
		return true
	}
	// If choice is the default "abstain", parsing likely failed
	if vote.Choice == "abstain" {
		return false
	}
	return true
}

// retryVoteCollection retries collecting a vote from an agent after parsing failure.
// Each retry uses a fresh session ID and includes the expected format.
func (e *SwarmExecutor) retryVoteCollection(
	ctx context.Context,
	workflowID string,
	agentID string,
	voteNumber int,
	previousOutput string,
) *loomv1.SwarmVote {
	agent, err := e.orchestrator.GetAgent(ctx, agentID)
	if err != nil {
		e.orchestrator.logger.Warn("Failed to get agent for vote retry",
			zap.String("agent_id", agentID),
			zap.Error(err))
		return nil
	}

	maxRetries := cappedRetries(e.pattern.RetryPolicy.MaxRetries)

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil
		}
		retryPrompt := e.buildVoteRetryPrompt(previousOutput, attempt, maxRetries)

		sessionID := fmt.Sprintf("%s-vote-%d-%s-retry%d", workflowID, voteNumber, agentID, attempt)

		e.orchestrator.logger.Info("Retrying vote collection",
			zap.String("agent_id", agentID),
			zap.Int("attempt", attempt),
			zap.Int("max_retries", maxRetries))

		response, chatErr := agent.Chat(ctx, sessionID, retryPrompt)
		if chatErr == nil {
			e.aux.addTurn(response)
		}
		if chatErr != nil {
			e.orchestrator.logger.Warn("Vote retry failed",
				zap.String("agent_id", agentID),
				zap.Int("attempt", attempt),
				zap.Error(chatErr))
			continue
		}

		vote := e.parseVote(agentID, response.Content)
		if isValidVote(vote, response.Content) {
			e.orchestrator.logger.Info("Vote parsed successfully after retry",
				zap.String("agent_id", agentID),
				zap.Int("attempt", attempt),
				zap.String("choice", vote.Choice))
			return vote
		}
		previousOutput = response.Content
	}

	e.orchestrator.logger.Warn("Vote retry exhausted, using default abstain vote",
		zap.String("agent_id", agentID),
		zap.Int("retries", maxRetries))
	return nil
}

// buildVoteRetryPrompt constructs a retry prompt for vote collection that explains
// the failure and shows the expected format.
func (e *SwarmExecutor) buildVoteRetryPrompt(previousOutput string, attempt, maxRetries int) string {
	truncated := previousOutput
	if len(truncated) > 300 {
		truncated = truncated[:300] + "... (truncated)"
	}

	var sb strings.Builder
	sb.WriteString("Your previous response could not be parsed as a valid vote.\n\n")
	sb.WriteString("YOUR PREVIOUS OUTPUT:\n---\n")
	sb.WriteString(truncated)
	sb.WriteString("\n---\n\n")
	sb.WriteString("WHY IT FAILED:\n")
	sb.WriteString("Your response did not contain the required VOTE: / CONFIDENCE: / REASONING: fields\n")
	sb.WriteString("in the expected format. The vote was recorded as \"abstain\" with 0.5 confidence,\n")
	sb.WriteString("which was not your intent.\n\n")

	// Include format template unless include_valid_values is explicitly set to false
	includeFormat := e.pattern.RetryPolicy == nil || e.pattern.RetryPolicy.IncludeValidValues
	if includeFormat {
		sb.WriteString("REQUIRED FORMAT (respond exactly like this):\n\n")
		sb.WriteString("VOTE: <your single clear answer>\n")
		sb.WriteString("CONFIDENCE: <a number between 0.0 and 1.0>\n")
		sb.WriteString("REASONING: <your explanation for the vote>\n\n")
		sb.WriteString("EXAMPLE:\n")
		sb.WriteString("VOTE: Option A\n")
		sb.WriteString("CONFIDENCE: 0.85\n")
		sb.WriteString("REASONING: Option A best addresses the core issue because...\n\n")
	}
	sb.WriteString(fmt.Sprintf("QUESTION BEING VOTED ON:\n%s\n\n", e.pattern.Question))
	sb.WriteString(fmt.Sprintf("This is retry %d of %d. Please respond in the exact format above.\n", attempt, maxRetries))

	return sb.String()
}

// retryJudge retries the judge agent when its decision doesn't match any valid option.
func (e *SwarmExecutor) retryJudge(
	ctx context.Context,
	distribution map[string]int32,
	previousDecision string,
) string {
	judgeAgent, err := e.orchestrator.GetAgent(ctx, e.pattern.JudgeAgentId)
	if err != nil {
		e.orchestrator.logger.Warn("Failed to get judge agent for retry",
			zap.String("judge_id", e.pattern.JudgeAgentId),
			zap.Error(err))
		return ""
	}

	maxRetries := cappedRetries(e.pattern.RetryPolicy.MaxRetries)

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return ""
		}
		retryPrompt := e.buildJudgeRetryPrompt(distribution, previousDecision, attempt, maxRetries)

		sessionID := fmt.Sprintf("%s-judge-retry%d", e.workflowID, attempt)

		e.orchestrator.logger.Info("Retrying judge decision",
			zap.Int("attempt", attempt),
			zap.String("previous_decision", previousDecision))

		response, chatErr := judgeAgent.Chat(ctx, sessionID, retryPrompt)
		if chatErr != nil {
			continue
		}
		e.aux.addTurn(response)
		decision := strings.TrimSpace(response.Content)

		// Check exact match
		if _, exists := distribution[decision]; exists {
			return decision
		}

		// Try case-insensitive
		for choice := range distribution {
			if strings.EqualFold(decision, choice) {
				return choice
			}
		}

		// Try coercion
		validChoices := make([]string, 0, len(distribution))
		for choice := range distribution {
			validChoices = append(validChoices, choice)
		}
		if coerced, ok := coerceBranchKey(decision, validChoices); ok {
			return coerced
		}

		previousDecision = decision
	}

	return ""
}

// buildJudgeRetryPrompt constructs a retry prompt for the judge that lists valid options.
func (e *SwarmExecutor) buildJudgeRetryPrompt(distribution map[string]int32, previousDecision string, attempt, maxRetries int) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Your previous response %q does not match any of the available options.\n\n", previousDecision))
	sb.WriteString("VALID OPTIONS (pick exactly one):\n")
	for choice := range distribution {
		sb.WriteString(fmt.Sprintf("- %s\n", choice))
	}
	sb.WriteString("\nPlease respond with exactly one of the options above and nothing else.\n")
	sb.WriteString(fmt.Sprintf("This is retry %d of %d.\n", attempt, maxRetries))
	return sb.String()
}

// calculateCost sums up the costs from all agent results.
func (e *SwarmExecutor) calculateCost(results []*loomv1.AgentResult) *loomv1.WorkflowCost {
	var totalCostUsd float64
	var totalTokens, llmCalls int32

	for _, result := range results {
		if result.Cost != nil {
			totalCostUsd += result.Cost.CostUsd
			totalTokens += result.Cost.TotalTokens
			llmCalls += resultLLMCalls(result.Cost)
		}
	}

	cost := &loomv1.WorkflowCost{
		TotalCostUsd:  totalCostUsd,
		TotalTokens:   totalTokens,
		AgentCostsUsd: make(map[string]float64), // Could populate if needed
		LlmCalls:      llmCalls,
	}
	e.aux.applyTo(cost)
	return cost
}
