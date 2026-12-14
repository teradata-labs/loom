// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/observability"
	"google.golang.org/protobuf/proto"
)

type presenceGatewayServer struct {
	loomv1.UnimplementedLoomServiceServer
	trace   *loomv1.Trace
	session *loomv1.Session
}

func (s *presenceGatewayServer) GetTrace(context.Context, *loomv1.GetTraceRequest) (*loomv1.Trace, error) {
	return s.trace, nil
}

func (s *presenceGatewayServer) GetSession(context.Context, *loomv1.GetSessionRequest) (*loomv1.Session, error) {
	return s.session, nil
}

func TestTelemetryPresenceGatewayJSON(t *testing.T) {
	for _, tt := range []struct {
		name     string
		time     *int64
		cost     *float64
		wantTime any
		wantCost any
	}{
		{name: "absent"},
		{name: "zero", time: proto.Int64(0), cost: proto.Float64(0), wantTime: "0", wantCost: float64(0)},
		{name: "nonzero", time: proto.Int64(42), cost: proto.Float64(1.25), wantTime: "42", wantCost: 1.25},
	} {
		t.Run(tt.name, func(t *testing.T) {
			event := &loomv1.SpanEvent{}
			span := &loomv1.Span{Events: []*loomv1.SpanEvent{event}, Attributes: map[string]string{"duration_us_recorded": "true"}}
			trace := &loomv1.Trace{Spans: []*loomv1.Span{span}, RootSpan: span, TotalCost: &loomv1.CostInfo{}}
			session := &loomv1.Session{}
			if tt.time != nil {
				trace.TotalDurationMs, trace.TotalDurationMsRecorded = *tt.time, true
				span.EndTimeUs, span.EndTimeUsRecorded = *tt.time, true
				span.DurationUs, span.DurationUsRecorded = *tt.time, true
				event.TimestampUs, event.TimestampUsRecorded = *tt.time, true
			}
			if tt.cost != nil {
				trace.TotalCost.TotalCostUsd, trace.TotalCost.TotalCostUsdRecorded = *tt.cost, true
				session.TotalCostUsd, session.TotalCostUsdRecorded = *tt.cost, true
			}
			// Check explicit zeros survive a real protobuf serialization boundary.
			s := &presenceGatewayServer{trace: &loomv1.Trace{}, session: &loomv1.Session{}}
			roundTrip := func(in, out proto.Message) {
				t.Helper()
				b, err := proto.Marshal(in)
				require.NoError(t, err)
				require.NoError(t, proto.Unmarshal(b, out))
			}
			roundTrip(trace, s.trace)
			roundTrip(session, s.session)
			mux := runtime.NewServeMux(runtime.WithForwardResponseRewriter(telemetryJSON), runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{}))
			require.NoError(t, loomv1.RegisterLoomServiceHandlerServer(context.Background(), mux, s))

			read := func(path string) map[string]any {
				t.Helper()
				recorder := httptest.NewRecorder()
				mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var result map[string]any
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
				return result
			}
			check := func(m map[string]any, key string, want any) {
				t.Helper()
				got, exists := m[key]
				require.Equal(t, want != nil, exists, "field %s", key)
				if want != nil {
					require.Equal(t, want, got, "field %s", key)
				}
			}
			result := read("/v1/traces/test")
			check(result, "totalDurationMs", tt.wantTime)
			check(result["totalCost"].(map[string]any), "totalCostUsd", tt.wantCost)
			check(result["rootSpan"].(map[string]any), "durationUs", tt.wantTime)
			spanJSON := result["spans"].([]any)[0].(map[string]any)
			check(spanJSON, "endTimeUs", tt.wantTime)
			check(spanJSON, "durationUs", tt.wantTime)
			eventJSON := spanJSON["events"].([]any)[0].(map[string]any)
			check(eventJSON, "timestampUs", tt.wantTime)
			check(read("/v1/sessions/test"), "totalCostUsd", tt.wantCost)
		})
	}
}

func TestTelemetryPresenceSourceMapping(t *testing.T) {
	epoch := time.Unix(0, 0)
	for _, tt := range []struct {
		name                 string
		span                 *observability.Span
		end, duration, event *int64
	}{
		{name: "unknown", span: &observability.Span{Events: []observability.Event{{}}}},
		{name: "recorded zero", span: &observability.Span{StartTime: epoch, EndTime: epoch, Events: []observability.Event{{Timestamp: epoch}}}, end: proto.Int64(0), duration: proto.Int64(0), event: proto.Int64(0)},
		{name: "nonzero", span: &observability.Span{StartTime: epoch, EndTime: epoch.Add(time.Millisecond), Duration: time.Millisecond, Events: []observability.Event{{Timestamp: epoch.Add(time.Millisecond)}}}, end: proto.Int64(1000), duration: proto.Int64(1000), event: proto.Int64(1000)},
		{name: "duration without timestamps", span: &observability.Span{Duration: time.Microsecond, Events: []observability.Event{{}}}, duration: proto.Int64(1)},
		{name: "missing duration despite timestamps", span: &observability.Span{StartTime: epoch, EndTime: epoch.Add(time.Millisecond), Events: []observability.Event{{}}}, end: proto.Int64(1000)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := convertSpanToProto(tt.span)
			require.Equal(t, tt.end, recordedTime(got.EndTimeUs, got.EndTimeUsRecorded))
			require.Equal(t, tt.duration, recordedTime(got.DurationUs, got.DurationUsRecorded))
			require.Equal(t, tt.event, recordedTime(got.Events[0].TimestampUs, got.Events[0].TimestampUsRecorded))
		})
	}

	zero := &observability.Span{StartTime: epoch, EndTime: epoch}
	require.False(t, convertStoredTraceToProto(&storedTrace{}).TotalDurationMsRecorded)
	known := convertStoredTraceToProto(&storedTrace{Spans: []*observability.Span{zero}})
	require.True(t, known.TotalDurationMsRecorded)
	require.Zero(t, known.TotalDurationMs)
	require.False(t, convertStoredTraceToProto(&storedTrace{Spans: []*observability.Span{zero, {}}}).TotalDurationMsRecorded)
}
