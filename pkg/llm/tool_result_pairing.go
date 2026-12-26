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

// EmptyIDCalls pairs tool results that carry no tool use id with the tool
// calls that carry none, by position. A provider client that converts a
// history for a request uses one per conversion (the Ollama and Gemini
// clients do): a result can name its call only by id, and some stored
// sessions hold calls and results with no id at all (Ollama before v0.12.10
// returns none; the Azure OpenAI client keeps an incomplete call with none).
//
// The rule: a result with an empty id answers the first call with an empty id
// of the nearest preceding assistant row that no earlier result has answered.
// A call that has an id is never paired this way; its result names it.
//
// The zero value is ready to use. It is not safe for concurrent use; a
// conversion owns its own value.
type EmptyIDCalls struct {
	names []string
}

// Reset forgets the calls of the previous assistant row. The client calls it
// when the walk reaches an assistant row, before it adds that row's calls.
func (c *EmptyIDCalls) Reset() {
	c.names = c.names[:0]
}

// Add records a call with an empty id of the current assistant row, under the
// function name the client sends for it. The client calls it in call order.
func (c *EmptyIDCalls) Add(name string) {
	c.names = append(c.names, name)
}

// Next returns the function name of the first call that no result has
// answered yet, and marks it answered. ok is false when no such call is left.
// The client calls it for a tool row with an empty id.
func (c *EmptyIDCalls) Next() (name string, ok bool) {
	if len(c.names) == 0 {
		return "", false
	}
	name, c.names = c.names[0], c.names[1:]
	return name, true
}
