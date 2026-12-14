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

package luasandbox

import (
	"encoding/json"
	"math/rand/v2"
	"runtime"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quotedLen must equal len(json.Marshal(s)) on the toolchain that builds the
// package. Go 1.27 changed how encoding/json writes an invalid UTF-8 byte,
// and Go 1.22 changed backspace and form feed; these cases cover every input
// whose encoding is not the input itself.
func TestQuotedLenMatchesEncodingJSONOnThisToolchain(t *testing.T) {
	check := func(s string) {
		t.Helper()
		want, err := json.Marshal(s)
		require.NoError(t, err)
		assert.Equal(t, len(want), quotedLen(s), "%s: %q encodes as %s", runtime.Version(), s, want)
	}
	for c := 0; c < 256; c++ {
		check(string([]byte{byte(c)}))
	}
	for _, s := range []string{
		"\b\f\v\x00\x1f\x7f",
		string(lineSeparator) + string(paragraphSeparator),
		"\xe2\x80",             // a cut U+2028
		"\xe2\x80\xa8\xa9",     // U+2028 then a stray continuation byte
		"\xed\xa0\x80",         // an encoded surrogate: three invalid bytes
		"\xf4\x90\x80\x80",     // above U+10FFFF
		"\xc0\xaf",             // an overlong slash
		string(utf8.RuneError), // a real U+FFFD is valid input
		"日本\x00<script>&",      // mixed
	} {
		check(s)
	}
	// Random strings drawn from the sensitive alphabet, with a fixed seed so a
	// failure is reproducible.
	alphabet := []string{"a", "\"", "\\", "\n", "\b", "\f", "\x01", "<", "&", string(lineSeparator), string(paragraphSeparator), "\xff", "\xe2\x80", "日", string(utf8.RuneError), "\U0001F600"}
	r := rand.New(rand.NewPCG(425, 6))
	for i := 0; i < 2000; i++ {
		var b []byte
		for j := r.IntN(12); j > 0; j-- {
			b = append(b, alphabet[r.IntN(len(alphabet))]...)
		}
		check(string(b))
	}
}

// The measured escape table is consistent with what encoding/json does for
// ASCII on every Go release since 1.22: quote, backslash and the named
// control escapes take two bytes, other controls and <, >, & take six.
func TestEscapeTableShape(t *testing.T) {
	for _, c := range []byte{'"', '\\', '\n', '\r', '\t', '\b', '\f'} {
		assert.Equal(t, 2, escLen.ascii[c], "%q", c)
	}
	for _, c := range []byte{0x00, 0x01, 0x0b, 0x1f, '<', '>', '&'} {
		assert.Equal(t, 6, escLen.ascii[c], "%q", c)
	}
	assert.Equal(t, 1, escLen.ascii['a'])
	assert.Equal(t, 6, escLen.lineSep)
	assert.Equal(t, 6, escLen.paraSep)
	// An invalid byte becomes U+FFFD, written raw or escaped depending on the
	// release. Either way the table matches the encoder.
	assert.Contains(t, []int{utf8.RuneLen(utf8.RuneError), 6}, escLen.invalid)
}
