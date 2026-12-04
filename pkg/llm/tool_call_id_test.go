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

package llm

import (
	"regexp"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mintedToolCallIDForm is the documented form of a minted id.
var mintedToolCallIDForm = regexp.MustCompile(`^loomcall_[0-9a-f]{24}$`)

// TestNewToolCallID pins the form of a minted tool call id and that
// IsMintedToolCallID recognizes it and nothing a provider issues.
func TestNewToolCallID(t *testing.T) {
	t.Parallel()
	id := NewToolCallID()
	assert.Regexp(t, mintedToolCallIDForm, id, "a minted id is the prefix and 24 hex characters")
	assert.LessOrEqual(t, len(id), 40, "a minted id fits the 40-character limit of OpenAI")
	assert.True(t, IsMintedToolCallID(id), "a minted id is recognized")

	tests := []struct {
		name string
		id   string
		want bool
	}{
		{name: "minted", id: MintedToolCallIDPrefix + "00112233445566778899aabb", want: true},
		{name: "empty", id: "", want: false},
		{name: "tool name", id: "get_weather", want: false},
		{name: "Anthropic id", id: "toolu_01A09q90qw90lq917835lq9", want: false},
		{name: "OpenAI id", id: "call_abc123", want: false},
		{name: "prefix in the middle", id: "x_loomcall_00", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsMintedToolCallID(tt.id), "IsMintedToolCallID(%q)", tt.id)
		})
	}
}

// TestNewPrefixedToolCallID pins that the id is the caller's prefix and 24
// lowercase hex characters, that two ids with one prefix differ, and that
// only the minted prefix makes a minted id.
func TestNewPrefixedToolCallID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		prefix     string
		wantForm   string
		wantMinted bool
	}{
		{name: "the slash load prefix", prefix: "slash_", wantForm: `^slash_[0-9a-f]{24}$`},
		{name: "the minted prefix", prefix: MintedToolCallIDPrefix, wantForm: `^loomcall_[0-9a-f]{24}$`, wantMinted: true},
		{name: "no prefix", prefix: "", wantForm: `^[0-9a-f]{24}$`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			first, second := NewPrefixedToolCallID(tt.prefix), NewPrefixedToolCallID(tt.prefix)
			assert.Regexp(t, regexp.MustCompile(tt.wantForm), first, "the id is the prefix and 24 hex characters")
			assert.Len(t, first, len(tt.prefix)+24, "the random part has 24 characters")
			assert.NotEqual(t, first, second, "two ids with one prefix differ")
			assert.Equal(t, tt.wantMinted, IsMintedToolCallID(first), "IsMintedToolCallID(%q)", first)
		})
	}
}

// TestNewToolCallID_ConcurrentCallsDoNotCollide makes ids from many
// goroutines, as provider clients shared across sessions do, and requires
// every id to be different. It runs under -race.
func TestNewToolCallID_ConcurrentCallsDoNotCollide(t *testing.T) {
	t.Parallel()
	const goroutines, perGoroutine = 16, 500
	ids := make(chan string, goroutines*perGoroutine)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				ids <- NewToolCallID()
			}
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]bool, goroutines*perGoroutine)
	for id := range ids {
		require.False(t, seen[id], "minted id %q appears twice", id)
		seen[id] = true
	}
	assert.Len(t, seen, goroutines*perGoroutine, "every minted id is different")
}
