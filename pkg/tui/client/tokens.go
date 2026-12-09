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
package client

import (
	"fmt"

	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
)

// PromptTokens is the whole prompt an LLMCost covers: the uncached input plus
// the tokens read from and written to the prompt cache. LLMCost.input_tokens
// (and total_tokens, input + output) leave the cache buckets out, so with
// prompt caching on a turn that sent 8K tokens and cost $0.04 reported
// "Tokens: 93". Clients that show how many tokens a turn used read this.
func PromptTokens(c *loomv1.LLMCost) int64 {
	return int64(c.GetInputTokens()) + int64(c.GetCacheReadInputTokens()) + int64(c.GetCacheCreationInputTokens())
}

// TurnTokens is every token an LLMCost covers: PromptTokens plus the output.
func TurnTokens(c *loomv1.LLMCost) int64 {
	return PromptTokens(c) + int64(c.GetOutputTokens())
}

// FormatTurnTokens renders an LLMCost's tokens for a one-line summary:
// "8,505" or, when part of the prompt came from or went to the prompt cache,
// "8,505 (8,000 cache read, 412 cache write)". Empty when it covers no tokens.
func FormatTurnTokens(c *loomv1.LLMCost) string {
	total := TurnTokens(c)
	if total == 0 {
		return ""
	}
	s := groupDigits(total)
	read, write := int64(c.GetCacheReadInputTokens()), int64(c.GetCacheCreationInputTokens())
	switch {
	case read > 0 && write > 0:
		s += fmt.Sprintf(" (%s cache read, %s cache write)", groupDigits(read), groupDigits(write))
	case read > 0:
		s += fmt.Sprintf(" (%s cache read)", groupDigits(read))
	case write > 0:
		s += fmt.Sprintf(" (%s cache write)", groupDigits(write))
	}
	return s
}

// groupDigits writes n with comma thousands separators: 1234567 → "1,234,567".
func groupDigits(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprintf("%d", n)
	out := make([]byte, 0, len(s)+len(s)/3+1)
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}
