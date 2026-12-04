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

import "fmt"

// How a host learns that a turn folded its context. The fold itself is
// silent by design: its reply is never stored, streamed or returned
// (inloop_fold.go). Two signals tell the host, and neither changes the fold:
//
//   - While the turn runs, each fold that is applied sends one ProgressEvent
//     with Stage StageContextFold on the turn's progress callback (StreamWeave
//     sends it as EXECUTION_STAGE_CONTEXT_FOLD).
//   - When the turn ends with a response, Response.Metadata[MetadataContextFold]
//     holds the counts for the turn.

// MetadataContextFold is the Response.Metadata key that reports the in-loop
// folds of a turn. It is set only on a turn in which a fold armed. Its value
// is a map[string]interface{} with three int entries:
//
//   - "folds_applied": folds that were applied in the turn.
//   - "folds_unusable": fold replies that were not a usable summary (no JSON
//     summary, or tool calls). Each was a billed call that folded nothing.
//   - "tokens_after": the estimated context size, in tokens, after the last
//     applied fold; 0 when no fold was applied.
//
// A host reads it from the Response that Chat or ChatWithProgress returns.
const MetadataContextFold = "context_fold"

// foldReport counts what the in-loop fold did in one run of the conversation
// loop. runConversationLoop owns one, updates it where a fold arms, is
// applied or gets an unusable reply, and records it on the response it
// returns. A turn that ends with an error returns no response, so it reports
// nothing here; its applied folds were still sent as progress events.
type foldReport struct {
	armed       bool // a fold armed at least once in this turn
	applied     int  // folds applied
	unusable    int  // fold replies that could not be used
	tokensAfter int  // estimate after the last applied fold
}

// noteArmed records that a fold armed. The loop calls it where it sets
// foldPending.
func (r *foldReport) noteArmed() { r.armed = true }

// noteUnusable records one fold reply that was not a usable summary. The loop
// calls it where it adds the fold.unusable span event.
func (r *foldReport) noteUnusable() { r.unusable++ }

// noteApplied records one applied fold and the estimate ApplyFoldReply
// returned for it, and returns the fold's number in the turn, starting at 1.
// The loop calls it where it adds the fold.applied span event.
func (r *foldReport) noteApplied(estimate int) int {
	r.applied++
	r.tokensAfter = estimate
	return r.applied
}

// record sets Response.Metadata[MetadataContextFold] from the counts. It sets
// nothing when no fold armed in the turn, or when resp is nil. The loop calls
// it once, when it returns a response.
func (r *foldReport) record(resp *Response) {
	if !r.armed || resp == nil {
		return
	}
	if resp.Metadata == nil {
		resp.Metadata = map[string]interface{}{}
	}
	resp.Metadata[MetadataContextFold] = map[string]interface{}{
		"folds_applied":  r.applied,
		"folds_unusable": r.unusable,
		"tokens_after":   r.tokensAfter,
	}
}

// foldProgressMessage is the Message of the progress event for the n-th fold
// applied in a turn, with the estimate after it.
func foldProgressMessage(n, estimate int) string {
	return fmt.Sprintf("Context folded (fold %d of this turn, about %d tokens after)", n, estimate)
}
