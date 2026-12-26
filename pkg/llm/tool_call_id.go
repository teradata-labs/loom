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
	"crypto/rand"
	"encoding/hex"
	"strings"
)

// MintedToolCallIDPrefix starts every tool call id that loom made itself:
// for every Gemini call, and for an Ollama call whose response carried no id.
// A provider client that sends
// call ids back (Ollama) tests an id with IsMintedToolCallID first: the
// provider did not issue a minted id, so the client leaves it out of the
// request. The Gemini client sends no call id at all.
const MintedToolCallIDPrefix = "loomcall_"

// toolCallIDRandomBytes is the number of random bytes in an id that loom
// makes. 12 bytes (96 bits) are 24 hex characters, so a minted id has 33
// characters. OpenAI's error text gives 40 characters as the longest tool
// call id it accepts (not verified here with a live call), and a session can
// move to another provider that replays the id.
const toolCallIDRandomBytes = 12

// NewToolCallID returns an id that loom makes for a tool call:
// MintedToolCallIDPrefix and 24 lowercase hex characters from crypto/rand.
// The Gemini client calls it for every call, and the Ollama client for a call
// that Ollama returned with no id, so that the agent, the session store and
// the event log can tell two calls apart.
//
// The id uses no counter and no session state. Two ids are equal only when
// two 96-bit random values are equal, so an id made in a later turn, or by
// another process that resumed the session, does not repeat an earlier one.
// The characters are in [a-z0-9_], which the Anthropic and Bedrock id pattern
// (^[a-zA-Z0-9_-]+$) accepts.
func NewToolCallID() string {
	return NewPrefixedToolCallID(MintedToolCallIDPrefix)
}

// NewPrefixedToolCallID returns prefix and 24 lowercase hex characters from
// crypto/rand. NewToolCallID calls it with MintedToolCallIDPrefix. The agent
// calls it with "slash_" for the tool call it writes when a slash command
// loads a skill (pkg/agent/skill_slash_load.go): that id is not a minted id
// in the sense of IsMintedToolCallID, and a provider client sends it back as
// it is.
//
// The caller chooses a prefix of [a-zA-Z0-9_-] characters and of at most 16
// characters, so that the id stays within 40 characters. The random part is
// 96 bits: two ids with one prefix are equal only when two such values are
// equal.
func NewPrefixedToolCallID(prefix string) string {
	var b [toolCallIDRandomBytes]byte
	// crypto/rand.Read always fills b and never returns an error (Go 1.24+):
	// it stops the process if the system source fails.
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// IsMintedToolCallID reports whether id is one that NewToolCallID made. The
// Ollama client calls it when it converts the history for a request, to send
// back only the ids Ollama issued.
func IsMintedToolCallID(id string) bool {
	return strings.HasPrefix(id, MintedToolCallIDPrefix)
}
