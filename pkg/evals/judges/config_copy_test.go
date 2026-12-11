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
//go:build hawk

package judges

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"google.golang.org/protobuf/proto"
)

// bareRetryConfig is a retry config with only what makes the orchestrator
// wrap the judge: every field that NewRetryableJudge and NewCircuitBreaker
// default is unset.
func bareRetryConfig() *loomv1.RetryConfig {
	return &loomv1.RetryConfig{
		MaxAttempts:    2,
		CircuitBreaker: &loomv1.CircuitBreakerConfig{Enabled: true},
	}
}

// TestRetryConstructors_DoNotChangeTheirConfig pins that the retry wrapper
// and the circuit breaker apply their defaults to a copy. They used to
// write them into the judge's own config, which concurrent evaluations
// share.
func TestRetryConstructors_DoNotChangeTheirConfig(t *testing.T) {
	t.Parallel()

	t.Run("NewRetryableJudge", func(t *testing.T) {
		t.Parallel()
		config := &loomv1.JudgeConfig{Id: "retry", Name: "retry", RetryConfig: bareRetryConfig()}
		before := proto.Clone(config).(*loomv1.JudgeConfig)

		wrapped := NewRetryableJudge(&mockJudge{id: "retry", name: "retry", weight: 1}, config, nil)

		assert.True(t, proto.Equal(before, config),
			"the wrapper must not write into the judge's config\nbefore: %v\nafter:  %v", before, config)
		// The defaults are on the wrapper.
		assert.Equal(t, int32(2), wrapped.retryConfig.MaxAttempts, "a set field must be kept")
		assert.Equal(t, int32(1000), wrapped.retryConfig.InitialBackoffMs, "the wrapper must have the default first backoff")
		assert.Equal(t, int32(8000), wrapped.retryConfig.MaxBackoffMs, "the wrapper must have the default longest backoff")
		assert.InDelta(t, 2.0, wrapped.retryConfig.BackoffMultiplier, 0, "the wrapper must have the default multiplier")
		assert.Equal(t, []int32{429, 500, 502, 503}, wrapped.retryConfig.RetryOnStatus, "the wrapper must have the default status list")
		assert.Equal(t, int32(5), wrapped.circuitBreaker.config.FailureThreshold, "the breaker must have the default failure threshold")
	})

	t.Run("NewCircuitBreaker", func(t *testing.T) {
		t.Parallel()
		config := &loomv1.CircuitBreakerConfig{Enabled: true}
		before := proto.Clone(config).(*loomv1.CircuitBreakerConfig)

		breaker := NewCircuitBreaker(config)

		assert.True(t, proto.Equal(before, config),
			"the breaker must not write into the config it was given\nbefore: %v\nafter:  %v", before, config)
		assert.Equal(t, int32(5), breaker.config.FailureThreshold, "the breaker must have the default failure threshold")
		assert.Equal(t, int32(60000), breaker.config.ResetTimeoutMs, "the breaker must have the default reset timeout")
		assert.Equal(t, int32(2), breaker.config.SuccessThreshold, "the breaker must have the default success threshold")
		assert.True(t, breaker.config.Enabled, "a set field must be kept")
	})
}

// TestOrchestrator_ConcurrentEvaluationsLeaveTheJudgeConfigAlone runs
// concurrent evaluations of one judge that has a retry config. The
// orchestrator wraps the judge for each evaluation; run with -race this
// fails when the wrapper or the breaker writes into the judge's config.
func TestOrchestrator_ConcurrentEvaluationsLeaveTheJudgeConfigAlone(t *testing.T) {
	t.Parallel()

	const (
		rounds  = 20
		callers = 8
	)
	for round := 0; round < rounds; round++ {
		config := &loomv1.JudgeConfig{
			Id: "retry", Name: "retry", Weight: 1,
			Criticality: loomv1.JudgeCriticality_JUDGE_CRITICALITY_CRITICAL,
			RetryConfig: bareRetryConfig(),
		}
		before := proto.Clone(config).(*loomv1.JudgeConfig)
		orch := NewOrchestrator(nil)
		require.NoError(t, orch.registry.Register(&testJudge{
			id: "retry", name: "retry", weight: 1, config: config,
			criticality: loomv1.JudgeCriticality_JUDGE_CRITICALITY_CRITICAL,
			verdict:     &loomv1.JudgeResult{JudgeId: "retry", JudgeName: "retry", Verdict: "PASS", OverallScore: 90},
		}), "the judge must be registered")

		start := make(chan struct{})
		errs := make(chan error, callers)
		var wg sync.WaitGroup
		for caller := 0; caller < callers; caller++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := orch.Evaluate(context.Background(), evaluateRequest(
					loomv1.AggregationStrategy_AGGREGATION_STRATEGY_WEIGHTED_AVERAGE,
					loomv1.ExecutionMode_EXECUTION_MODE_SYNCHRONOUS, "retry"))
				errs <- err
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err, "every concurrent evaluation must succeed")
		}
		require.True(t, proto.Equal(before, config),
			"an evaluation must not write into the judge's config\nbefore: %v\nafter:  %v", before, config)
	}
}
