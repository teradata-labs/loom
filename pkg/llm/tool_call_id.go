// Copyright 2026 Teradata

package llm

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
)

// MintedToolCallIDPrefix starts every tool call id that loom made itself
// because the provider's response carried none. A provider client tests an id
// with IsMintedToolCallID before it sends the id back: the provider did not
// issue a minted id, so the client leaves it out of the request.
const MintedToolCallIDPrefix = "loomcall_"

// mintedToolCallIDRandomBytes is the number of random bytes in a minted id.
// 12 bytes (96 bits) keep the id at 33 characters. OpenAI refuses a tool call
// id longer than 40 characters, and a session can move to another provider
// that replays the id.
const mintedToolCallIDRandomBytes = 12

// NewToolCallID returns an id for a tool call whose provider gave none:
// MintedToolCallIDPrefix and 24 lowercase hex characters from crypto/rand.
// The Gemini client calls it for each such call, so that the agent, the
// session store and the event log can tell two calls of one tool apart.
//
// The id uses no counter and no session state. Two ids are equal only when
// two 96-bit random values are equal, so an id made in a later turn, or by
// another process that resumed the session, does not repeat an earlier one.
// The characters are in [a-z0-9_], which the Anthropic and Bedrock id pattern
// (^[a-zA-Z0-9_-]+$) accepts.
func NewToolCallID() string {
	var b [mintedToolCallIDRandomBytes]byte
	// crypto/rand.Read always fills b and never returns an error (Go 1.24+):
	// it stops the process if the system source fails.
	_, _ = rand.Read(b[:])
	return MintedToolCallIDPrefix + hex.EncodeToString(b[:])
}

// IsMintedToolCallID reports whether id is one that NewToolCallID made. A
// provider client calls it when it converts the history for a request, to
// send back only the ids the provider issued.
func IsMintedToolCallID(id string) bool {
	return strings.HasPrefix(id, MintedToolCallIDPrefix)
}
