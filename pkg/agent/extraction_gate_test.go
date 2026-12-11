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

//go:build fts5

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/decision"
	decisionmock "github.com/teradata-labs/loom/pkg/decision/mock"
	"github.com/teradata-labs/loom/pkg/decision/sites"
	"github.com/teradata-labs/loom/pkg/memory"
	"github.com/teradata-labs/loom/pkg/types"
)

// gateAgent builds an agent whose extraction would store exactly one memory
// if it ran, with the decision layer configured by band.
func gateAgent(t *testing.T, store memory.GraphMemoryStore, band []*loomv1.DecisionBand,
	dec decision.Decider, shadowStore decision.ShadowStore) (*Agent, *extractionMockLLM) {
	t.Helper()
	ctx := context.Background()
	extracted := ExtractedGraphData{
		Memories: []ExtractedMemory{{
			Content:    "The user's daughter is called Ada",
			Summary:    "daughter's name",
			MemoryType: "fact",
			Salience:   0.8,
		}},
	}
	body, err := json.Marshal(extracted)
	require.NoError(t, err)
	llm := &extractionMockLLM{response: string(body)}

	mem := NewMemory()
	session := mem.GetOrCreateSession(ctx, "gate-session")
	segMem := NewSegmentedMemory("", 200000, 20000)
	segMem.AddMessage(ctx, types.Message{Role: "user", Content: "my daughter Ada starts school in September"})
	segMem.AddMessage(ctx, types.Message{Role: "assistant", Content: "Noted."})
	session.SegmentedMem = segMem

	var router *decision.Router
	if dec != nil {
		router = decision.NewRouter(dec, decision.WithBands(band))
	}
	a := &Agent{
		llm:                         llm,
		graphMemoryStore:            store,
		enableGraphMemoryExtraction: true,
		graphExtractionCadence:      5,
		graphMemoryConfig: &loomv1.GraphMemoryConfig{
			Enabled: true, EnableExtraction: true, MaxEntitiesPerExtraction: 10,
		},
		memory:              mem,
		config:              &Config{Name: "gate-agent"},
		decisionRouter:      router,
		decisionShadowStore: shadowStore,
	}
	a.decisionRecorder = decision.NewShadowRecorder(shadowStore, a.tracer)
	return a, llm
}

const gateSkipLog = "graph memory extraction: skipped by decision gate, no durable facts in window"

// observeGateLogs routes the global logger to an observer at Info for the
// test's duration, so a skip logged at Debug is not seen.
func observeGateLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(restore)
	return logs
}

func extractLiveBand() []*loomv1.DecisionBand {
	return []*loomv1.DecisionBand{{
		Site: sites.SiteMemoryExtract, ActMin: 0.5, TrueMin: 0.5,
		Mode: loomv1.DecisionBandMode_DECISION_BAND_MODE_REPLACE,
	}}
}

// The saving: a confident "nothing durable here" skips the generative
// extraction entirely.
func TestExtractionGateSkipsOnConfidentNo(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, 0.03)
	shadow := &memShadowStore{}
	a, llm := gateAgent(t, store, extractLiveBand(), dec, shadow)
	logs := observeGateLogs(t)

	a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))

	assert.Equal(t, 0, llm.getCalls(), "the extraction call never happened")
	assert.Equal(t, 1, dec.CallCount(), "one cheap question instead")

	// Review #410 F3: the skip is visible at Info, naming session and site.
	skips := logs.FilterMessage(gateSkipLog).All()
	require.Len(t, skips, 1, "one Info line for the skipped extraction")
	fields := skips[0].ContextMap()
	assert.Equal(t, "gate-session", fields["session"])
	assert.Equal(t, sites.SiteMemoryExtract, fields["site"])
	assert.Equal(t, "gate-agent", fields["agent"])

	a.WaitDecisionShadows()
	rows, err := shadow.QueryShadow(context.Background(), decision.ShadowQuery{Site: sites.SiteMemoryExtract})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, loomv1.DecisionPath_DECISION_PATH_DECIDER, rows[0].Path)
	assert.Equal(t, "false", rows[0].CandidateAnswer)
}

// The safety: anything other than a confident no still extracts.
func TestExtractionGateExtractsUnlessConfidentlyTold(t *testing.T) {
	for _, tt := range []struct {
		name     string
		p        float64
		err      error
		wantPath loomv1.DecisionPath
	}{
		{name: "confident yes", p: 0.97, wantPath: loomv1.DecisionPath_DECISION_PATH_DECIDER},
		{name: "uncertain", p: 0.45, wantPath: loomv1.DecisionPath_DECISION_PATH_FALLBACK},
		{name: "uncertain the other way", p: 0.55, wantPath: loomv1.DecisionPath_DECISION_PATH_FALLBACK},
		{name: "decider error", err: decision.ErrOverloaded, wantPath: loomv1.DecisionPath_DECISION_PATH_ERROR},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestGraphMemoryStore(t)
			dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, tt.p)
			if tt.err != nil {
				dec.SetError(tt.err)
			}
			shadow := &memShadowStore{}
			a, llm := gateAgent(t, store, extractLiveBand(), dec, shadow)
			logs := observeGateLogs(t)

			a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))
			assert.Equal(t, 1, llm.getCalls(), "extraction ran as it always did")
			assert.Zero(t, logs.FilterMessage(gateSkipLog).Len(), "no skip line when extraction ran")

			a.WaitDecisionShadows()
			// Review #410: a fallback used to send a second request for the
			// shadow row. The live answer in hand is what gets recorded.
			assert.Equal(t, 1, dec.CallCount(), "the decider is asked once per extraction")
			rows, err := shadow.QueryShadow(context.Background(), decision.ShadowQuery{Site: sites.SiteMemoryExtract})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, tt.wantPath, rows[0].Path)
			assert.Equal(t, "true", rows[0].ReferenceAnswer,
				"the reference is what extraction actually stored, and it stored one")
			assert.Equal(t, sites.ReferenceSourceExtractionYield, rows[0].ReferenceSource)
		})
	}
}

// A shadow band changes nothing and still produces a labelled row.
func TestExtractionGateShadowRecordsAgainstYield(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, 0.02)
	shadow := &memShadowStore{}
	a, llm := gateAgent(t, store, nil, dec, shadow) // no band: shadow

	a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))
	assert.Equal(t, 1, llm.getCalls(), "a shadow band never skips the call")

	a.WaitDecisionShadows()
	rows, err := shadow.QueryShadow(context.Background(), decision.ShadowQuery{Site: sites.SiteMemoryExtract})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, loomv1.DecisionPath_DECISION_PATH_FALLBACK, rows[0].Path)
	assert.Equal(t, "false", rows[0].CandidateAnswer, "the decider said nothing durable")
	assert.Equal(t, "true", rows[0].ReferenceAnswer, "but extraction found something: a labelled disagreement")
}

// When extraction yields nothing, the reference says so — which is the row
// that tells us a skip would have been free.
func TestExtractionGateReferenceIsFalseWhenNothingStored(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, 0.9)
	shadow := &memShadowStore{}
	a, llm := gateAgent(t, store, nil, dec, shadow)
	llm.response = `{"entities":[],"relationships":[],"memories":[]}`

	a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))
	assert.Equal(t, 1, llm.getCalls())

	a.WaitDecisionShadows()
	rows, err := shadow.QueryShadow(context.Background(), decision.ShadowQuery{Site: sites.SiteMemoryExtract})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "false", rows[0].ReferenceAnswer, "extraction stored nothing")
	assert.Equal(t, "true", rows[0].CandidateAnswer, "the decider thought there was something")
}

// With no decision layer the extractor is exactly what it was.
func TestExtractionGateLayerOffIsUnchanged(t *testing.T) {
	store := newTestGraphMemoryStore(t)
	a, llm := gateAgent(t, store, nil, nil, nil)

	a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))
	assert.Equal(t, 1, llm.getCalls())
	a.WaitDecisionShadows() // must not panic without a store
}

// The window carries the conversation and not tool payloads, which are
// neither durable nor safe to ship to a third party.
func TestRenderExtractionWindowDropsToolPayloads(t *testing.T) {
	t.Parallel()
	got := renderExtractionWindow([]types.Message{
		{Role: "user", Content: "my daughter Ada starts school"},
		{Role: "tool", Content: `{"rows":[{"ssn":"123-45-6789"}]}`},
		{Role: "assistant", Content: "Noted."},
		{Role: roleLessonReminder, Content: "lesson: query_x failed with ERR-SENTINEL-42"},
		{Role: roleSkillBody, Content: "skill body SKILL-SENTINEL"},
		{Role: "system", Content: graphMemoryContextMarker + "\nlesson: RECALL-SENTINEL-7"},
		{Role: "user", Content: "   "},
	})
	assert.Contains(t, got, "[user] my daughter Ada starts school")
	assert.Contains(t, got, "[assistant] Noted.")
	assert.NotContains(t, got, "ssn", "tool payloads never reach the decider")
	assert.NotContains(t, got, "[user]   ", "blank turns are dropped")
	// Review #410 F9: lesson reminders come from tool output, and other
	// synthetic roles are Loom's own prompt text; neither reaches the decider.
	assert.NotContains(t, got, "ERR-SENTINEL-42")
	assert.NotContains(t, got, "["+roleLessonReminder+"]")
	assert.NotContains(t, got, "SKILL-SENTINEL")
	// Review #410 F9, second route: the conversation-start recall block is a
	// system message that carries the same lessons (and stored memories).
	assert.NotContains(t, got, "RECALL-SENTINEL-7")
	assert.NotContains(t, got, graphMemoryContextMarker)
	assert.NotContains(t, got, "[system]")
}

// Review #410 M4: the window is oldest-first, so cutting it to the first
// maxExtractWindowRunes judged only the oldest turns, and a confident no on
// that head skipped extracting the newest. A window over the limit is not
// asked about at all: extraction runs as it did before the gate.
func TestExtractionGateOverLimitWindowExtractsWithoutAsking(t *testing.T) {
	for _, tt := range []struct {
		name string
		band []*loomv1.DecisionBand
	}{
		{name: "live band", band: extractLiveBand()},
		{name: "shadow band", band: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestGraphMemoryStore(t)
			dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, 0.02) // a confident no
			shadow := &memShadowStore{}
			a, llm := gateAgent(t, store, tt.band, dec, shadow)
			ctx := context.Background()
			segMem, ok := a.memory.GetOrCreateSession(ctx, "gate-session").SegmentedMem.(*SegmentedMemory)
			require.True(t, ok)
			segMem.AddMessage(ctx, types.Message{Role: "user", Content: "my new manager is Grace. " + strings.Repeat("x", 7000)})

			a.extractGraphMemoryAsync(ctx, extractionSession(a, "gate-session"))
			a.WaitDecisionShadows()
			assert.Equal(t, 1, llm.getCalls(), "extraction ran over the whole window")
			assert.Equal(t, 0, dec.CallCount(), "a window the gate cannot see whole is not asked about")
			rows, err := shadow.QueryShadow(ctx, decision.ShadowQuery{Site: sites.SiteMemoryExtract})
			require.NoError(t, err)
			assert.Empty(t, rows, "no row: nothing was asked")
		})
	}
}

// Review #410 minor a: a failed extraction returned before anything was
// stored, so the deferred row's reference said "stored nothing" (false), a
// label the extraction never produced. A failed run carries no reference
// answer and names the failure as its source, so agreement skips it.
func TestExtractionGateFailedExtractionIsNotLabelledEmpty(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response string
		err      error
	}{
		{name: "LLM error", err: errors.New("provider down")},
		{name: "unparseable reply", response: "not json at all"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestGraphMemoryStore(t)
			dec := decisionmock.New().AnswerNoul(sites.QExtractDurable, 0.9)
			shadow := &memShadowStore{}
			a, llm := gateAgent(t, store, nil, dec, shadow) // shadow band
			llm.response, llm.err = tt.response, tt.err

			a.extractGraphMemoryAsync(context.Background(), extractionSession(a, "gate-session"))
			a.WaitDecisionShadows()
			rows, err := shadow.QueryShadow(context.Background(), decision.ShadowQuery{Site: sites.SiteMemoryExtract})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "", rows[0].ReferenceAnswer, "a failed extraction observed nothing")
			assert.Equal(t, sites.ReferenceSourceExtractionFailed, rows[0].ReferenceSource)
		})
	}
}
