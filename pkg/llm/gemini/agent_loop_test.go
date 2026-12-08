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

package gemini_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/agent"
	"github.com/teradata-labs/loom/pkg/llm"
	"github.com/teradata-labs/loom/pkg/llm/gemini"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/shuttle"
)

// scriptedGemini is a Gemini API stand-in. It records every request and
// answers request n (from 1) with the parts (JSON) that reply returns: in one
// generateContent response, or in one SSE chunk per part on
// streamGenerateContent.
type scriptedGemini struct {
	t     *testing.T
	reply func(n int, req gemini.GenerateContentRequest) []string

	mu       sync.Mutex
	requests []gemini.GenerateContentRequest
	bodies   [][]byte // the raw body of each request, as the API receives it
}

const scriptedUsage = `"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":10,"totalTokenCount":110}`

func (s *scriptedGemini) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("the request body cannot be read: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req gemini.GenerateContentRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.t.Errorf("the request body is not a GenerateContentRequest: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.bodies = append(s.bodies, body)
	n := len(s.requests)
	s.mu.Unlock()

	parts := s.reply(n, req)
	if strings.Contains(r.URL.Path, ":streamGenerateContent") {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, p := range parts {
			_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[%s]}}]}\n\n", p)
		}
		_, _ = fmt.Fprintf(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],%s}\n\n", scriptedUsage)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}],%s}`, strings.Join(parts, ","), scriptedUsage)
}

// request returns recorded request n (from 1).
func (s *scriptedGemini) request(n int) gemini.GenerateContentRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.GreaterOrEqual(s.t, len(s.requests), n, "the agent sent fewer than %d requests", n)
	return s.requests[n-1]
}

// allBodies returns the raw body of every recorded request.
func (s *scriptedGemini) allBodies() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.bodies...)
}

// functionResponses returns the function responses of a request, in order.
func functionResponses(req gemini.GenerateContentRequest) []*gemini.FunctionResponse {
	var out []*gemini.FunctionResponse
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil {
				out = append(out, p.FunctionResponse)
			}
		}
	}
	return out
}

// resultText is the text of a function response.
func resultText(fr *gemini.FunctionResponse) string {
	text, _ := fr.Response["result"].(string)
	return text
}

// newGeminiAgent returns an agent that runs on the real Gemini client against
// the scripted server. mem is the agent's memory; tools are registered on it.
func newGeminiAgent(t *testing.T, script *scriptedGemini, mem *agent.Memory, tools ...shuttle.Tool) *agent.Agent {
	t.Helper()
	server := httptest.NewServer(script)
	t.Cleanup(server.Close)
	client := gemini.NewClientForTest(gemini.Config{APIKey: "test-key", Model: "gemini-3-flash-preview"}, server.URL)

	// The LLM pattern classifier would consume a scripted response.
	cfg := agent.DefaultConfig()
	cfg.PatternConfig = agent.DefaultPatternConfig()
	cfg.PatternConfig.UseLLMClassifier = false
	cfg.MaxContextTokens = 200000
	cfg.ReservedOutputTokens = 1000
	ag := agent.NewAgent(nil, client, agent.WithConfig(cfg), agent.WithName("gemini-agent"), agent.WithMemory(mem))
	for _, tool := range tools {
		ag.RegisterTool(tool)
	}
	return ag
}

// pageTailID finds the tool use id that the truncation tail of a bounded
// result names, as a model reads it.
var pageTailID = regexp.MustCompile(`query_tool_result tool_use_id=(\S+) \(offset, limit\)`)

// TestAgentLoop_AReferenceToTheFirstOfTwoResultsReturnsTheFirst runs the
// agent loop on the real Gemini client. The scripted model calls one tool
// twice in one response, reads the tool use id in the truncation tail of the
// FIRST result, and pages that result with query_tool_result. The page must
// hold the first result. With the tool name as the id of both calls, the turn
// kept one result under that id (the second), and the page returned the
// second result for the first.
//
// The second request also pins the round trip: each result goes back under
// the function name its call was sent under. No request carries a call id.
// The call ids inside the session are the ones the client made, also when
// the API gives an id of its own.
func TestAgentLoop_AReferenceToTheFirstOfTwoResultsReturnsTheFirst(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		streaming bool
		toolName  string
		wireName  string
		apiIDs    []string // the ids the API gives; empty: it gives none
	}{
		{name: "unary, the API gives no id", toolName: "rows", wireName: "rows"},
		{name: "streaming, the API gives no id", streaming: true, toolName: "rows", wireName: "rows"},
		{name: "unary, MCP tool name", toolName: "db:rows", wireName: "db_rows"},
		{name: "unary, the API gives ids", toolName: "rows", wireName: "rows", apiIDs: []string{"fc-1", "fc-2"}},
		{name: "streaming, MCP tool name, the API gives ids", streaming: true, toolName: "db:rows", wireName: "db_rows", apiIDs: []string{"fc-1", "fc-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			script := &scriptedGemini{t: t}
			script.reply = func(_ int, req gemini.GenerateContentRequest) []string {
				responses := functionResponses(req)
				if len(responses) == 0 {
					// Two calls of one tool in one response.
					var parts []string
					for i, which := range []string{"first", "second"} {
						id := ""
						if len(tt.apiIDs) > 0 {
							id = fmt.Sprintf(`"id":%q,`, tt.apiIDs[i])
						}
						parts = append(parts, fmt.Sprintf(`{"functionCall":{%s"name":%q,"args":{"which":%q}}}`, id, tt.wireName, which))
					}
					return parts
				}
				if last := responses[len(responses)-1]; last.Name == "query_tool_result" {
					return []string{`{"text":"done"}`}
				}
				// Page the FIRST result by the id its tail names.
				m := pageTailID.FindStringSubmatch(resultText(responses[0]))
				if m == nil {
					t.Errorf("the first result has no pageable tail: %q", resultText(responses[0]))
					return []string{`{"text":"no tail"}`}
				}
				return []string{fmt.Sprintf(`{"functionCall":{"name":"query_tool_result","args":{"tool_use_id":%q,"offset":0,"limit":3}}}`, m[1])}
			}

			mem := agent.NewMemory()
			mem.SetThresholdBytes(1024) // each result below is larger, so it is bounded and kept whole for the turn
			ag := newGeminiAgent(t, script, mem, &shuttle.MockTool{
				MockName:        tt.toolName,
				MockDescription: "Return the rows of one set",
				MockSchema: &shuttle.JSONSchema{
					Type:       "object",
					Properties: map[string]*shuttle.JSONSchema{"which": {Type: "string"}},
				},
				MockExecute: func(_ context.Context, params map[string]interface{}) (*shuttle.Result, error) {
					which, _ := params["which"].(string)
					return &shuttle.Result{Success: true, Data: strings.Repeat(which+" row\n", 400)}, nil
				},
			})

			ctx := context.Background()
			var err error
			if tt.streaming {
				_, err = ag.ChatWithProgress(ctx, "s-ref", "show me both sets", func(agent.ProgressEvent) {})
			} else {
				_, err = ag.Chat(ctx, "s-ref", "show me both sets")
			}
			require.NoError(t, err, "the turn completes")

			// Round trip: the second request answers both calls under the
			// function name, in call order.
			sent := functionResponses(script.request(2))
			require.Len(t, sent, 2, "the second request carries the two results")
			for i, which := range []string{"first", "second"} {
				assert.Equal(t, tt.wireName, sent[i].Name, "result %d goes back under the sanitized function name", i)
				assert.Contains(t, resultText(sent[i]), which+" row", "result %d is the %s result", i, which)
			}
			// No request of the turn carries a call id on a function part.
			functionParts := 0
			for n, body := range script.allBodies() {
				parts, err := gemini.FunctionPartsOnTheWire(body)
				require.NoError(t, err, "request %d parses", n+1)
				for i, part := range parts {
					assert.NotContains(t, part, "id", "request %d, function part %d carries an id key", n+1, i)
				}
				functionParts += len(parts)
			}
			// Request 2: two calls, two results. Request 3: those four, the
			// page call and the page.
			assert.Equal(t, 4+6, functionParts, "the requests of the turn carry the function parts of both steps")

			// The reference: the page the model asked for by the first
			// result's id holds the first result.
			paged := functionResponses(script.request(3))
			require.NotEmpty(t, paged, "the third request carries the page")
			page := paged[len(paged)-1]
			require.Equal(t, "query_tool_result", page.Name, "the last result of the third request is the page")
			assert.Contains(t, resultText(page), "first row", "the page of the first result holds the first result")
			assert.NotContains(t, resultText(page), "second row", "the page of the first result holds none of the second")

			// The same reference from a host: each call id returns its own result.
			sess, ok := ag.GetSession("s-ref")
			require.True(t, ok, "the session exists")
			batch, ok := sess.FindMessage(func(m agent.Message) bool { return m.Role == "assistant" && len(m.ToolCalls) == 2 })
			require.True(t, ok, "the session holds the assistant row with the two calls")
			firstID, secondID := batch.ToolCalls[0].ID, batch.ToolCalls[1].ID
			require.NotEqual(t, firstID, secondID, "the two calls have different ids")
			require.NotEqual(t, tt.toolName, firstID, "a call id is not the tool name")
			for i, id := range []string{firstID, secondID} {
				assert.True(t, llm.IsMintedToolCallID(id), "call %d: the client made the id %q", i, id)
				assert.NotContains(t, tt.apiIDs, id, "call %d: the id is not the one the API gave", i)
			}
			first, err := ag.InTurnPayloadByToolUseID("s-ref", firstID)
			require.NoError(t, err, "the first call id names a result of this turn")
			assert.True(t, strings.Contains(first, "first row") && !strings.Contains(first, "second row"), "the first call id returns the first result, got %.60q", first)
			second, err := ag.InTurnPayloadByToolUseID("s-ref", secondID)
			require.NoError(t, err, "the second call id names a result of this turn")
			assert.True(t, strings.Contains(second, "second row") && !strings.Contains(second, "first row"), "the second call id returns the second result, got %.60q", second)
		})
	}
}

// contextShape is the compiled context reduced to what the model is sent of
// each row: its role, the call it answers, the calls it makes, its text.
func contextShape(msgs []agent.Message) []string {
	var out []string
	for _, m := range msgs {
		var calls []string
		for _, c := range m.ToolCalls {
			calls = append(calls, c.ID)
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s", m.Role, m.ToolUseID, strings.Join(calls, ","), m.Content))
	}
	return out
}

// TestAgentLoop_ASessionLoadedAfterAFoldPairsTheRightCalls runs six turns on
// the real Gemini client over a SQLite session store; every turn calls the
// same tool once. A fold then keeps the recent assistant rows for their words
// and folds their results, and a seventh turn calls the tool again: its
// result is not folded. A session loaded from the store must compile the
// context the live memory holds: the load drops exactly the calls whose
// results are folded.
//
// What this test proves has changed. When it was written the load found
// those calls by call id, and with the tool name as the id of every call the
// seventh turn's result answered every call of the tool, so the load kept
// the calls whose results were folded. Since the fold-identity fix (#706)
// the load pairs calls and results by position and no longer needs unique
// ids: with every made id set to one value this test still passes. It now
// pins the reload after a fold on the real Gemini client. The proof of the
// id fix is TestAgentLoop_AReferenceToTheFirstOfTwoResultsReturnsTheFirst,
// which fails with repeated ids.
func TestAgentLoop_ASessionLoadedAfterAFoldPairsTheRightCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "s.db")
	rows := func() shuttle.Tool {
		return &shuttle.MockTool{
			MockName: "rows",
			MockExecute: func(context.Context, map[string]interface{}) (*shuttle.Result, error) {
				return &shuttle.Result{Success: true, Data: "id=1 name=widget"}, nil
			},
		}
	}
	// The model says something in the same message as every tool call, then
	// answers once it has the result.
	talking := func(t *testing.T) *scriptedGemini {
		script := &scriptedGemini{t: t}
		script.reply = func(n int, req gemini.GenerateContentRequest) []string {
			last := req.Contents[len(req.Contents)-1]
			if last.Role == "function" {
				return []string{fmt.Sprintf(`{"text":"answer %d"}`, n)}
			}
			return []string{`{"text":"let me check"}`, fmt.Sprintf(`{"functionCall":{"name":"rows","args":{"i":%d}}}`, n)}
		}
		return script
	}
	open := func(t *testing.T) (*agent.Agent, *agent.Memory) {
		t.Helper()
		store, err := agent.NewSessionStore(db, observability.NewNoOpTracer())
		require.NoError(t, err, "the session store opens")
		t.Cleanup(func() { _ = store.Close() })
		mem := agent.NewMemoryWithStore(store)
		return newGeminiAgent(t, talking(t), mem, rows()), mem
	}

	ag, _ := open(t)
	for i := 1; i <= 6; i++ {
		_, err := ag.Chat(ctx, "s-fold", fmt.Sprintf("question %d", i))
		require.NoError(t, err, "turn %d completes", i)
	}
	sess, ok := ag.GetSession("s-fold")
	require.True(t, ok, "the session exists")
	live, ok := sess.SegmentedMem.(*agent.SegmentedMemory)
	require.True(t, ok, "the session has a segmented memory")
	live.SetProtectedRecentTurns(6)
	applied, _ := live.ApplyFoldReply(ctx, "the work so far")
	require.True(t, applied, "the fold did not commit")

	require.Contains(t, strings.Join(contextShape(live.GetMessagesForLLM()), "\n"), "assistant|||let me check", "the fixture has no kept row that lost its call")

	// One more call of the same tool, after the fold: its result stays.
	_, err := ag.Chat(ctx, "s-fold", "question 7")
	require.NoError(t, err, "turn 7 completes")
	want := contextShape(live.GetMessagesForLLM())
	require.Contains(t, strings.Join(want, "\n"), "|id=1 name=widget", "the fixture has no result that is not folded")

	_, loadedMem := open(t)
	loaded, ok := loadedMem.GetOrCreateSessionWithAgent(ctx, "s-fold", "gemini-agent", "").SegmentedMem.(*agent.SegmentedMemory)
	require.True(t, ok, "the loaded session has a segmented memory")
	got := contextShape(loaded.GetMessagesForLLM())
	assert.Equal(t, want, got, "a session loaded after the fold compiles a different context")
	assert.NotContains(t, strings.Join(got, "\n"), "did not complete", "a folded result is reported as a call that did not complete")
}
