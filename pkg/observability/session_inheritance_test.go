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

package observability

import (
	"context"
	"sync"
	"testing"
)

// assertSessionInheritance checks the session.id inheritance rule that every
// tracer applies in StartSpan (inheritParentSessionID).
func assertSessionInheritance(t *testing.T, tr Tracer) {
	t.Helper()
	ctx := context.Background()

	t.Run("child and grandchild inherit the parent's session.id", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(ctx, "agent.conversation_loop", WithAttribute(AttrSessionID, "sess-opt"))
		childCtx, child := tr.StartSpan(parentCtx, "graph_memory.extract")
		_, grandChild := tr.StartSpan(childCtx, SpanLLMCompletion)
		if got := child.Attributes[AttrSessionID]; got != "sess-opt" {
			t.Errorf("child session.id = %v, want sess-opt", got)
		}
		if got := grandChild.Attributes[AttrSessionID]; got != "sess-opt" {
			t.Errorf("grandchild session.id = %v, want sess-opt", got)
		}
		tr.EndSpan(grandChild)
		tr.EndSpan(child)
		tr.EndSpan(parent)
	})

	t.Run("session.id set on the parent before the child starts is inherited", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(ctx, "agent.conversation_loop")
		parent.SetAttribute(AttrSessionID, "sess-late-set")
		_, child := tr.StartSpan(parentCtx, "graph_memory.recall")
		if got := child.Attributes[AttrSessionID]; got != "sess-late-set" {
			t.Errorf("child session.id = %v, want sess-late-set", got)
		}
		tr.EndSpan(child)
		tr.EndSpan(parent)
	})

	t.Run("child keeps its own session.id", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(ctx, "agent.conversation_loop", WithAttribute(AttrSessionID, "sess-parent"))
		_, child := tr.StartSpan(parentCtx, "agent.delegate", WithAttribute(AttrSessionID, "sess-child"))
		if got := child.Attributes[AttrSessionID]; got != "sess-child" {
			t.Errorf("child session.id = %v, want sess-child", got)
		}
		tr.EndSpan(child)
		tr.EndSpan(parent)
	})

	t.Run("parent without session.id gives the child none", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(ctx, "agent.conversation_loop")
		_, child := tr.StartSpan(parentCtx, SpanLLMCompletion)
		if got, ok := child.Attributes[AttrSessionID]; ok {
			t.Errorf("child session.id = %v, want no attribute", got)
		}
		tr.EndSpan(child)
		tr.EndSpan(parent)
	})

	t.Run("concurrent parent assignment is race-free", func(t *testing.T) {
		parentCtx, parent := tr.StartSpan(ctx, "agent.conversation_loop")
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_, child := tr.StartSpan(parentCtx, "graph_memory.extract")
				if got, ok := child.Attributes[AttrSessionID]; ok && got != "sess-race" {
					t.Errorf("child session.id = %v, want sess-race or none", got)
				}
				tr.EndSpan(child)
			}
		}()
		for i := 0; i < 200; i++ {
			parent.SetAttribute(AttrSessionID, "sess-race")
			parent.SetAttribute("conversation.turns", i)
		}
		wg.Wait()
		tr.EndSpan(parent)
	})
}

func TestSessionIDInheritance_OTelTracer(t *testing.T) {
	tr, _ := newInMemoryOTelTracer(t)
	assertSessionInheritance(t, tr)
}

func TestSessionIDInheritance_EmbeddedTracer(t *testing.T) {
	tr, err := NewEmbeddedTracer(&EmbeddedConfig{StorageType: "memory", FlushInterval: 0})
	if err != nil {
		t.Fatalf("NewEmbeddedTracer: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	assertSessionInheritance(t, tr)
}

func TestSessionIDInheritance_MockTracer(t *testing.T) {
	assertSessionInheritance(t, NewMockTracer())
}

func TestSessionIDInheritance_NoOpTracer(t *testing.T) {
	assertSessionInheritance(t, NewNoOpTracer())
}
