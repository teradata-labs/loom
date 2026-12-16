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
package shuttle

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckImage(t *testing.T) {
	ok := base64.StdEncoding.EncodeToString([]byte("png bytes"))
	assert.NoError(t, CheckImage(Image{MediaType: "image/png", Data: ok}))
	assert.NoError(t, CheckImage(Image{MediaType: " IMAGE/JPEG ", Data: ok}), "media type is matched loosely")

	assert.ErrorContains(t, CheckImage(Image{MediaType: "image/tiff", Data: ok}), "image/tiff")
	assert.ErrorContains(t, CheckImage(Image{MediaType: "image/png"}), "no data")
	assert.ErrorContains(t, CheckImage(Image{MediaType: "image/png", Data: "not base64!"}), "base64")
	assert.ErrorContains(t, CheckImage(Image{MediaType: "image/png", Data: "data:image/png;base64," + ok}), "base64", "a data: URL is not plain base64")

	big := base64.StdEncoding.EncodeToString(make([]byte, MaxImageBytes+1))
	assert.ErrorContains(t, CheckImage(Image{MediaType: "image/png", Data: big}), "larger than")
	exact := base64.StdEncoding.EncodeToString(make([]byte, MaxImageBytes))
	assert.NoError(t, CheckImage(Image{MediaType: "image/png", Data: exact}))
}

func TestUsableImages(t *testing.T) {
	ok := base64.StdEncoding.EncodeToString([]byte("x"))
	in := []Image{{MediaType: "image/gif", Data: ok}}
	for i := 0; i < MaxImagesPerResult; i++ {
		in = append(in, Image{MediaType: "Image/PNG", Data: ok})
	}
	in = append([]Image{{MediaType: "text/plain", Data: ok}}, in...)

	kept, note := UsableImages(in)
	require.Len(t, kept, MaxImagesPerResult)
	assert.Equal(t, "image/gif", kept[0].MediaType)
	assert.Equal(t, "image/png", kept[1].MediaType, "media type normalized")
	lines := strings.Split(note, "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "image 1 not shown")
	assert.Contains(t, lines[1], "at most")

	kept, note = UsableImages(nil)
	assert.Empty(t, kept)
	assert.Empty(t, note)
}

// Images are never stored with the result.
func TestResultImagesAreNotMarshaled(t *testing.T) {
	raw, err := json.Marshal(&Result{Success: true, Images: []Image{{MediaType: "image/png", Data: "eA=="}}})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "eA==")
}
