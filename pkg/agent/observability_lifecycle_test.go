//go:build fts5

package agent

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/eventlog"
	"github.com/teradata-labs/loom/pkg/llm"
	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
	"github.com/teradata-labs/loom/pkg/observability"
	"github.com/teradata-labs/loom/pkg/types"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// Exercise both supported storage modes; they are alternatives in looms, not
// a synthetic fan-out tracer that production never uses.
func TestDeterministicLifecyclePersistenceAndOTLP(t *testing.T) {
	t.Setenv("LOOM_DATA_DIR", t.TempDir())
	t.Setenv("LOOM_TOOL_CACHE_DIR", t.TempDir())
	for _, mode := range []string{"embedded", "otlp"} {
		t.Run(mode, func(t *testing.T) {
			for _, key := range []string{"OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS", "LOOM_OTLP_HEADERS"} {
				t.Setenv(key, "")
			}
			ctx := types.ContextWithUserID(context.Background(), "alice")
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			var tracer observability.Tracer
			var otel *observability.OTelTracer
			var embedded *observability.EmbeddedTracer
			var mu sync.Mutex
			var exported []*tracepb.Span
			var wire []byte
			var receiverErr error
			tracePath := filepath.Join(t.TempDir(), "traces.db")
			capture := observability.NewMockSpanExporter()
			if mode == "embedded" {
				var err error
				embedded, err = observability.NewEmbeddedTracer(&observability.EmbeddedConfig{
					StorageType: "sqlite", SQLitePath: tracePath, Logger: zap.NewNop(),
				}, observability.WithSpanExporter(capture))
				require.NoError(t, err)
				t.Cleanup(func() { _ = embedded.Close() })
				tracer = embedded
			} else {
				receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
					var request coltracepb.ExportTraceServiceRequest
					if err == nil {
						err = proto.Unmarshal(body, &request)
					}
					mu.Lock()
					defer mu.Unlock()
					if err != nil || r.URL.Path != "/v1/traces" || r.Method != http.MethodPost {
						receiverErr = fmt.Errorf("OTLP request %s %s: %v", r.Method, r.URL.Path, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					wire = append(wire, body...)
					for _, resource := range request.ResourceSpans {
						for _, scope := range resource.ScopeSpans {
							exported = append(exported, scope.Spans...)
						}
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				}))
				t.Cleanup(receiver.Close)
				var err error
				otel, err = observability.NewOTelTracer(observability.OTelConfig{
					Endpoint: receiver.URL + "/v1/traces", Insecure: true,
					ServiceName: "lifecycle-test", FlushInterval: time.Hour,
					Privacy: observability.PrivacyConfig{RedactCredentials: true},
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = otel.Shutdown(context.Background()) })
				tracer = otel
			}

			sessionPath := filepath.Join(t.TempDir(), "sessions.db")
			sessions, err := NewSessionStore(sessionPath, observability.NewNoOpTracer())
			require.NoError(t, err)
			t.Cleanup(func() { _ = sessions.Close() })
			schema, err := os.ReadFile("../storage/sqlite/migrations/000018_trajectories.up.sql")
			require.NoError(t, err)
			_, err = sessions.db.Exec(string(schema))
			require.NoError(t, err)
			archive := eventlog.NewSQLTrajectoryStore(sessions.db, false)
			recorder, err := eventlog.NewNativeRecorder(archive, "loom", `{"alice":["loom"]}`)
			require.NoError(t, err)
			graph := newTestGraphMemoryStore(t)
			_, fact := graphKeySeed(t, graph, "lifecycle-agent")
			model := &scriptedLLM{}
			for _, response := range []*LLMResponse{
				{ToolCalls: []llmtypes.ToolCall{probeCall("c1", "probe", "first")}},
				{ToolCalls: []llmtypes.ToolCall{probeCall("c2", "probe", "second")}},
				{Content: "final answer password=fixtureOnlyCredential"},
			} {
				response.Usage = Usage{InputTokens: 50, OutputTokens: 25, TotalTokens: 75, CostUSD: 0.0037}
				model.steps = append(model.steps, func(context.Context) (*LLMResponse, error) { return response, nil })
			}
			cfg := DefaultConfig()
			cfg.Name = "lifecycle-agent"
			cfg.PatternConfig = DefaultPatternConfig()
			cfg.PatternConfig.UseLLMClassifier = false
			ag := NewAgent(&mockBackend{}, llm.NewInstrumentedProvider(model, tracer),
				WithConfig(cfg), WithTracer(tracer), WithMemory(NewMemoryWithStore(sessions)),
				WithTrajectoryRecorder(recorder),
				WithGraphMemoryStore(graph, &loomv1.GraphMemoryConfig{Enabled: true, MaxContextTokens: 2000}),
				WithCompressorLLM(llm.NewInstrumentedProvider(&searchQueryLLM{content: "fraud"}, tracer)))
			probe := &dispatchProbeTool{name: "probe"}
			ag.RegisterTool(probe)
			response, err := ag.Chat(ctx, "lifecycle-session", "recall fraud and run both probes")
			require.NoError(t, err)
			require.Equal(t, []string{"first", "second"}, probe.executed())
			require.Equal(t, 3, response.TurnLLMCalls)
			require.Equal(t, 150, response.TurnUsage.InputTokens)
			require.Equal(t, 75, response.TurnUsage.OutputTokens)
			require.Equal(t, 225, response.TurnUsage.TotalTokens)
			require.InDelta(t, 0.0111, response.TurnUsage.CostUSD, 0.000001)
			require.NoError(t, sessions.Close())
			sessions, err = NewSessionStore(sessionPath, observability.NewNoOpTracer())
			require.NoError(t, err)
			archive = eventlog.NewSQLTrajectoryStore(sessions.db, false)
			history, err := sessions.LoadMessages(ctx, "lifecycle-session")
			require.NoError(t, err)
			require.Len(t, history, 6)
			require.Equal(t, []string{"c1", "c2"}, []string{history[2].ToolUseID, history[4].ToolUseID})
			require.Equal(t, response.Content, history[5].Content)
			foreign := types.ContextWithUserID(ctx, "bob")
			_, err = sessions.LoadSession(foreign, "lifecycle-session")
			require.ErrorIs(t, err, ErrSessionNotFound)
			roots, err := archive.List(ctx, "alice", "loom", "", "", 10)
			require.NoError(t, err)
			require.Len(t, roots.Trajectories, 1)
			page, err := archive.ReadPage(ctx, "alice", "loom", roots.Trajectories[0].TraceID, "", 100)
			require.NoError(t, err)
			var kinds []string
			var turnID string
			for _, ev := range page.Events {
				kinds = append(kinds, ev.EventType)
				var data struct {
					Data struct {
						TurnID string `json:"turnId"`
					} `json:"data"`
				}
				require.NoError(t, json.Unmarshal([]byte(ev.EventJSON), &data))
				if turnID == "" {
					turnID = data.Data.TurnID
				}
				require.NotEmpty(t, data.Data.TurnID)
				require.Equal(t, turnID, data.Data.TurnID)
			}
			require.Equal(t, []string{"turn/start", "model/request", "model/response", "tool/call", "tool/result", "model/request", "model/response", "tool/call", "tool/result", "model/request", "model/response", "turn/end"}, kinds)
			require.Contains(t, page.Events[1].EventJSON, fact.Content, "retrieved graph memory reaches the provider request")
			require.Contains(t, page.Events[11].EventJSON, response.Content)
			_, err = archive.ReadPage(foreign, "bob", "loom", roots.Trajectories[0].TraceID, "", 100)
			require.ErrorIs(t, err, eventlog.ErrTrajectoryNotFound)
			require.NoError(t, tracer.Flush(ctx))
			if embedded != nil {
				spans := capture.GetExportedSpans()
				counts := map[string]int{}
				for _, span := range spans {
					counts[span.Name]++
				}
				require.Equal(t, 5, counts[observability.SpanLLMCompletion], "three main calls plus query and rerank side-calls")
				require.Equal(t, 2, counts["agent.tool_execution"])
				require.Equal(t, 1, counts["graph_memory.recall"])
				for _, span := range spans {
					require.Equal(t, "lifecycle-session", span.Attributes[observability.AttrSessionID], span.Name)
					if span.Name == observability.SpanLLMCompletion && span.Attributes[observability.AttrLLMModel] == model.Model() {
						require.Equal(t, 50, span.Attributes["llm.tokens.input"])
						require.Equal(t, 25, span.Attributes["llm.tokens.output"])
					}
				}
				require.NoError(t, embedded.Close())
				db, err := sql.Open("sqlite3", tracePath)
				require.NoError(t, err)
				defer db.Close()
				var count, tokens int
				require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM eval_runs WHERE session_id=?", "lifecycle-session").Scan(&count))
				require.Equal(t, len(spans), count, "all native spans survive tracer shutdown")
				require.NoError(t, db.QueryRow("SELECT SUM(token_count) FROM eval_runs WHERE session_id=? AND model=?", "lifecycle-session", model.Model()).Scan(&tokens))
				require.Equal(t, 225, tokens)
				for _, span := range spans {
					var raw string
					require.NoError(t, db.QueryRow("SELECT configuration_json FROM eval_runs WHERE id=?", span.SpanID).Scan(&raw))
					var stored struct {
						Span struct {
							TraceID  string    `json:"trace_id"`
							ParentID string    `json:"parent_id"`
							Name     string    `json:"name"`
							Start    time.Time `json:"start_time"`
							End      time.Time `json:"end_time"`
						} `json:"loom.span"`
					}
					require.NoError(t, json.Unmarshal([]byte(raw), &stored))
					require.Equal(t, span.TraceID, stored.Span.TraceID)
					require.Equal(t, span.ParentID, stored.Span.ParentID)
					require.Equal(t, span.Name, stored.Span.Name)
					require.True(t, span.StartTime.Equal(stored.Span.Start))
					require.True(t, span.EndTime.Equal(stored.Span.End))
				}
				t.Logf("native: %d persisted spans, %d trajectory events, %d history messages", count, len(page.Events), len(history))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			require.NoError(t, receiverErr)
			require.NotEmpty(t, wire)
			require.NotContains(t, string(wire), "fixtureOnlyCredential")
			require.Contains(t, string(wire), "final answer")
			require.Contains(t, string(wire), "[REDACTED]")
			byID := map[string]*tracepb.Span{}
			counts := map[string]int{}
			var root *tracepb.Span
			for _, span := range exported {
				byID[hex.EncodeToString(span.SpanId)] = span
				counts[span.Name]++
				if span.Name == "agent.chat" {
					root = span
				}
			}
			require.NotNil(t, root)
			require.Equal(t, 5, counts[observability.SpanLLMCompletion], "three main calls plus query and rerank side-calls")
			require.Equal(t, 2, counts["agent.tool_execution"])
			require.Equal(t, 1, counts["graph_memory.recall"])
			for _, span := range exported {
				require.Equal(t, root.TraceId, span.TraceId)
				require.GreaterOrEqual(t, span.EndTimeUnixNano, span.StartTimeUnixNano)
				attrs := map[string]string{}
				for _, attr := range span.Attributes {
					attrs[attr.Key] = attr.Value.GetStringValue()
				}
				if span.Name == observability.SpanLLMCompletion {
					require.Contains(t, attrs, "gen_ai.usage.input_tokens")
					require.Contains(t, attrs, "gen_ai.usage.output_tokens")
					for _, attr := range span.Attributes {
						if attrs["gen_ai.request.model"] == model.Model() && attr.Key == "gen_ai.usage.input_tokens" {
							require.EqualValues(t, 50, attr.Value.GetIntValue())
						}
						if attrs["gen_ai.request.model"] == model.Model() && attr.Key == "gen_ai.usage.output_tokens" {
							require.EqualValues(t, 25, attr.Value.GetIntValue())
						}
					}
				}
				require.Equal(t, "lifecycle-session", attrs[observability.AttrSessionID], span.Name)
				if span == root {
					continue
				}
				parent := byID[hex.EncodeToString(span.ParentSpanId)]
				require.NotNil(t, parent, "missing parent for %s", span.Name)
				require.LessOrEqual(t, parent.StartTimeUnixNano, span.StartTimeUnixNano)
				require.GreaterOrEqual(t, parent.EndTimeUnixNano, span.EndTimeUnixNano)
			}
			t.Logf("OTLP: %d spans, %d trajectory events, %d history messages, 225 main-loop tokens", len(exported), len(page.Events), len(history))
		})
	}
}
