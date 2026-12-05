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

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestTruncateString(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		maxLen int
		want   string
	}{
		{"shorter than the limit", "abc", 5, "abc"},
		{"exactly the limit", "abcde", 5, "abcde"},
		{"ASCII over the limit", "abcdef", 3, "abc..."},
		{"empty", "", 3, ""},
		{"cut falls on a rune boundary", "ab\u00e9cd", 4, "ab\u00e9..."},
		{"cut inside a 2-byte rune", "ab\u00e9cd", 3, "ab..."},
		{"cut inside a 3-byte rune, first continuation byte", "a\u4e16b", 2, "a..."},
		{"cut inside a 3-byte rune, second continuation byte", "a\u4e16b", 3, "a..."},
		{"cut inside a 4-byte rune", "a\U0001F600b", 3, "a..."},
		{"limit smaller than the first rune", "\u4e16\u754c", 2, "..."},
		{"zero limit", "abc", 0, "..."},
		{"negative limit", "abc", -1, "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateString(tt.in, tt.maxLen)
			assert.Equal(t, tt.want, got)
			assert.True(t, utf8.ValidString(got), "result must be valid UTF-8")
		})
	}
}

// A multibyte string cut at every possible length must stay valid UTF-8.
func TestTruncateStringAlwaysValidUTF8(t *testing.T) {
	s := strings.Repeat("a\u00e9\u4e16\U0001F600", 8)
	for maxLen := 0; maxLen <= len(s); maxLen++ {
		got := truncateString(s, maxLen)
		assert.True(t, utf8.ValidString(got), "maxLen=%d gave invalid UTF-8: %q", maxLen, got)
		assert.LessOrEqual(t, len(strings.TrimSuffix(got, "...")), maxLen)
	}
}
