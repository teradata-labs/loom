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

package failurerecovery

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teradata-labs/loom/pkg/prompts"
)

type mapPrompts struct {
	prompts.PromptRegistry
	values map[string]string
}

func (m *mapPrompts) Get(_ context.Context, key string, vars map[string]interface{}) (string, error) {
	v, ok := m.values[key]
	if !ok {
		return "", fmt.Errorf("prompt not found: %s", key)
	}
	return prompts.Interpolate(v, vars), nil
}

func TestPromptSource_RegistryWithFallback(t *testing.T) {
	ctx := context.Background()
	vars := map[string]interface{}{"class": "guardrail", "error": "boom"}

	// No registry: built-in text with variables rendered.
	got := promptSource{}.render(ctx, promptLesson, vars)
	assert.Contains(t, got, "Failure class: guardrail")
	assert.Contains(t, got, "Error: boom")
	assert.NotContains(t, got, "{{")

	// Registry without the key: still the built-in text.
	empty := promptSource{reg: &mapPrompts{values: map[string]string{}}}
	assert.Equal(t, got, empty.render(ctx, promptLesson, vars))

	// Registry with the key: its text is used.
	tuned := promptSource{reg: &mapPrompts{values: map[string]string{promptLesson: "TUNED {{.class}}"}}}
	assert.Equal(t, "TUNED guardrail", tuned.render(ctx, promptLesson, vars))

	// Unrendered placeholder in the registry text is never used.
	bad := promptSource{reg: &mapPrompts{values: map[string]string{promptLesson: "BAD {{.missing}}"}}}
	assert.Equal(t, got, bad.render(ctx, promptLesson, vars))
}

// The shipped YAML registers every key with text identical to the built-in
// fallback, so moving the text out of Go did not change behaviour.
func TestShippedPromptsMatchFallbacks(t *testing.T) {
	reg := prompts.NewFileRegistry("../../prompts")
	require.NoError(t, reg.Reload(context.Background()))
	require.NotEmpty(t, promptFallbacks)
	for key, fallback := range promptFallbacks {
		got, err := reg.Get(context.Background(), key, nil)
		require.NoError(t, err, key)
		assert.Equal(t, fallback, got, key)
	}
}
