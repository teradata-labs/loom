// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/runtime/protoiface"
)

// telemetryJSON gives protojson a read-only view of the v1 response.
// Changing the original scalars to optional breaks generated Go clients.
// The additive *_recorded flags carry presence over gRPC. REST clients also
// need the original JSON key when the recorded value is exactly zero.
func telemetryJSON(_ context.Context, response proto.Message) (any, error) {
	switch response.(type) {
	case *loomv1.Trace, *loomv1.Session, *loomv1.ListSessionsResponse, *loomv1.ListAllSessionsResponse,
		*loomv1.WeaveResponse, *loomv1.WeaveProgress:
		return telemetryView{response.ProtoReflect()}, nil
	}
	return response, nil
}

var telemetryPresence = map[protoreflect.FullName]protoreflect.Name{
	"loom.v1.CostInfo.total_cost_usd_recorded": "total_cost_usd",
	"loom.v1.Session.total_cost_usd_recorded":  "total_cost_usd",
	"loom.v1.Trace.total_duration_ms_recorded": "total_duration_ms",
	"loom.v1.Span.end_time_us_recorded":        "end_time_us",
	"loom.v1.Span.duration_us_recorded":        "duration_us",
	"loom.v1.SpanEvent.timestamp_us_recorded":  "timestamp_us",
}

type telemetryView struct{ protoreflect.Message }

func (m telemetryView) ProtoReflect() protoreflect.Message { return m }

// Generated fast paths require the concrete generated message. Use the
// reflection implementation for this view, including initialization checks.
func (telemetryView) ProtoMethods() *protoiface.Methods { return nil }

// Range preserves protojson's normal handling of int64, enums, maps and
// nested messages. Only a true presence flag can add a default-valued field.
func (m telemetryView) Range(yield func(protoreflect.FieldDescriptor, protoreflect.Value) bool) {
	m.Message.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			// Attribute keys and values are user data, never field names.
		case fd.Message() != nil && fd.IsList():
			v = protoreflect.ValueOfList(telemetryList{v.List()})
		case fd.Message() != nil:
			v = protoreflect.ValueOfMessage(telemetryView{v.Message()})
		case fd.Kind() == protoreflect.BoolKind && !fd.IsList() && v.Bool():
			if name, ok := telemetryPresence[fd.FullName()]; ok {
				value := m.Descriptor().Fields().ByName(name)
				if value != nil && !m.Has(value) && !yield(value, m.Get(value)) {
					return false
				}
			}
		}
		return yield(fd, v)
	})
}

type telemetryList struct{ protoreflect.List }

func (l telemetryList) Get(i int) protoreflect.Value {
	return protoreflect.ValueOfMessage(telemetryView{l.List.Get(i).Message()})
}
