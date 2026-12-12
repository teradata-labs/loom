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
			s := &presenceGatewayServer{
				trace: &loomv1.Trace{
					TotalDurationMs: tt.time,
					TotalCost:       &loomv1.CostInfo{TotalCostUsd: tt.cost},
					Spans: []*loomv1.Span{{
						EndTimeUs:  tt.time,
						DurationUs: tt.time,
						Events:     []*loomv1.SpanEvent{{TimestampUs: tt.time}},
					}},
				},
				session: &loomv1.Session{TotalCostUsd: tt.cost},
			}
			mux := runtime.NewServeMux(runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{}))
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
			trace := read("/v1/traces/test")
			check(trace, "totalDurationMs", tt.wantTime)
			check(trace["totalCost"].(map[string]any), "totalCostUsd", tt.wantCost)
			span := trace["spans"].([]any)[0].(map[string]any)
			check(span, "endTimeUs", tt.wantTime)
			check(span, "durationUs", tt.wantTime)
			event := span["events"].([]any)[0].(map[string]any)
			check(event, "timestampUs", tt.wantTime)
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
			require.Equal(t, tt.end, got.EndTimeUs)
			require.Equal(t, tt.duration, got.DurationUs)
			require.Equal(t, tt.event, got.Events[0].TimestampUs)
		})
	}

	zero := &observability.Span{StartTime: epoch, EndTime: epoch}
	require.Nil(t, convertStoredTraceToProto(&storedTrace{}).TotalDurationMs)
	require.Equal(t, proto.Int64(0), convertStoredTraceToProto(&storedTrace{Spans: []*observability.Span{zero}}).TotalDurationMs)
	require.Nil(t, convertStoredTraceToProto(&storedTrace{Spans: []*observability.Span{zero, {}}}).TotalDurationMs)
	require.Nil(t, knownCostUSD(0))
	require.Equal(t, proto.Float64(1.25), knownCostUSD(1.25))
}
