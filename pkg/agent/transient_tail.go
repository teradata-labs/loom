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

package agent

import (
	"errors"
	"fmt"
	"sync"

	"github.com/teradata-labs/loom/pkg/llm/catalog"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
	"go.uber.org/zap"
)

// ErrTransientTailTooLarge is returned when a caller tail set through
// WithTransientTail exceeds the size budget: a single sampled tail over the
// window fraction, the tails pinned in one turn together over it, or a tail
// that alone exceeds the relief target after a context-too-long refusal (the
// turn fails with every history row kept rather than shed for text no relief
// can drop). The wrapped message names the tail's size and the limit.
var ErrTransientTailTooLarge = errors.New("transient tail too large")

// transientTailWindowFractionPercent caps the caller tail (WithTransientTail)
// at this percentage of the model's context window. Fixed on purpose: a tail
// this large is a defect in the embedding application, not a tuning knob.
const transientTailWindowFractionPercent = 10

// tailWindowDebugOnce gates the one debug line for agents whose provider and
// config name no context window, where the size check cannot run.
var tailWindowDebugOnce sync.Once

// transientTailLimitBytes returns the tail size budget in bytes: the model's
// context window fraction, converted at the estimate's own conservative
// bytes-per-token factor, so a tail the estimate counts as within the window
// fraction passes and anything the estimate counts over it fails. 0 when no
// window is known — the check then does not run.
func (a *Agent) transientTailLimitBytes() int {
	// Same window precedence as ProviderPromptCeiling's window block: the
	// served window first (a server that caps the model states it), then the
	// catalog, the legacy prefix table, and finally the configured fold line.
	window := 0
	// currentLLM takes a.mu: a runtime model switch writes a.llm under it.
	llm := a.currentLLM()
	if a.config.MaxModelContextTokens > 0 {
		window = a.config.MaxModelContextTokens
	} else if info := catalog.Lookup(llm.Name(), llm.Model()); info != nil && info.ContextWindow > 0 {
		window = int(info.ContextWindow)
	} else if limits := GetModelContextLimits(llm.Model()); limits != nil {
		window = limits.MaxContextTokens
	} else {
		window = a.config.MaxContextTokens
	}
	if window <= 0 {
		return 0
	}
	return window * transientTailWindowFractionPercent / 100 * int(cheapBytesPerToken)
}

// checkTransientTail enforces the tail size budget at the sample point,
// before anything is sent: the sampled text plus the tail bytes already
// pinned this turn must stay within the budget. A rejection fails the turn
// with ErrTransientTailTooLarge — no provider call is made, no relief runs,
// and the session history is untouched.
func (a *Agent) checkTransientTail(span *observability.Span, session *Session, tail string) error {
	if tail == "" {
		return nil
	}
	limit := a.transientTailLimitBytes()
	if limit <= 0 {
		tailWindowDebugOnce.Do(func() {
			zap.L().Debug("transient tail size not checked: no context window is known for this provider and config")
		})
		return nil
	}
	bytes := len(tail)
	if segMem, ok := session.SegmentedMem.(*SegmentedMemory); ok && segMem != nil {
		bytes = segMem.transientTailBudgetBytes(tail)
	}
	if bytes <= limit {
		return nil
	}
	if span != nil {
		span.SetAttribute("transient_tail.rejected", true)
		span.SetAttribute("transient_tail.bytes", bytes)
		span.SetAttribute("transient_tail.limit", limit)
	}
	zap.L().Warn("transient tail rejected: over the window fraction",
		zap.String("session_id", session.ID),
		zap.Int("bytes", bytes),
		zap.Int("limit", limit))
	return fmt.Errorf("%w: the transient tail is %d bytes, over the %d-byte limit (%d%% of the model's context window)",
		ErrTransientTailTooLarge, bytes, limit, transientTailWindowFractionPercent)
}

// tailBlocksRelief reports whether the caller tail alone already exceeds the
// mark the recovery pass sheds to, at a context-too-long refusal. The tail is
// the one input relief can never shed: when it alone is over the target, the
// pass is hopeless — it would only spend history — so the caller keeps every
// row and fails the turn. A non-nil return is the error to propagate; nil
// means relief may run.
func (a *Agent) tailBlocksRelief(span *observability.Span, session *types.Session, segMem *SegmentedMemory, tail string) error {
	tailTokens := segMem.tailTokens(tail)
	if tailTokens <= segMem.reliefTargetTokens(pressureRecoveryPenalty) {
		return nil
	}
	if span != nil {
		span.SetAttribute("transient_tail.relief_skipped", true)
		span.SetAttribute("transient_tail.bytes", len(tail))
	}
	zap.L().Warn("transient tail alone exceeds the relief target: skipping relief, failing the turn",
		zap.String("session_id", session.ID),
		zap.Int("tail_bytes", len(tail)),
		zap.Int("tail_tokens", tailTokens))
	return fmt.Errorf("%w: the %d-byte transient tail alone exceeds the relief target; no history was shed",
		ErrTransientTailTooLarge, len(tail))
}
