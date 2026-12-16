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
	"encoding/base64"
	"image"
	_ "image/gif"  // DecodeConfig: GIF sizes
	_ "image/jpeg" // DecodeConfig: JPEG sizes
	_ "image/png"  // DecodeConfig: PNG sizes
	"strings"

	"github.com/teradata-labs/loom/pkg/shuttle"
	"github.com/teradata-labs/loom/pkg/types"
)

// withToolImages puts the images a tool returned (shuttle.Result.Images) on
// its tool row as ContentBlocks, one image block per usable image, so
// providers send the pictures as image content next to the result's text.
//
// On a tool row ContentBlocks hold the images only; the text is always
// Content. appendMessage bounds Content (boundToolRow) after this runs, so a
// copy of the text in a block would escape the bound. An image that cannot be sent (wrong type, too large, over
// shuttle.MaxImagesPerResult) is left out with a line saying why, appended to
// the row's text so the model knows a picture was returned but not shown.
//
// The blocks live on the in-memory row only: the store keeps Content, so a
// session read back from storage sends the text alone.
func withToolImages(m Message, r *shuttle.Result) Message {
	if r == nil || len(r.Images) == 0 {
		return m
	}
	kept, note := shuttle.UsableImages(r.Images)
	if note != "" {
		if m.Content != "" {
			m.Content += "\n"
		}
		m.Content += note
	}
	if len(kept) == 0 {
		return m
	}
	blocks := make([]ContentBlock, 0, len(kept))
	for _, img := range kept {
		blocks = append(blocks, ContentBlock{
			Type: "image",
			Image: &types.ImageContent{
				Type:   "image",
				Source: types.ImageSource{Type: "base64", MediaType: img.MediaType, Data: img.Data},
			},
		})
	}
	m.ContentBlocks = blocks
	return m
}

// imageTokenCeiling is what one image is estimated at when its size cannot be
// read, and the most any image is estimated at: providers scale a large image
// down before reading it (Anthropic: about 1,600 tokens at its largest).
const imageTokenCeiling = 1600

// imagePixelsPerToken is Anthropic's published rate (tokens ≈ w×h / 750);
// other providers count tiles differently but land in the same range.
const imagePixelsPerToken = 750

// imageTokens estimates the prompt tokens of one image block from its pixel
// size, read from the image header only (PNG, JPEG, GIF; WebP and URL images
// are estimated at the ceiling).
func imageTokens(img *types.ImageContent) int {
	if img == nil {
		return 0
	}
	if img.Source.Type != "base64" {
		return imageTokenCeiling
	}
	cfg, _, err := image.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(img.Source.Data)))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return imageTokenCeiling
	}
	n := cfg.Width * cfg.Height / imagePixelsPerToken
	if n < 1 {
		n = 1
	}
	if n > imageTokenCeiling {
		n = imageTokenCeiling
	}
	return n
}
